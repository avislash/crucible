package relay

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustCA(t *testing.T, dir string) *CA {
	t.Helper()
	ca, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatalf("LoadOrCreateCA: %v", err)
	}
	return ca
}

func TestCAGeneratesConstrainedFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	ca := mustCA(t, dir)

	certPath, keyPath := CACertPath(dir), CAKeyPath(dir)
	for path, want := range map[string]os.FileMode{certPath: 0o644, keyPath: 0o600} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Errorf("%s is not a regular file", path)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %04o, want %04o", path, got, want)
		}
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Errorf("CA dir mode = %04o, want 0700", got)
	}

	cert := ca.Cert()
	if cert == nil {
		t.Fatal("CA has no certificate")
	}
	if !cert.IsCA || !cert.BasicConstraintsValid {
		t.Error("CA certificate is not marked as a CA")
	}
	if cert.MaxPathLen != 0 || !cert.MaxPathLenZero {
		t.Errorf("path length constraint = (%d, zero=%v), want explicit 0", cert.MaxPathLen, cert.MaxPathLenZero)
	}
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Error("CA missing keyCertSign key usage")
	}
	if cert.KeyUsage&^(x509.KeyUsageCertSign|x509.KeyUsageCRLSign) != 0 {
		t.Errorf("CA key usage = %v, want only certSign/crlSign", cert.KeyUsage)
	}
	if !cert.PermittedDNSDomainsCritical {
		t.Error("name constraints are not critical")
	}
	if len(cert.PermittedDNSDomains) != 1 || cert.PermittedDNSDomains[0] != PermittedCAHost {
		t.Errorf("permitted DNS domains = %v, want [%s]", cert.PermittedDNSDomains, PermittedCAHost)
	}
	if got := ca.Hosts(); len(got) != 1 || got[0] != PermittedCAHost {
		t.Errorf("Hosts() = %v, want [%s]", got, PermittedCAHost)
	}
	var hasV4, hasV6 bool
	for _, n := range cert.ExcludedIPRanges {
		ones, bits := n.Mask.Size()
		if ones != 0 {
			continue
		}
		if bits == 32 {
			hasV4 = true
		}
		if bits == 128 {
			hasV6 = true
		}
	}
	if !hasV4 || !hasV6 {
		t.Errorf("excluded IP ranges do not cover all addresses: %v", cert.ExcludedIPRanges)
	}
	if len(cert.ExtKeyUsage) > 0 {
		ok := false
		for _, eku := range cert.ExtKeyUsage {
			if eku == x509.ExtKeyUsageServerAuth {
				ok = true
			}
		}
		if !ok {
			t.Errorf("CA EKU = %v, does not permit server auth", cert.ExtKeyUsage)
		}
	}
	if !filepath.IsAbs(ca.CertPath()) || ca.CertPath() != certPath {
		t.Errorf("CertPath = %q, want %q", ca.CertPath(), certPath)
	}
	if len(ca.CertPEM()) == 0 || !strings.Contains(string(ca.CertPEM()), "BEGIN CERTIFICATE") {
		t.Error("CertPEM is not a PEM certificate")
	}
	if ca.Expired(time.Now()) {
		t.Error("new CA is already expired")
	}
	if !ca.ExpiresAt().After(time.Now().Add(24 * time.Hour)) {
		t.Errorf("CA expiry %s is too soon", ca.ExpiresAt())
	}
}

func TestCALeafConstraintsAndRenewal(t *testing.T) {
	ca := mustCA(t, filepath.Join(t.TempDir(), "ca"))
	// Derive the fake clock from the CA's own validity window so the test
	// never depends on the real date.
	now := ca.Cert().NotBefore.Add(time.Hour)
	ca.now = func() time.Time { return now }

	leaf, err := ca.Leaf(PermittedCAHost)
	if err != nil {
		t.Fatalf("Leaf: %v", err)
	}
	if leaf.Leaf == nil {
		leaf.Leaf, err = x509.ParseCertificate(leaf.Certificate[0])
		if err != nil {
			t.Fatalf("parse leaf: %v", err)
		}
	}
	cert := leaf.Leaf
	if cert.IsCA {
		t.Error("leaf is marked as a CA")
	}
	if len(cert.DNSNames) != 1 || cert.DNSNames[0] != PermittedCAHost {
		t.Errorf("leaf DNS names = %v, want [%s]", cert.DNSNames, PermittedCAHost)
	}
	if len(cert.IPAddresses) != 0 {
		t.Errorf("leaf has IP SANs: %v", cert.IPAddresses)
	}
	if cert.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		t.Error("leaf missing digitalSignature key usage")
	}
	if len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Errorf("leaf EKU = %v, want serverAuth", cert.ExtKeyUsage)
	}
	if !cert.NotAfter.After(now) || cert.NotAfter.After(ca.ExpiresAt()) {
		t.Errorf("leaf NotAfter = %s, CA NotAfter = %s", cert.NotAfter, ca.ExpiresAt())
	}

	roots := ca.Pool()
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: PermittedCAHost, CurrentTime: now}); err != nil {
		t.Fatalf("leaf does not verify under the CA: %v", err)
	}

	// A leaf for a different name is refused by the CA helper.
	if _, err := ca.Leaf("evil.example.com"); err == nil {
		t.Error("CA issued a leaf for a host outside its permitted DNS constraint")
	}

	// A hand-signed wrong-name leaf must fail name-constraint verification.
	wrong := signTestLeaf(t, ca, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "evil.example.com"},
		DNSNames:    []string{"evil.example.com"},
		NotBefore:   now.Add(-time.Hour),
		NotAfter:    now.Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, now)
	if _, err := wrong.Verify(x509.VerifyOptions{Roots: roots, DNSName: "evil.example.com", CurrentTime: now}); err == nil {
		t.Error("wrong-name leaf verified under the constrained CA")
	}

	// A leaf carrying an IP SAN must fail because the CA excludes all IP ranges.
	ipLeaf := signTestLeaf(t, ca, &x509.Certificate{
		Subject:     pkix.Name{CommonName: PermittedCAHost},
		DNSNames:    []string{PermittedCAHost},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:   now.Add(-time.Hour),
		NotAfter:    now.Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, now)
	if _, err := ipLeaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: PermittedCAHost, CurrentTime: now}); err == nil {
		t.Error("IP-SAN leaf verified under the CA that excludes IP ranges")
	}

	// Reuse the cached leaf well before renewal time.
	firstSerial := cert.SerialNumber
	again, err := ca.Leaf(PermittedCAHost)
	if err != nil {
		t.Fatalf("Leaf reuse: %v", err)
	}
	if again.Leaf.SerialNumber.Cmp(firstSerial) != 0 {
		t.Error("leaf was regenerated before the renewal window")
	}

	// Enter the renewal window and get a fresh leaf.
	now = now.Add(leafValidity - leafRenewBefore + time.Minute)
	renewed, err := ca.Leaf(PermittedCAHost)
	if err != nil {
		t.Fatalf("Leaf renewal: %v", err)
	}
	if renewed.Leaf.SerialNumber.Cmp(firstSerial) == 0 {
		t.Error("leaf was not renewed inside the renewal window")
	}
	if !renewed.Leaf.NotAfter.After(cert.NotAfter) {
		t.Errorf("renewed leaf NotAfter %s is not later than %s", renewed.Leaf.NotAfter, cert.NotAfter)
	}
}

func signTestLeaf(t *testing.T, ca *CA, tmpl *x509.Certificate, now time.Time) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("leaf key: %v", err)
	}
	serial, err := randomSerial()
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	tmpl.SerialNumber = serial
	tmpl.BasicConstraintsValid = true
	tmpl.NotBefore = now.Add(-time.Hour)
	tmpl.NotAfter = now.Add(time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.signer)
	if err != nil {
		t.Fatalf("sign leaf: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	return cert
}

func TestCANeverRegenerated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	ca := mustCA(t, dir)
	firstCert, err := os.ReadFile(CACertPath(dir))
	if err != nil {
		t.Fatalf("read cert: %v", err)
	}
	firstKey, err := os.ReadFile(CAKeyPath(dir))
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	firstSerial := ca.Cert().SerialNumber

	ca2 := mustCA(t, dir)
	if ca2.Cert().SerialNumber.Cmp(firstSerial) != 0 {
		t.Error("LoadOrCreateCA regenerated an existing CA")
	}
	secondCert, _ := os.ReadFile(CACertPath(dir))
	secondKey, _ := os.ReadFile(CAKeyPath(dir))
	if string(firstCert) != string(secondCert) || string(firstKey) != string(secondKey) {
		t.Error("LoadOrCreateCA rewrote existing CA files")
	}
}

func TestCAIncompletePairRefusesToRegenerate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	mustCA(t, dir)
	keyBefore, err := os.ReadFile(CAKeyPath(dir))
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	if err := os.Remove(CACertPath(dir)); err != nil {
		t.Fatalf("remove cert: %v", err)
	}
	if _, err := LoadOrCreateCA(dir); err == nil {
		t.Fatal("LoadOrCreateCA regenerated from an incomplete pair")
	}
	keyAfter, err := os.ReadFile(CAKeyPath(dir))
	if err != nil {
		t.Fatalf("key disappeared: %v", err)
	}
	if string(keyBefore) != string(keyAfter) {
		t.Error("incomplete pair changed the existing key")
	}
	if _, err := os.Stat(CACertPath(dir)); !os.IsNotExist(err) {
		t.Errorf("certificate was recreated: %v", err)
	}

	// The mirror case: certificate present, key missing.
	dir2 := filepath.Join(t.TempDir(), "ca")
	mustCA(t, dir2)
	if err := os.Remove(CAKeyPath(dir2)); err != nil {
		t.Fatalf("remove key: %v", err)
	}
	if _, err := LoadOrCreateCA(dir2); err == nil {
		t.Fatal("LoadOrCreateCA accepted a certificate without its key")
	}
}

func TestCAFileSafety(t *testing.T) {
	t.Run("key mode too wide", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "ca")
		mustCA(t, dir)
		if err := os.Chmod(CAKeyPath(dir), 0o644); err != nil { //nolint:gosec // test intentionally widens the key mode.
			t.Fatalf("chmod: %v", err)
		}
		if _, err := LoadCA(dir); err == nil {
			t.Fatal("LoadCA accepted a key with mode 0644")
		}
		if _, err := LoadOrCreateCA(dir); err == nil {
			t.Fatal("LoadOrCreateCA accepted/regenerated an unsafe key")
		}
	})

	t.Run("key symlink refused", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "ca")
		mustCA(t, dir)
		realKey := filepath.Join(t.TempDir(), "real.key")
		data, _ := os.ReadFile(CAKeyPath(dir))
		if err := os.WriteFile(realKey, data, 0o600); err != nil { //nolint:gosec // test fixture path.
			t.Fatalf("write real key: %v", err)
		}
		if err := os.Remove(CAKeyPath(dir)); err != nil {
			t.Fatalf("remove key: %v", err)
		}
		if err := os.Symlink(realKey, CAKeyPath(dir)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := LoadCA(dir); err == nil {
			t.Fatal("LoadCA followed a symlinked key")
		}
	})

	t.Run("cert symlink refused", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "ca")
		mustCA(t, dir)
		realCert := filepath.Join(t.TempDir(), "real.crt")
		data, _ := os.ReadFile(CACertPath(dir))
		if err := os.WriteFile(realCert, data, 0o644); err != nil { //nolint:gosec // test fixture certificate.
			t.Fatalf("write real cert: %v", err)
		}
		if err := os.Remove(CACertPath(dir)); err != nil {
			t.Fatalf("remove cert: %v", err)
		}
		if err := os.Symlink(realCert, CACertPath(dir)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := LoadCA(dir); err == nil {
			t.Fatal("LoadCA followed a symlinked certificate")
		}
	})

	t.Run("directory wider than 0700 refused", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "ca")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // test intentionally widens the folder mode.
			t.Fatalf("chmod: %v", err)
		}
		if _, err := LoadOrCreateCA(dir); err == nil {
			t.Fatal("LoadOrCreateCA accepted a CA folder wider than 0700")
		}
	})
}

func TestCARejectsUnconstrainedOrMismatchedPair(t *testing.T) {
	t.Run("unconstrained CA", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "ca")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("key: %v", err)
		}
		serial, _ := randomSerial()
		tmpl := &x509.Certificate{
			SerialNumber:          serial,
			Subject:               pkix.Name{CommonName: "too broad"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatalf("create cert: %v", err)
		}
		keyDER, _ := x509.MarshalECPrivateKey(key)
		if err := os.WriteFile(CACertPath(dir), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil { //nolint:gosec // test fixture certificate.
			t.Fatalf("write cert: %v", err)
		}
		if err := os.WriteFile(CAKeyPath(dir), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
			t.Fatalf("write key: %v", err)
		}
		before, _ := os.ReadFile(CACertPath(dir))
		if _, err := LoadOrCreateCA(dir); err == nil {
			t.Fatal("LoadOrCreateCA accepted an unconstrained CA")
		}
		after, _ := os.ReadFile(CACertPath(dir))
		if string(before) != string(after) {
			t.Error("LoadOrCreateCA regenerated an invalid CA")
		}
	})

	t.Run("key does not match cert", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "ca")
		mustCA(t, dir)
		other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("key: %v", err)
		}
		der, _ := x509.MarshalECPrivateKey(other)
		if err := os.WriteFile(CAKeyPath(dir), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			t.Fatalf("write key: %v", err)
		}
		if _, err := LoadCA(dir); err == nil {
			t.Fatal("LoadCA accepted a key that does not match the certificate")
		}
	})
}

func TestCAExpiredNeverRegeneratedAndRefusesLeaves(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	oldTime := time.Now().Add(-caValidity - 2*time.Hour)
	certPEM, keyPEM, err := generateCA(oldTime)
	if err != nil {
		t.Fatalf("generate expired CA: %v", err)
	}
	if err := os.WriteFile(CACertPath(dir), certPEM, 0o644); err != nil { //nolint:gosec // test fixture certificate.
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(CAKeyPath(dir), keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	beforeCert, _ := os.ReadFile(CACertPath(dir))
	ca, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatalf("LoadOrCreateCA expired CA: %v", err)
	}
	if !ca.Expired(time.Now()) {
		t.Error("expired CA reported as valid")
	}
	afterCert, _ := os.ReadFile(CACertPath(dir))
	if string(beforeCert) != string(afterCert) {
		t.Error("expired CA was regenerated")
	}
	if _, err := ca.LeafAt(PermittedCAHost, time.Now()); err == nil {
		t.Error("expired CA issued a leaf")
	}
}

func TestRemoveCA(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	mustCA(t, dir)
	if err := RemoveCA(dir); err != nil {
		t.Fatalf("RemoveCA: %v", err)
	}
	for _, path := range []string{CACertPath(dir), CAKeyPath(dir)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s still exists (err=%v)", path, err)
		}
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("empty CA dir still exists (err=%v)", err)
	}
	if err := RemoveCA(dir); err != nil {
		t.Errorf("RemoveCA on missing dir: %v", err)
	}

	// A symlinked file is refused rather than followed.
	dir2 := filepath.Join(t.TempDir(), "ca")
	mustCA(t, dir2)
	realCert := filepath.Join(t.TempDir(), "real.crt")
	data, _ := os.ReadFile(CACertPath(dir2))
	_ = os.WriteFile(realCert, data, 0o644) //nolint:gosec // test fixture certificate.
	_ = os.Remove(CACertPath(dir2))
	_ = os.Symlink(realCert, CACertPath(dir2))
	if err := RemoveCA(dir2); err == nil {
		t.Error("RemoveCA followed a symlinked certificate")
	}
	if _, err := os.Stat(realCert); err != nil {
		t.Errorf("RemoveCA removed the symlink target: %v", err)
	}
}

func TestDefaultCADirUsesXDG(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	got, err := DefaultCADir()
	if err != nil {
		t.Fatalf("DefaultCADir: %v", err)
	}
	want := filepath.Join(xdg, "crucible", "ca")
	if got != want {
		t.Errorf("DefaultCADir = %q, want %q", got, want)
	}
}

func TestCAValidityIsTwoYearsAndSubjectHasNoHostname(t *testing.T) {
	if caValidity != 2*365*24*time.Hour {
		t.Fatalf("caValidity = %v, want two years", caValidity)
	}
	ca := mustCA(t, filepath.Join(t.TempDir(), "ca"))
	cert := ca.Cert()
	if cert.Subject.CommonName != "crucible relay CA" {
		t.Errorf("CA subject CommonName = %q, want %q", cert.Subject.CommonName, "crucible relay CA")
	}
	if len(cert.Subject.Organization) != 0 {
		t.Errorf("CA subject Organization = %v, want none", cert.Subject.Organization)
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		for _, field := range cert.Subject.Names {
			s, ok := field.Value.(string)
			if ok && strings.Contains(strings.ToLower(s), strings.ToLower(host)) {
				t.Errorf("CA subject %q contains the machine name %q", cert.Subject, host)
			}
		}
	}
	validFor := time.Until(cert.NotAfter)
	if validFor > caValidity+time.Hour || validFor < caValidity-24*time.Hour {
		t.Errorf("CA valid for %v from now, want about two years (%v)", validFor, caValidity)
	}
}

func TestCAKeyCreatedExclusively(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ca.key")
	const existing = "existing key contents"
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatalf("write existing key: %v", err)
	}
	err := writeNewKey(path, []byte("new key contents"))
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("writeNewKey over an existing key error = %v, want fs.ErrExist", err)
	}
	data, readErr := os.ReadFile(path) // #nosec G304 -- test fixture key path.
	if readErr != nil {
		t.Fatalf("read existing key: %v", readErr)
	}
	if string(data) != existing {
		t.Errorf("writeNewKey overwrote the existing key: %q", data)
	}
}
