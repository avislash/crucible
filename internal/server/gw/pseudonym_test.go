package gw

import (
	"strings"
	"testing"
)

// TestSplitRequestLeavesExistingPseudonymUnchanged checks that an email
// address already in pseudonym.invalid is not pseudonymized a second time, so
// a gateway pseudonym passed through again stays byte-identical.
func TestSplitRequestLeavesExistingPseudonymUnchanged(t *testing.T) {
	key := testPayloadKey(t)
	email := "someone" + "@" + "example.org"
	pseudo := key.PseudonymEmail(email)
	if key.PseudonymEmail(pseudo) != pseudo {
		t.Fatalf("PseudonymEmail(pseudonym) = %q, want unchanged %q", key.PseudonymEmail(pseudo), pseudo)
	}

	body := encodeBody(t, map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "mail " + pseudo + " and " + email},
		},
	})
	_, _, blocks, _, incomplete := SplitRequest(body, key)
	if incomplete || len(blocks) != 1 {
		t.Fatalf("SplitRequest: incomplete=%v blocks=%d", incomplete, len(blocks))
	}
	plain := string(blocks[0].Plain)
	want := `mail ` + pseudo + ` and ` + pseudo
	if !strings.Contains(plain, want) {
		t.Errorf("block plaintext = %s, want it to contain %q", plain, want)
	}
	if got := strings.Count(plain, "@pseudonym.invalid"); got != 2 {
		t.Errorf("@pseudonym.invalid appears %d times, want 2 (no double hashing): %s", got, plain)
	}
}
