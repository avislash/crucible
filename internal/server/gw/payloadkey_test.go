package gw

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func randomKeyBytes(t *testing.T) []byte {
	t.Helper()
	raw := make([]byte, PayloadKeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate random key: %v", err)
	}
	return raw
}

func TestWritePayloadKeyCreatesPrivateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "payload.key")

	if err := WritePayloadKey(path); err != nil {
		t.Fatalf("WritePayloadKey: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %o, want 600", info.Mode().Perm())
	}
	if info.Size() != PayloadKeySize {
		t.Errorf("key file size = %d, want %d", info.Size(), PayloadKeySize)
	}

	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("stat key folder: %v", err)
	}
	if parent.Mode().Perm() != 0o700 {
		t.Errorf("key folder mode = %o, want 700", parent.Mode().Perm())
	}

	// A second keygen must not overwrite the existing key.
	if err := WritePayloadKey(path); !errors.Is(err, ErrPayloadKeyExists) {
		t.Fatalf("second WritePayloadKey error = %v, want ErrPayloadKeyExists", err)
	}
}

func TestLoadPayloadKeyAcceptsPrivateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payload.key")
	if err := WritePayloadKey(path); err != nil {
		t.Fatalf("WritePayloadKey: %v", err)
	}
	key, err := LoadPayloadKey(path)
	if err != nil {
		t.Fatalf("LoadPayloadKey: %v", err)
	}

	plain := []byte("payload text")
	aad := testHash(1)
	nonce, ciphertext, err := key.Encrypt(plain, aad)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	got, err := key.Decrypt(nonce, ciphertext, aad)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("Decrypt = %q, want %q", got, plain)
	}
}

func TestLoadPayloadKeyRefusesUnsafeFiles(t *testing.T) {
	raw := randomKeyBytes(t)

	t.Run("missing", func(t *testing.T) {
		_, err := LoadPayloadKey(filepath.Join(t.TempDir(), "missing.key"))
		if !errors.Is(err, ErrPayloadKeyMissing) {
			t.Fatalf("error = %v, want ErrPayloadKeyMissing", err)
		}
	})

	t.Run("wide mode", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "payload.key")
		if err := os.WriteFile(path, raw, 0o644); err != nil { //nolint:gosec // the test needs a wide mode
			t.Fatalf("write key file: %v", err)
		}
		if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // the test needs a wide mode
			t.Fatalf("chmod key file: %v", err)
		}
		_, err := LoadPayloadKey(path)
		if !errors.Is(err, ErrPayloadKeyMode) {
			t.Fatalf("error = %v, want ErrPayloadKeyMode", err)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		realPath := filepath.Join(dir, "real.key")
		if err := os.WriteFile(realPath, raw, 0o600); err != nil {
			t.Fatalf("write key file: %v", err)
		}
		link := filepath.Join(dir, "link.key")
		if err := os.Symlink(realPath, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_, err := LoadPayloadKey(link)
		if !errors.Is(err, ErrPayloadKeySymlink) {
			t.Fatalf("error = %v, want ErrPayloadKeySymlink", err)
		}
	})

	t.Run("wrong size", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "payload.key")
		if err := os.WriteFile(path, raw[:PayloadKeySize-1], 0o600); err != nil {
			t.Fatalf("write key file: %v", err)
		}
		_, err := LoadPayloadKey(path)
		if !errors.Is(err, ErrPayloadKeySize) {
			t.Fatalf("error = %v, want ErrPayloadKeySize", err)
		}
	})
}

func TestPayloadEncryption(t *testing.T) {
	key, err := NewPayloadKey(randomKeyBytes(t))
	if err != nil {
		t.Fatalf("NewPayloadKey: %v", err)
	}
	plain := []byte("a request body with text")
	aad := testHash(1)

	nonce, ciphertext, err := key.Encrypt(plain, aad)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if bytes.Contains(ciphertext, plain) {
		t.Fatal("ciphertext contains the plaintext")
	}

	t.Run("round trip", func(t *testing.T) {
		got, err := key.Decrypt(nonce, ciphertext, aad)
		if err != nil {
			t.Fatalf("Decrypt: %v", err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("Decrypt = %q, want %q", got, plain)
		}
	})

	t.Run("wrong key", func(t *testing.T) {
		other, err := NewPayloadKey(randomKeyBytes(t))
		if err != nil {
			t.Fatalf("NewPayloadKey: %v", err)
		}
		if _, err := other.Decrypt(nonce, ciphertext, aad); err == nil {
			t.Fatal("Decrypt with the wrong key succeeded")
		}
	})

	t.Run("tampered ciphertext", func(t *testing.T) {
		changed := append([]byte(nil), ciphertext...)
		changed[0] ^= 0x01
		if _, err := key.Decrypt(nonce, changed, aad); err == nil {
			t.Fatal("Decrypt of a changed ciphertext succeeded")
		}
	})

	t.Run("swapped aad", func(t *testing.T) {
		if _, err := key.Decrypt(nonce, ciphertext, testHash(2)); err == nil {
			t.Fatal("Decrypt with a different aad succeeded")
		}
	})
}

func TestPseudonymsAreStableAndDistinct(t *testing.T) {
	key, err := NewPayloadKey(randomKeyBytes(t))
	if err != nil {
		t.Fatalf("NewPayloadKey: %v", err)
	}

	first := key.PseudonymEmail("someone@example.org")
	if again := key.PseudonymEmail("someone@example.org"); again != first {
		t.Errorf("same email gave %q then %q", first, again)
	}
	other := key.PseudonymEmail("other@example.org")
	if other == first {
		t.Errorf("different emails share pseudonym %q", first)
	}
	if len(first) != len("user-0123456789@pseudonym.invalid") || first[len(first)-len("@pseudonym.invalid"):] != "@pseudonym.invalid" {
		t.Errorf("email pseudonym %q has the wrong shape", first)
	}

	account := key.PseudonymAccountID("account-1")
	if account[:5] != "acct-" || len(account) != 5+10 {
		t.Errorf("account pseudonym %q has the wrong shape", account)
	}
	if again := key.PseudonymAccountID("account-1"); again != account {
		t.Errorf("same account id gave %q then %q", account, again)
	}
	if key.PseudonymAccountID("account-2") == account {
		t.Error("different account ids share a pseudonym")
	}

	device := key.PseudonymDeviceID("device-1")
	if device[:4] != "dev-" || len(device) != 4+10 {
		t.Errorf("device pseudonym %q has the wrong shape", device)
	}
	if key.PseudonymDeviceID("device-2") == device {
		t.Error("different device ids share a pseudonym")
	}
}
