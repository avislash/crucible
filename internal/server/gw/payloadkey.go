package gw

import "github.com/avislash/crucible/internal/server/hubkey"

// The key material and encryption primitives live in hubkey so the event API
// can use the same key file and pseudonym derivation without importing gw.
// These aliases keep the gateway's existing API and tests unchanged.

// PayloadKeySize is the size in bytes of the AES-256 payload key.
const PayloadKeySize = hubkey.PayloadKeySize

var (
	// ErrPayloadKeyMissing means the configured key file does not exist.
	ErrPayloadKeyMissing = hubkey.ErrPayloadKeyMissing
	// ErrPayloadKeyExists means keygen refuses to overwrite a file.
	ErrPayloadKeyExists = hubkey.ErrPayloadKeyExists
	// ErrPayloadKeySymlink means the key file is a symbolic link.
	ErrPayloadKeySymlink = hubkey.ErrPayloadKeySymlink
	// ErrPayloadKeyMode means the key file is readable or writable by group or
	// other. Only the owner may reach it.
	ErrPayloadKeyMode = hubkey.ErrPayloadKeyMode
	// ErrPayloadKeySize means the key file is not exactly 32 bytes.
	ErrPayloadKeySize = hubkey.ErrPayloadKeySize
)

// PayloadKey is the AES-256-GCM key for stored payload blocks plus the derived
// keys used for stable pseudonyms and event content. It is never logged or
// printed.
type PayloadKey = hubkey.PayloadKey

// NewPayloadKey builds a key from 32 raw bytes and derives the pseudonym key.
func NewPayloadKey(raw []byte) (*PayloadKey, error) {
	return hubkey.NewPayloadKey(raw)
}

// WritePayloadKey creates a new key file containing 32 random bytes.
func WritePayloadKey(path string) error {
	return hubkey.WritePayloadKey(path)
}

// LoadPayloadKey reads a payload key file, refusing unsafe permissions, links
// and sizes.
func LoadPayloadKey(path string) (*PayloadKey, error) {
	return hubkey.LoadPayloadKey(path)
}
