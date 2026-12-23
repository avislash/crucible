package api

import (
	"bytes"
	"strings"
	"testing"

	"github.com/avislash/crucible/internal/server/gw"
)

// TestSplitRequestMapKeyRedaction checks that secret-shaped JSON object keys,
// not just values, are masked before a request block is stored, and that an
// email-shaped key is pseudonymized like a value.
func TestSplitRequestMapKeyRedaction(t *testing.T) {
	key, err := gw.NewPayloadKey(bytes.Repeat([]byte{0x42}, gw.PayloadKeySize))
	if err != nil {
		t.Fatalf("NewPayloadKey: %v", err)
	}

	// Build the fake secret at run time so the source holds no token-shaped
	// fixture.
	secret := "sk-ant-" + "oat01-" + strings.Repeat("k", 12)

	// Sanity check: the same secret in a map value is redacted.
	valueBody := []byte(`{"messages":[{"role":"user","content":{"key":"` + secret + `"}}]}`)
	_, _, valueBlocks, _, valueIncomplete := gw.SplitRequest(valueBody, key)
	if valueIncomplete || len(valueBlocks) != 1 {
		t.Fatalf("value body: incomplete=%v blocks=%d", valueIncomplete, len(valueBlocks))
	}
	if strings.Contains(string(valueBlocks[0].Plain), secret) {
		t.Fatalf("value redaction did not run")
	}

	// The same secret as a map key.
	keyBody := []byte(`{"messages":[{"role":"user","content":{"` + secret + `":"value"}}]}`)
	_, _, keyBlocks, _, keyIncomplete := gw.SplitRequest(keyBody, key)
	if keyIncomplete || len(keyBlocks) != 1 {
		t.Fatalf("key body: incomplete=%v blocks=%d", keyIncomplete, len(keyBlocks))
	}

	// Do not print the block on failure: before the fix it still held the key.
	if strings.Contains(string(keyBlocks[0].Plain), secret) {
		t.Fatal("map key redaction did not run; a secret-shaped key survived into the stored block")
	}
	if !strings.Contains(string(keyBlocks[0].Plain), "[redacted:anthropic]") {
		t.Errorf("stored block does not contain the masked key marker: %s", keyBlocks[0].Plain)
	}

	// An email-shaped key is pseudonymized. Build it at run time so the source
	// holds no email fixture.
	email := "someone" + "@" + "example.org"
	emailBody := []byte(`{"messages":[{"role":"user","content":{"` + email + `":"value"}}]}`)
	_, _, emailBlocks, _, emailIncomplete := gw.SplitRequest(emailBody, key)
	if emailIncomplete || len(emailBlocks) != 1 {
		t.Fatalf("email body: incomplete=%v blocks=%d", emailIncomplete, len(emailBlocks))
	}
	plain := string(emailBlocks[0].Plain)
	if strings.Contains(plain, email) {
		t.Fatal("an email-shaped map key survived into the stored block")
	}
	if !strings.Contains(plain, "@pseudonym.invalid") {
		t.Errorf("stored block does not contain the key's email pseudonym: %s", plain)
	}
}

// TestSplitRequestMapKeyCollisionKeepsBoth checks that two keys which mask to
// the same name both survive, with a stable counter on the second.
func TestSplitRequestMapKeyCollisionKeepsBoth(t *testing.T) {
	key, err := gw.NewPayloadKey(bytes.Repeat([]byte{0x43}, gw.PayloadKeySize))
	if err != nil {
		t.Fatalf("NewPayloadKey: %v", err)
	}

	first := "sk-ant-" + "oat01-" + strings.Repeat("a", 12)
	second := "sk-ant-" + "api03-" + strings.Repeat("b", 12)
	body := []byte(`{"messages":[{"role":"user","content":{"` + first + `":"one","` + second + `":"two"}}]}`)

	_, _, blocks, _, incomplete := gw.SplitRequest(body, key)
	if incomplete || len(blocks) != 1 {
		t.Fatalf("incomplete=%v blocks=%d", incomplete, len(blocks))
	}
	plain := string(blocks[0].Plain)
	for _, secret := range []string{first, second} {
		if strings.Contains(plain, secret) {
			t.Fatal("a secret-shaped map key survived into the stored block")
		}
	}
	if !strings.Contains(plain, `"[redacted:anthropic]"`) ||
		!strings.Contains(plain, `"[redacted:anthropic]#2"`) {
		t.Errorf("colliding keys were not both kept with a counter: %s", plain)
	}
	for _, value := range []string{`"one"`, `"two"`} {
		if !strings.Contains(plain, value) {
			t.Errorf("a colliding key's value was lost: %s", plain)
		}
	}
}
