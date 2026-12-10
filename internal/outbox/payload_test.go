package outbox

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestJSONStringLenMatchesEncoding(t *testing.T) {
	cases := []string{
		"",
		"plain ascii",
		`quote" and back\slash`,
		"\x00\x01\x1f",
		"\b\f\n\r\t",
		"<>&",
		"日本語",
		"😀",
		string([]byte{0xff}),
		"\u2028",
		"\u2029",
		"a\x7fb",
	}
	for _, s := range cases {
		encoded, err := marshalNoEscape(s)
		if err != nil {
			t.Fatalf("marshalNoEscape(%q): %v", s, err)
		}
		if got := jsonStringLen(s); got != len(encoded) {
			t.Errorf("jsonStringLen(%q) = %d, want %d (%q)", s, got, len(encoded), encoded)
		}
	}
}

func TestTruncationMarkerIsOutboxTruncated(t *testing.T) {
	if outboxTruncatedKey != "outbox_truncated" {
		t.Fatalf("outboxTruncatedKey = %q, want the literal %q", outboxTruncatedKey, "outbox_truncated")
	}
	m := map[string]any{"big": strings.Repeat("a", maxPayloadBytes+1024)}
	encoded, truncated, _, err := prepareData(m)
	if err != nil {
		t.Fatalf("prepareData: %v", err)
	}
	if !truncated {
		t.Fatal("prepareData did not truncate")
	}
	var data map[string]any
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if data["outbox_truncated"] != true {
		t.Errorf("outbox_truncated = %v, want true", data["outbox_truncated"])
	}
	if _, ok := data["truncated"]; ok {
		t.Error("truncated data used the hook's \"truncated\" key instead of outbox_truncated")
	}
}

func TestPrepareDataOverwritesExistingMarker(t *testing.T) {
	m := map[string]any{
		outboxTruncatedKey: false,
		"original_bytes":   1,
		"big":              strings.Repeat("a", 6<<20),
	}
	encoded, truncated, originalBytes, err := prepareData(m)
	if err != nil {
		t.Fatalf("prepareData: %v", err)
	}
	if !truncated {
		t.Fatal("prepareData did not truncate")
	}
	if originalBytes <= maxPayloadBytes {
		t.Errorf("original_bytes = %d, want more than %d", originalBytes, maxPayloadBytes)
	}
	if !json.Valid(encoded) {
		t.Error("truncated data is not valid JSON")
	}
	if len(encoded) > maxPayloadBytes {
		t.Errorf("truncated data is %d bytes, want at most %d", len(encoded), maxPayloadBytes)
	}
	var data map[string]any
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if data[outboxTruncatedKey] != true {
		t.Errorf("%s = %v, want true", outboxTruncatedKey, data[outboxTruncatedKey])
	}
	// The caller's map must not be changed.
	if m[outboxTruncatedKey] != false || m["original_bytes"] != 1 {
		t.Errorf("prepareData changed the caller's data: %v", m)
	}
}
