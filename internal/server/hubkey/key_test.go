package hubkey

import (
	"bytes"
	"crypto/rand"
	"strings"
	"testing"
)

func randomKey(t *testing.T) *PayloadKey {
	t.Helper()
	raw := make([]byte, PayloadKeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	key, err := NewPayloadKey(raw)
	if err != nil {
		t.Fatalf("NewPayloadKey: %v", err)
	}
	return key
}

func TestEventContentFormatAndObjectBinding(t *testing.T) {
	key := randomKey(t)
	plain := []byte(`{"v":1,"id":"0123456789abcdef","data":{"prompt":"MARKER-7f3a"}}`)
	sealed, err := key.SealEventContent("0123456789abcdef", plain)
	if err != nil {
		t.Fatalf("SealEventContent: %v", err)
	}
	if len(sealed) < 1+12+16 {
		t.Fatalf("sealed content length = %d, want version + nonce + ciphertext", len(sealed))
	}
	if sealed[0] != EventContentVersion {
		t.Errorf("version byte = 0x%02x, want 0x%02x", sealed[0], EventContentVersion)
	}
	if bytes.Contains(sealed, []byte("MARKER")) {
		t.Fatal("sealed content contains the plaintext marker")
	}
	// Two seals use fresh nonces.
	sealedAgain, err := key.SealEventContent("0123456789abcdef", plain)
	if err != nil {
		t.Fatalf("second SealEventContent: %v", err)
	}
	if bytes.Equal(sealed, sealedAgain) {
		t.Error("two seals produced identical bytes; nonce was reused")
	}

	got, err := key.OpenEventContent("0123456789abcdef", sealed)
	if err != nil {
		t.Fatalf("OpenEventContent: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Errorf("opened = %q, want %q", got, plain)
	}

	t.Run("wrong event ID", func(t *testing.T) {
		if _, err := key.OpenEventContent("fedcba9876543210", sealed); err == nil {
			t.Fatal("OpenEventContent with another event ID succeeded")
		} else if strings.Contains(err.Error(), "MARKER") {
			t.Errorf("error contains content: %v", err)
		}
	})
	t.Run("wrong key", func(t *testing.T) {
		if _, err := randomKey(t).OpenEventContent("0123456789abcdef", sealed); err == nil {
			t.Fatal("OpenEventContent with the wrong key succeeded")
		}
	})
	t.Run("tampered byte", func(t *testing.T) {
		changed := append([]byte(nil), sealed...)
		changed[len(changed)-1] ^= 0x01
		if _, err := key.OpenEventContent("0123456789abcdef", changed); err == nil {
			t.Fatal("OpenEventContent of tampered content succeeded")
		}
	})
	t.Run("bad version", func(t *testing.T) {
		changed := append([]byte(nil), sealed...)
		changed[0] = 0x02
		if _, err := key.OpenEventContent("0123456789abcdef", changed); err == nil {
			t.Fatal("OpenEventContent accepted an unknown version")
		}
	})
}

func TestPseudonymsAreIdempotent(t *testing.T) {
	key := randomKey(t)
	email := "someone" + "@" + "example.org"
	pseudo := key.PseudonymEmail(email)
	if pseudo == email {
		t.Fatal("email was not pseudonymized")
	}
	once := key.RedactString("mail " + email)
	twice := key.RedactString(once)
	if once != twice {
		t.Errorf("second redaction changed the pseudonym: %q then %q", once, twice)
	}
	if once != "mail "+pseudo {
		t.Errorf("redacted string = %q, want %q", once, "mail "+pseudo)
	}
	if key.PseudonymEmail(pseudo) != pseudo {
		t.Errorf("PseudonymEmail(%q) changed the pseudonym", pseudo)
	}

	account := key.PseudonymAccountID("account-1")
	device := key.PseudonymDeviceID("device-1")
	raw := `{"account_uuid":"account-1","device_id":"device-1","session_id":"s"}`
	first := PseudonymizeUserID(raw, key)
	second := PseudonymizeUserID(first, key)
	if first != second {
		t.Errorf("second PseudonymizeUserID changed the result: %q then %q", first, second)
	}
	if !strings.Contains(first, account) || !strings.Contains(first, device) {
		t.Errorf("pseudonymized user id = %q, want %q and %q", first, account, device)
	}
}
