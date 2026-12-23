// Package hubkey holds the hub's encryption key file handling, key derivation
// and authenticated encryption shared by the gateway payload store and the API
// event store.
package hubkey

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// PayloadKeySize is the size in bytes of the key file and its AES-256 keys.
	PayloadKeySize = 32

	// payloadPseudonymInfo is the fixed HKDF info string that derives the
	// pseudonym key from the payload key. Changing it changes every pseudonym,
	// so it is part of the on-disk format.
	payloadPseudonymInfo = "crucible payload pseudonyms v1"

	// eventContentInfo is the fixed HKDF info string that derives the event
	// content encryption key from the same key file.
	eventContentInfo = "crucible event content v1"

	// EventContentVersion is the first byte of a sealed event content value.
	EventContentVersion byte = 0x01

	// eventContentAADPrefix is prepended to the event ID to form the
	// additional authenticated data of sealed event content.
	eventContentAADPrefix = "crucible event v1\x00"
)

var (
	// ErrPayloadKeyMissing means the configured key file does not exist.
	ErrPayloadKeyMissing = errors.New("hubkey: payload key file not found")
	// ErrPayloadKeyExists means keygen refuses to overwrite a file.
	ErrPayloadKeyExists = errors.New("hubkey: payload key file already exists")
	// ErrPayloadKeySymlink means the key file is a symbolic link.
	ErrPayloadKeySymlink = errors.New("hubkey: payload key file is a symlink")
	// ErrPayloadKeyMode means the key file is readable or writable by group or
	// other. Only the owner may reach it.
	ErrPayloadKeyMode = errors.New("hubkey: payload key file mode is wider than 0600")
	// ErrPayloadKeySize means the key file is not exactly 32 bytes.
	ErrPayloadKeySize = errors.New("hubkey: payload key file must be 32 bytes")
)

// PayloadKey is the key material derived from the hub key file: the AES-256
// key for stored payload blocks, the derived key for stable pseudonyms and the
// derived key for encrypted event content. It is never logged or printed.
type PayloadKey struct {
	key             [PayloadKeySize]byte
	pseudonymKey    []byte
	eventContentKey []byte
}

// NewPayloadKey builds a key from 32 raw bytes and derives the pseudonym and
// event content keys.
func NewPayloadKey(raw []byte) (*PayloadKey, error) {
	if len(raw) != PayloadKeySize {
		return nil, ErrPayloadKeySize
	}
	var k PayloadKey
	copy(k.key[:], raw)

	pseudonym, err := hkdf.Key(sha256.New, raw, nil, payloadPseudonymInfo, sha256.Size)
	if err != nil {
		return nil, fmt.Errorf("hubkey: derive pseudonym key: %w", err)
	}
	content, err := hkdf.Key(sha256.New, raw, nil, eventContentInfo, sha256.Size)
	if err != nil {
		return nil, fmt.Errorf("hubkey: derive event content key: %w", err)
	}
	k.pseudonymKey = pseudonym
	k.eventContentKey = content
	return &k, nil
}

// WritePayloadKey creates a new key file containing 32 random bytes. The file
// is created with mode 0600 and the operation fails if the path already exists.
// Missing parent folders are created with mode 0700. The key bytes are never
// returned or printed.
func WritePayloadKey(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("hubkey: payload key path is empty")
	}

	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("hubkey: create payload key directory: %w", err)
		}
	}

	raw := make([]byte, PayloadKeySize)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return fmt.Errorf("hubkey: generate payload key: %w", err)
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // operator-chosen path
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrPayloadKeyExists
		}
		return fmt.Errorf("hubkey: create payload key file: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return fmt.Errorf("hubkey: write payload key file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("hubkey: close payload key file: %w", err)
	}
	return nil
}

// LoadPayloadKey reads a payload key file. It refuses a symlink, a non-regular
// file, a file readable or writable by anyone but the owner (mode wider than
// 0600), and a file that is not exactly 32 bytes. The file's contents are never
// included in a returned error.
func LoadPayloadKey(path string) (*PayloadKey, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("hubkey: payload key path is empty")
	}

	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrPayloadKeyMissing
		}
		return nil, fmt.Errorf("hubkey: inspect payload key file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrPayloadKeySymlink
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("hubkey: payload key file is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, ErrPayloadKeyMode
	}
	if info.Size() != PayloadKeySize {
		return nil, ErrPayloadKeySize
	}

	raw, err := os.ReadFile(path) //nolint:gosec // operator-chosen path, checked above
	if err != nil {
		return nil, fmt.Errorf("hubkey: read payload key file: %w", err)
	}
	return NewPayloadKey(raw)
}

func sealWithKey(key []byte, plain, aad []byte) (nonce, ciphertext []byte, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, fmt.Errorf("hubkey: create cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, fmt.Errorf("hubkey: create GCM: %w", err)
	}

	nonce = make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, fmt.Errorf("hubkey: generate nonce: %w", err)
	}
	return nonce, gcm.Seal(nil, nonce, plain, aad), nil
}

func openWithKey(key, nonce, ciphertext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("hubkey: create cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("hubkey: create GCM: %w", err)
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, errors.New("hubkey: payload block nonce has the wrong size")
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, errors.New("hubkey: payload block failed to decrypt")
	}
	return plain, nil
}

// Encrypt seals plain with AES-256-GCM under a fresh random 12-byte nonce. aad
// is authenticated but not stored; callers pass the block hash.
func (k *PayloadKey) Encrypt(plain, aad []byte) (nonce, ciphertext []byte, err error) {
	return sealWithKey(k.key[:], plain, aad)
}

// Decrypt opens ciphertext sealed by Encrypt. The same aad must be supplied;
// a wrong key, a changed ciphertext or a different aad fails authentication.
func (k *PayloadKey) Decrypt(nonce, ciphertext, aad []byte) ([]byte, error) {
	return openWithKey(k.key[:], nonce, ciphertext, aad)
}

// eventContentAAD binds sealed event content to its event ID.
func eventContentAAD(eventID string) []byte {
	aad := make([]byte, 0, len(eventContentAADPrefix)+len(eventID))
	aad = append(aad, eventContentAADPrefix...)
	return append(aad, eventID...)
}

// SealEventContent encrypts the event JSON under the derived event content key.
// The result is the version byte 0x01, a random 12-byte nonce and the
// AES-256-GCM ciphertext. The additional authenticated data is
// "crucible event v1\x00" followed by eventID, so sealed content cannot be
// moved to another event row.
func (k *PayloadKey) SealEventContent(eventID string, plain []byte) ([]byte, error) {
	nonce, ciphertext, err := sealWithKey(k.eventContentKey, plain, eventContentAAD(eventID))
	if err != nil {
		return nil, fmt.Errorf("hubkey: seal event content: %w", err)
	}
	out := make([]byte, 0, 1+len(nonce)+len(ciphertext))
	out = append(out, EventContentVersion)
	out = append(out, nonce...)
	out = append(out, ciphertext...)
	return out, nil
}

// OpenEventContent opens content sealed by SealEventContent for eventID. A
// wrong key, a changed byte, a different event ID or an unsupported version
// fails authentication. Its errors never contain decrypted content.
func (k *PayloadKey) OpenEventContent(eventID string, content []byte) ([]byte, error) {
	block, err := aes.NewCipher(k.eventContentKey)
	if err != nil {
		return nil, fmt.Errorf("hubkey: create cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("hubkey: create GCM: %w", err)
	}
	if len(content) < 1+gcm.NonceSize() {
		return nil, errors.New("hubkey: event content is too short")
	}
	if content[0] != EventContentVersion {
		return nil, errors.New("hubkey: unsupported event content version")
	}
	nonce := content[1 : 1+gcm.NonceSize()]
	ciphertext := content[1+gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, eventContentAAD(eventID))
	if err != nil {
		return nil, errors.New("hubkey: event content failed to decrypt")
	}
	return plain, nil
}

// pseudonym returns the first 10 hex characters of HMAC-SHA256(key, value).
func (k *PayloadKey) pseudonym(value string) string {
	mac := hmac.New(sha256.New, k.pseudonymKey)
	_, _ = mac.Write([]byte(value))
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:5])
}

// isHex10 reports whether s is exactly 10 lowercase hex characters.
func isHex10(s string) bool {
	if len(s) != 10 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLowerHex := c >= 'a' && c <= 'f'
		if !isDigit && !isLowerHex {
			return false
		}
	}
	return true
}

// PseudonymEmail returns the stable pseudonym for an email address. An address
// already in pseudonym.invalid is returned unchanged, so a second pseudonym
// pass is idempotent.
func (k *PayloadKey) PseudonymEmail(email string) string {
	if isPseudonymEmail(email) {
		return email
	}
	return "user-" + k.pseudonym(email) + "@pseudonym.invalid"
}

// PseudonymAccountID returns the stable pseudonym for metadata.user_id's
// account_uuid. An already pseudonymized value is returned unchanged.
func (k *PayloadKey) PseudonymAccountID(id string) string {
	if strings.HasPrefix(id, "acct-") && isHex10(strings.TrimPrefix(id, "acct-")) {
		return id
	}
	return "acct-" + k.pseudonym(id)
}

// PseudonymDeviceID returns the stable pseudonym for metadata.user_id's
// device_id. An already pseudonymized value is returned unchanged.
func (k *PayloadKey) PseudonymDeviceID(id string) string {
	if strings.HasPrefix(id, "dev-") && isHex10(strings.TrimPrefix(id, "dev-")) {
		return id
	}
	return "dev-" + k.pseudonym(id)
}
