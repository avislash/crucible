package relay

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// CADirName is the folder under crucible's config directory that holds the
	// local relay CA.
	CADirName = "ca"
	// CACertFileName is the CA certificate file name (public, PEM).
	CACertFileName = "ca.crt"
	// CAKeyFileName is the CA private key file name (0600, PEM).
	CAKeyFileName = "ca.key"

	// PermittedCAHost is the only host name the constrained CA may sign
	// certificates for. The relay decrypts only this host on port 443.
	PermittedCAHost = "api.anthropic.com"

	// caValidity is how long a generated CA is valid. The CA is generated once
	// and never regenerated silently; renewal is an explicit command.
	caValidity = 2 * 365 * 24 * time.Hour
	// CAExpiryWarning is how long before expiry doctor warns that the CA needs
	// explicit renewal.
	CAExpiryWarning = 30 * 24 * time.Hour
	// leafValidity and leafRenewBefore control the in-memory server
	// certificates. A leaf is renewed well before it expires.
	leafValidity    = 24 * time.Hour
	leafRenewBefore = 2 * time.Hour
	// leafBackdate tolerates small clock differences on the client.
	leafBackdate = time.Hour
)

// ErrCANotFound means no CA certificate/key pair exists in the folder.
var ErrCANotFound = errors.New("relay: no crucible CA found")

// caCreateMu serializes generation within one process so concurrent callers do
// not race between the existence check and writing the pair.
var caCreateMu sync.Mutex

// CADir returns the CA folder inside a crucible configuration directory.
func CADir(configDir string) string {
	return filepath.Join(configDir, CADirName)
}

// CACertPath returns the CA certificate path inside a CA folder.
func CACertPath(dir string) string {
	return filepath.Join(dir, CACertFileName)
}

// CAKeyPath returns the CA private key path inside a CA folder.
func CAKeyPath(dir string) string {
	return filepath.Join(dir, CAKeyFileName)
}

// DefaultCADir returns $XDG_CONFIG_HOME/crucible/ca when XDG_CONFIG_HOME is
// set (even when relative), or ~/.config/crucible/ca when it is unset,
// matching crucible's config directory rule.
func DefaultCADir() (string, error) {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return CADir(filepath.Join(xdg, "crucible")), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("relay: find home folder: %w", err)
	}
	return CADir(filepath.Join(home, ".config", "crucible")), nil
}

// CA is the constrained local certificate authority plus an in-memory cache of
// short-lived leaf certificates.
type CA struct {
	cert     *x509.Certificate
	certPEM  []byte
	signer   crypto.Signer
	certPath string
	keyPath  string

	// now is injectable for tests; production uses time.Now.
	now func() time.Time

	mu     sync.Mutex
	leaves map[string]*leafEntry
}

type leafEntry struct {
	cert     tls.Certificate
	notAfter time.Time
}

// EnsureCA is an alias for LoadOrCreateCA.
func EnsureCA(dir string) (*CA, error) { return LoadOrCreateCA(dir) }

// Certificate is an alias for Cert.
func (c *CA) Certificate() *x509.Certificate { return c.Cert() }

// PEM is an alias for CertPEM.
func (c *CA) PEM() []byte { return c.CertPEM() }

// Cert returns the CA certificate.
func (c *CA) Cert() *x509.Certificate {
	if c == nil {
		return nil
	}
	return c.cert
}

// CertPEM returns the PEM encoding of the CA certificate.
func (c *CA) CertPEM() []byte {
	if c == nil {
		return nil
	}
	return append([]byte(nil), c.certPEM...)
}

// CertPath returns the absolute path of the CA certificate.
func (c *CA) CertPath() string {
	if c == nil {
		return ""
	}
	return c.certPath
}

// KeyPath returns the absolute path of the CA private key.
func (c *CA) KeyPath() string {
	if c == nil {
		return ""
	}
	return c.keyPath
}

// ExpiresAt returns the CA certificate's NotAfter time.
func (c *CA) ExpiresAt() time.Time {
	if c == nil || c.cert == nil {
		return time.Time{}
	}
	return c.cert.NotAfter
}

// Expired reports whether the CA is expired at now.
func (c *CA) Expired(now time.Time) bool {
	return c == nil || c.cert == nil || !now.Before(c.cert.NotAfter)
}

// Hosts returns the DNS names the CA is permitted to sign for.
func (c *CA) Hosts() []string {
	if c == nil || c.cert == nil {
		return nil
	}
	return append([]string(nil), c.cert.PermittedDNSDomains...)
}

// Pool returns a certificate pool containing only this CA.
func (c *CA) Pool() *x509.CertPool {
	pool := x509.NewCertPool()
	if c != nil && len(c.certPEM) > 0 {
		pool.AppendCertsFromPEM(c.certPEM)
	}
	return pool
}

// permitsHost reports whether host is allowed by the CA's name constraints.
func (c *CA) permitsHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || c.cert == nil {
		return false
	}
	for _, allowed := range c.cert.PermittedDNSDomains {
		allowed = strings.TrimSuffix(strings.ToLower(allowed), ".")
		if strings.HasPrefix(allowed, ".") {
			if host == strings.TrimPrefix(allowed, ".") || strings.HasSuffix(host, allowed) {
				return true
			}
			continue
		}
		if host == allowed {
			return true
		}
	}
	return false
}

// Leaf returns (and renews when needed) the in-memory server certificate for
// host. Only hosts permitted by the CA constraints are allowed.
func (c *CA) Leaf(host string) (tls.Certificate, error) {
	if c == nil {
		return tls.Certificate{}, errors.New("relay: CA is not configured")
	}
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	return c.leafAt(host, now())
}

// LeafAt returns the leaf certificate that is valid at now, renewing it when it
// is missing, close to expiry or issued at a different time.
func (c *CA) LeafAt(host string, now time.Time) (tls.Certificate, error) {
	if c == nil {
		return tls.Certificate{}, errors.New("relay: CA is not configured")
	}
	return c.leafAt(host, now)
}

func (c *CA) leafAt(host string, now time.Time) (tls.Certificate, error) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if !c.permitsHost(host) {
		return tls.Certificate{}, fmt.Errorf("relay: refusing a leaf for %q: not permitted by the CA constraints", host)
	}
	if !now.Before(c.cert.NotAfter) {
		return tls.Certificate{}, fmt.Errorf("relay: the crucible CA expired at %s; run crucible route claude off --remove-ca and route on again", c.cert.NotAfter.UTC().Format(time.RFC3339))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.leaves == nil {
		c.leaves = map[string]*leafEntry{}
	}
	if entry := c.leaves[host]; entry != nil {
		if now.Before(entry.notAfter) && entry.notAfter.Sub(now) > leafRenewBefore {
			return entry.cert, nil
		}
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("relay: generate leaf key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return tls.Certificate{}, err
	}
	notBefore := now.Add(-leafBackdate)
	if notBefore.Before(c.cert.NotBefore) {
		notBefore = c.cert.NotBefore
	}
	notAfter := now.Add(leafValidity)
	if notAfter.After(c.cert.NotAfter) {
		notAfter = c.cert.NotAfter
	}
	if !notAfter.After(now) {
		return tls.Certificate{}, errors.New("relay: the crucible CA expires too soon to issue a leaf")
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: host},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              []string{host},
		SignatureAlgorithm:    x509.ECDSAWithSHA256,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &leafKey.PublicKey, c.signer)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("relay: sign leaf certificate: %w", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("relay: parse leaf certificate: %w", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  leafKey,
		Leaf:        parsed,
	}
	c.leaves[host] = &leafEntry{cert: cert, notAfter: notAfter}
	return cert, nil
}

// GetCertificate implements tls.Config.GetCertificate for the relay. The relay
// only intercepts api.anthropic.com; an empty SNI still gets that leaf.
func (c *CA) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	host := PermittedCAHost
	if hello != nil && hello.ServerName != "" {
		host = hello.ServerName
	}
	cert, err := c.Leaf(host)
	if err != nil {
		return nil, err
	}
	return &cert, nil
}

// TLSConfig returns a server TLS configuration that presents an in-memory leaf
// for host and advertises HTTP/1.1 only. Interception is decided from the
// CONNECT authority; the leaf for host is presented whatever SNI the client
// sends (or does not send).
func (c *CA) TLSConfig(host string) (*tls.Config, error) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if !c.permitsHost(host) {
		return nil, fmt.Errorf("relay: refusing TLS interception for %q: not permitted by the CA constraints", host)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			cert, err := c.Leaf(host)
			if err != nil {
				return nil, err
			}
			return &cert, nil
		},
	}, nil
}

// LoadOrCreateCA loads the CA in dir. If neither the certificate nor the key
// exists it generates a new constrained CA and writes both atomically. A partial
// pair (only one file) or an unreadable/unsafe/invalid pair is an error: an
// existing CA is never silently regenerated.
func LoadOrCreateCA(dir string) (*CA, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("relay: CA folder is empty")
	}
	caCreateMu.Lock()
	defer caCreateMu.Unlock()
	dir = filepath.Clean(dir)
	certPath, keyPath := CACertPath(dir), CAKeyPath(dir)

	certInfo, certErr := os.Lstat(certPath)
	keyInfo, keyErr := os.Lstat(keyPath)
	switch {
	case certErr == nil && keyErr == nil:
		_ = certInfo
		_ = keyInfo
		return loadCA(dir)
	case errors.Is(certErr, fs.ErrNotExist) && errors.Is(keyErr, fs.ErrNotExist):
		// Generate below.
	case certErr != nil && !errors.Is(certErr, fs.ErrNotExist):
		return nil, fmt.Errorf("relay: inspect CA certificate %s: %w", certPath, certErr)
	case keyErr != nil && !errors.Is(keyErr, fs.ErrNotExist):
		return nil, fmt.Errorf("relay: inspect CA key %s: %w", keyPath, keyErr)
	default:
		return nil, fmt.Errorf("relay: the crucible CA in %s is incomplete; refusing to regenerate it (remove it with crucible route claude off --remove-ca)", dir)
	}

	if err := ensureCAFolder(dir); err != nil {
		return nil, err
	}
	certPEM, keyPEM, err := generateCA(time.Now())
	if err != nil {
		return nil, err
	}
	if err := writeNewKey(keyPath, keyPEM); err != nil {
		if errors.Is(err, fs.ErrExist) {
			// Another process created the key between the check and this write.
			// If it also wrote the certificate, load; otherwise refuse to
			// regenerate.
			return loadCA(dir)
		}
		return nil, err
	}
	cleanupKey := true
	defer func() {
		if cleanupKey {
			_ = os.Remove(keyPath)
		}
	}()
	if err := writeNewCert(certPath, certPEM); err != nil {
		return nil, err
	}
	cleanupKey = false
	return loadCA(dir)
}

// LoadCA reads an existing CA from dir without creating anything.
func LoadCA(dir string) (*CA, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: empty folder", ErrCANotFound)
	}
	dir = filepath.Clean(dir)
	for _, path := range []string{CACertPath(dir), CAKeyPath(dir)} {
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s is missing", ErrCANotFound, path)
		} else if err != nil {
			return nil, fmt.Errorf("relay: inspect %s: %w", path, err)
		}
	}
	return loadCA(dir)
}

func loadCA(dir string) (*CA, error) {
	dirInfo, dirErr := os.Lstat(dir)
	if dirErr != nil {
		if errors.Is(dirErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s is missing", ErrCANotFound, dir)
		}
		return nil, fmt.Errorf("relay: inspect CA folder %s: %w", dir, dirErr)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("relay: refusing CA folder %s: it is a symlink", dir)
	}
	if !dirInfo.IsDir() {
		return nil, fmt.Errorf("relay: CA path %s is not a directory", dir)
	}
	if perm := dirInfo.Mode().Perm(); perm&^0o700 != 0 {
		return nil, fmt.Errorf("relay: refusing CA folder %s: mode %04o is wider than 0700", dir, perm)
	}
	certPath, keyPath := CACertPath(dir), CAKeyPath(dir)
	certInfo, err := os.Lstat(certPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s is missing", ErrCANotFound, certPath)
		}
		return nil, fmt.Errorf("relay: inspect CA certificate %s: %w", certPath, err)
	}
	if err := checkCAFile(certPath, certInfo, 0o644); err != nil {
		return nil, err
	}
	keyInfo, err := os.Lstat(keyPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s is missing", ErrCANotFound, keyPath)
		}
		return nil, fmt.Errorf("relay: inspect CA key %s: %w", keyPath, err)
	}
	// The key copies the token file safety rules: regular file, no symlink,
	// no permission bit outside 0600, and owned by the current user.
	if err := checkCAFile(keyPath, keyInfo, 0o600); err != nil {
		return nil, err
	}
	if err := checkCAKeyOwner(keyPath, keyInfo); err != nil {
		return nil, err
	}

	certPEM, err := os.ReadFile(certPath) // #nosec G304 -- path is the configured CA location.
	if err != nil {
		return nil, fmt.Errorf("relay: read CA certificate %s: %w", certPath, err)
	}
	keyPEM, err := os.ReadFile(keyPath) // #nosec G304 -- path is the configured CA location.
	if err != nil {
		return nil, fmt.Errorf("relay: read CA key %s: %w", keyPath, err)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("relay: %s does not contain a certificate", certPath)
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("relay: parse CA certificate %s: %w", certPath, err)
	}
	if err := validateCA(cert); err != nil {
		return nil, fmt.Errorf("relay: %s is not a valid constrained crucible CA: %w", certPath, err)
	}
	signer, err := parseCAKey(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("relay: parse CA key %s: %w", keyPath, err)
	}
	certPub, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("relay: encode CA public key: %w", err)
	}
	keyPub, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		return nil, fmt.Errorf("relay: encode CA key public key: %w", err)
	}
	if !bytes.Equal(certPub, keyPub) {
		return nil, fmt.Errorf("relay: CA key %s does not match certificate %s", keyPath, certPath)
	}

	return &CA{
		cert:     cert,
		certPEM:  certPEM,
		signer:   signer,
		certPath: certPath,
		keyPath:  keyPath,
		leaves:   map[string]*leafEntry{},
	}, nil
}

// RemoveCA removes the CA certificate and key from dir. A missing folder or
// missing files are not errors. Suspicious (symlink or non-regular) files are
// refused rather than followed.
func RemoveCA(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	dir = filepath.Clean(dir)
	for _, path := range []string{CACertPath(dir), CAKeyPath(dir)} {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("relay: inspect CA file %s: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("relay: refusing to remove %s: it is not a regular file", path)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("relay: remove CA file %s: %w", path, err)
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// The folder may still contain other files (or be non-empty); leaving
		// it is fine.
		if !isDirNotEmpty(err) {
			return fmt.Errorf("relay: remove CA folder %s: %w", dir, err)
		}
	}
	return nil
}

func isDirNotEmpty(err error) bool {
	// syscall.ENOTEMPTY / EEXIST wrap differently across platforms; the folder
	// being non-empty is always acceptable.
	return errors.Is(err, fs.ErrExist) || strings.Contains(strings.ToLower(err.Error()), "not empty") || strings.Contains(strings.ToLower(err.Error()), "directory not empty")
}

func ensureCAFolder(dir string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("relay: create %s: %w", parent, err)
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
			return fmt.Errorf("relay: create CA folder %s: %w", dir, mkErr)
		}
		if chErr := os.Chmod(dir, 0o700); chErr != nil { // #nosec G302 -- 0700 is the required folder mode.
			return fmt.Errorf("relay: set mode on CA folder %s: %w", dir, chErr)
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("relay: inspect CA folder %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("relay: refusing CA folder %s: it is a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("relay: CA path %s is not a directory", dir)
	}
	if perm := info.Mode().Perm(); perm&^0o700 != 0 {
		return fmt.Errorf("relay: refusing CA folder %s: mode %04o is wider than 0700", dir, perm)
	}
	return nil
}

func checkCAFile(path string, info fs.FileInfo, limit os.FileMode) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("relay: refusing to read %s: it is a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("relay: refusing to read %s: it is not a regular file", path)
	}
	if perm := info.Mode().Perm(); perm&^limit != 0 {
		return fmt.Errorf("relay: refusing to read %s: mode %04o is wider than %04o", path, perm, limit)
	}
	return nil
}

func writeNewKey(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- configured CA path.
	if err != nil {
		return fmt.Errorf("relay: create CA key %s: %w", path, err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("relay: set mode on CA key %s: %w", path, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("relay: write CA key %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("relay: sync CA key %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("relay: close CA key %s: %w", path, err)
	}
	cleanup = false
	return nil
}

func writeNewCert(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".ca-cert-*.tmp")
	if err != nil {
		return fmt.Errorf("relay: create temporary CA certificate in %s: %w", dir, err)
	}
	tmp := f.Name()
	defer func() {
		_ = os.Remove(tmp)
	}()
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return fmt.Errorf("relay: set mode on %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("relay: write %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("relay: sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("relay: close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("relay: install CA certificate %s: %w", path, err)
	}
	return nil
}

func generateCA(now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("relay: generate CA key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	v4, v6, err := excludedIPRanges()
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:                serial,
		Subject:                     pkix.Name{CommonName: "crucible relay CA"},
		NotBefore:                   now.Add(-time.Hour).UTC(),
		NotAfter:                    now.Add(caValidity).UTC(),
		IsCA:                        true,
		BasicConstraintsValid:       true,
		MaxPathLen:                  0,
		MaxPathLenZero:              true,
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		SignatureAlgorithm:          x509.ECDSAWithSHA256,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{PermittedCAHost},
		ExcludedIPRanges:            []*net.IPNet{v4, v6},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("relay: create CA certificate: %w", err)
	}
	// Verify what we generated parses back with the expected constraints.
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("relay: parse generated CA: %w", err)
	}
	if err := validateCA(parsed); err != nil {
		return nil, nil, fmt.Errorf("relay: generated CA failed its own constraints: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("relay: encode CA key: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	for {
		serial, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return nil, fmt.Errorf("relay: generate serial number: %w", err)
		}
		if serial.Sign() > 0 {
			return serial, nil
		}
	}
}

func excludedIPRanges() (*net.IPNet, *net.IPNet, error) {
	_, v4, err := net.ParseCIDR("0.0.0.0/0")
	if err != nil {
		return nil, nil, fmt.Errorf("relay: parse IPv4 wildcard: %w", err)
	}
	_, v6, err := net.ParseCIDR("::/0")
	if err != nil {
		return nil, nil, fmt.Errorf("relay: parse IPv6 wildcard: %w", err)
	}
	return v4, v6, nil
}

func parseCAKey(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	switch block.Type {
	case "EC PRIVATE KEY":
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		return key, nil
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		signer, ok := parsed.(crypto.Signer)
		if !ok {
			return nil, errors.New("private key does not implement crypto.Signer")
		}
		return signer, nil
	default:
		return nil, fmt.Errorf("unsupported key PEM type %q", block.Type)
	}
}

// validateCA enforces the constrained-CA shape on a loaded or generated
// certificate. A CA that is missing these constraints is refused rather than
// silently regenerated or trusted.
func validateCA(cert *x509.Certificate) error {
	if cert == nil {
		return errors.New("missing certificate")
	}
	if !cert.IsCA || !cert.BasicConstraintsValid {
		return errors.New("not a valid CA certificate")
	}
	if !cert.MaxPathLenZero || cert.MaxPathLen != 0 {
		return errors.New("pathLenConstraint must be explicitly 0")
	}
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return errors.New("missing keyCertSign key usage")
	}
	if cert.KeyUsage&^(x509.KeyUsageCertSign|x509.KeyUsageCRLSign) != 0 {
		return errors.New("CA has key usages beyond certSign/crlSign")
	}
	if len(cert.ExtKeyUsage) > 0 {
		ok := false
		for _, eku := range cert.ExtKeyUsage {
			if eku == x509.ExtKeyUsageServerAuth {
				ok = true
			}
		}
		if !ok {
			return errors.New("CA extended key usage does not permit server auth")
		}
	}
	if !cert.PermittedDNSDomainsCritical {
		return errors.New("name constraints are not marked critical")
	}
	if len(cert.PermittedDNSDomains) != 1 || strings.TrimSuffix(cert.PermittedDNSDomains[0], ".") != PermittedCAHost {
		return fmt.Errorf("permitted DNS constraint must be exactly [%s], got %v", PermittedCAHost, cert.PermittedDNSDomains)
	}
	if len(cert.ExcludedDNSDomains) != 0 || len(cert.PermittedIPRanges) != 0 ||
		len(cert.ExcludedEmailAddresses) != 0 || len(cert.PermittedEmailAddresses) != 0 ||
		len(cert.ExcludedURIDomains) != 0 || len(cert.PermittedURIDomains) != 0 {
		return errors.New("unexpected extra name constraints")
	}
	if len(cert.ExcludedIPRanges) != 2 {
		return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
	}
	hasV4, hasV6 := false, false
	for _, n := range cert.ExcludedIPRanges {
		if n == nil {
			return errors.New("excluded IP ranges contain a nil entry")
		}
		ones, bits := n.Mask.Size()
		if ones != 0 || !n.IP.IsUnspecified() {
			return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
		}
		switch bits {
		case 32:
			if hasV4 {
				return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
			}
			hasV4 = true
		case 128:
			if hasV6 {
				return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
			}
			hasV6 = true
		default:
			return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
		}
	}
	if !hasV4 || !hasV6 {
		return errors.New("excluded IP ranges must cover all IPv4 and IPv6 addresses")
	}
	return nil
}
