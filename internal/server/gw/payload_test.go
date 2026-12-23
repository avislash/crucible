package gw

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func testHash(b byte) []byte {
	return bytes.Repeat([]byte{b}, 32)
}

func testPayloadKey(t *testing.T) *PayloadKey {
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

func encodeBody(t *testing.T, body map[string]any) []byte {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return encoded
}

func sampleBody(t *testing.T, secret, email string, messages []any) []byte {
	t.Helper()
	return encodeBody(t, map[string]any{
		"model": "claude-test",
		"system": []any{
			map[string]any{"type": "text", "text": "You are a helpful agent. " + secret},
			map[string]any{"type": "text", "text": "Contact " + email},
		},
		"tools": []any{
			map[string]any{
				"name":         "Bash",
				"description":  "Run commands. " + secret,
				"input_schema": map[string]any{"type": "object"},
			},
		},
		"messages": messages,
		"metadata": map[string]any{
			"user_id": `{"device_id":"device-raw-1","account_uuid":"account-raw-1","session_id":"sess-1"}`,
		},
		"max_tokens": 100,
		"stream":     true,
	})
}

func plaintexts(skeleton []byte, blocks []ContentBlock) [][]byte {
	all := make([][]byte, 0, len(blocks)+1)
	all = append(all, skeleton)
	for _, block := range blocks {
		all = append(all, block.Plain)
	}
	return all
}

func TestSplitRequestRedactsAndPseudonymizes(t *testing.T) {
	key := testPayloadKey(t)
	secret := "sk-ant-oat01-another-test-token" //nolint:gosec // fake test token
	email := "someone@example.org"
	messages := []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "email me at " + email + " with " + secret},
		}},
	}
	body := sampleBody(t, secret, email, messages)

	skeleton, skeletonHash, blocks, ordered, incomplete := SplitRequest(body, key)
	if incomplete {
		t.Fatal("SplitRequest marked a valid body incomplete")
	}
	if len(blocks) != 2+1+len(messages) {
		t.Fatalf("blocks = %d, want %d", len(blocks), 2+1+len(messages))
	}
	if len(ordered) != len(blocks) {
		t.Fatalf("ordered hashes = %d, want %d", len(ordered), len(blocks))
	}
	sum := sha256.Sum256(skeleton)
	if !bytes.Equal(skeletonHash, sum[:]) {
		t.Fatal("skeleton hash does not cover the skeleton bytes")
	}

	for _, plain := range plaintexts(skeleton, blocks) {
		text := string(plain)
		for _, forbidden := range []string{secret, email, "device-raw-1", "account-raw-1"} {
			if strings.Contains(text, forbidden) {
				t.Errorf("stored plaintext contains %q: %s", forbidden, text)
			}
		}
	}

	// The pseudonyms are present and stable.
	var skel map[string]any
	if err := json.Unmarshal(skeleton, &skel); err != nil {
		t.Fatalf("decode skeleton: %v", err)
	}
	metadata, ok := skel["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("skeleton metadata = %v", skel["metadata"])
	}
	userID, ok := metadata["user_id"].(string)
	if !ok {
		t.Fatalf("skeleton user_id = %v", metadata["user_id"])
	}
	var user map[string]any
	if err := json.Unmarshal([]byte(userID), &user); err != nil {
		t.Fatalf("decode user_id: %v", err)
	}
	if got, _ := user["account_uuid"].(string); !strings.HasPrefix(got, "acct-") || len(got) != 15 {
		t.Errorf("account_uuid = %q, want acct- plus 10 hex", got)
	}
	if got, _ := user["device_id"].(string); !strings.HasPrefix(got, "dev-") || len(got) != 14 {
		t.Errorf("device_id = %q, want dev- plus 10 hex", got)
	}

	found := false
	for _, block := range blocks {
		if strings.Contains(string(block.Plain), "@pseudonym.invalid") {
			found = true
		}
	}
	if !found {
		t.Error("no block contains the email pseudonym")
	}
}

func TestSplitRequestStoresSharedBlocksOnce(t *testing.T) {
	key := testPayloadKey(t)
	systemAndTools := sampleBody(t, "no-secret-here", "someone@example.org", []any{
		map[string]any{"role": "user", "content": "first"},
	})
	nextTurn := sampleBody(t, "no-secret-here", "someone@example.org", []any{
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "reply"},
		map[string]any{"role": "user", "content": "second"},
	})

	_, _, firstBlocks, _, _ := SplitRequest(systemAndTools, key)
	_, _, nextBlocks, _, _ := SplitRequest(nextTurn, key)

	firstHashes := map[string]struct{}{}
	for _, block := range firstBlocks {
		firstHashes[hex.EncodeToString(block.Hash)] = struct{}{}
	}
	shared := 0
	for _, block := range nextBlocks {
		if _, ok := firstHashes[hex.EncodeToString(block.Hash)]; ok {
			shared++
		}
	}
	// Two system blocks and one tool definition are shared; the first message
	// is shared too.
	if shared != 4 {
		t.Errorf("shared blocks = %d, want 4 (two system, one tool, first message)", shared)
	}
}

func TestReassembleRequestEqualsRedactedBody(t *testing.T) {
	key := testPayloadKey(t)
	secret := "sk-ant-oat01-another-test-token" //nolint:gosec // fake test token
	email := "someone@example.org"
	body := sampleBody(t, secret, email, []any{
		map[string]any{"role": "user", "content": "hello " + email},
		map[string]any{"role": "assistant", "content": "hi " + secret},
	})

	skeleton, _, blocks, _, incomplete := SplitRequest(body, key)
	if incomplete {
		t.Fatal("valid body marked incomplete")
	}
	lookup := func(hash []byte) ([]byte, error) {
		for _, block := range blocks {
			if bytes.Equal(block.Hash, hash) {
				return block.Plain, nil
			}
		}
		return nil, ErrPayloadBlockMissingForTest
	}
	reassembled, err := ReassembleRequest(skeleton, lookup)
	if err != nil {
		t.Fatalf("ReassembleRequest: %v", err)
	}

	value, err := decodeJSON(body)
	if err != nil {
		t.Fatalf("decode original: %v", err)
	}
	want := value.(map[string]any)
	redactRequest(want, key)
	if !reflect.DeepEqual(reassembled, want) {
		t.Fatalf("reassembled request differs from the redacted original:\n got: %#v\nwant: %#v", reassembled, want)
	}

	encoded, err := json.Marshal(reassembled)
	if err != nil {
		t.Fatalf("marshal reassembled: %v", err)
	}
	for _, forbidden := range []string{secret, email, "device-raw-1", "account-raw-1"} {
		if bytes.Contains(encoded, []byte(forbidden)) {
			t.Errorf("reassembled request contains %q", forbidden)
		}
	}
}

func TestBuildResponseBlockRedacts(t *testing.T) {
	key := testPayloadKey(t)
	response := encodeBody(t, map[string]any{
		"type": "message",
		"role": "assistant",
		"content": []any{
			map[string]any{"type": "text", "text": "done; mail someone@example.org with sk-ant-oat01-another-test-token"},
		},
	})

	plain, hash, ok := BuildResponseBlock(response, key)
	if !ok {
		t.Fatal("BuildResponseBlock reported failure")
	}
	sum := sha256.Sum256(plain)
	if !bytes.Equal(hash, sum[:]) {
		t.Fatal("response hash does not cover its bytes")
	}
	for _, forbidden := range []string{"someone@example.org", "sk-ant-oat01-another-test-token"} {
		if bytes.Contains(plain, []byte(forbidden)) {
			t.Errorf("stored response contains %q", forbidden)
		}
	}
	if !bytes.Contains(plain, []byte("@pseudonym.invalid")) {
		t.Error("stored response has no email pseudonym")
	}
}

func TestBuildResponseBlockDropsThinkingText(t *testing.T) {
	key := testPayloadKey(t)
	response := encodeBody(t, map[string]any{
		"type": "message",
		"role": "assistant",
		"content": []any{
			map[string]any{
				"type":      "thinking",
				"thinking":  "private reasoning",
				"signature": "sig-abcdef",
			},
			map[string]any{"type": "text", "text": "answer"},
		},
	})
	plain, _, ok := BuildResponseBlock(response, key)
	if !ok {
		t.Fatal("BuildResponseBlock reported failure")
	}
	if bytes.Contains(plain, []byte("private reasoning")) || bytes.Contains(plain, []byte("sig-abcdef")) {
		t.Fatalf("stored response kept thinking text or signature: %s", plain)
	}
	var msg struct {
		Content []struct {
			Type            string `json:"type"`
			SignatureLength int    `json:"signature_length"`
			Text            string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(plain, &msg); err != nil {
		t.Fatalf("decode stored response: %v", err)
	}
	if len(msg.Content) != 2 || msg.Content[0].Type != "thinking" ||
		msg.Content[0].SignatureLength != len("sig-abcdef") {
		t.Errorf("content = %+v, want a thinking block with signature_length %d", msg.Content, len("sig-abcdef"))
	}
	if msg.Content[1].Type != "text" || msg.Content[1].Text != "answer" {
		t.Errorf("text block = %+v", msg.Content[1])
	}
}

func TestResponseAssemblerKeepsTextAndToolInputOnly(t *testing.T) {
	asm := newResponseAssembler()
	asm.start("claude-test")
	asm.startBlock(0, sseContentBlock{
		Type:      "thinking",
		Thinking:  "private reasoning",
		Signature: "sig-123",
	})
	asm.startBlock(1, sseContentBlock{Type: "text"})
	asm.delta(1, sseDelta{Type: "text_delta", Text: "done"})
	asm.startBlock(2, sseContentBlock{
		Type:  "tool_use",
		ID:    "toolu_1",
		Name:  "Bash",
		Input: json.RawMessage(`{}`),
	})
	asm.delta(2, sseDelta{Type: "input_json_delta", PartialJSON: `{"command":`})
	asm.delta(2, sseDelta{Type: "input_json_delta", PartialJSON: `"ls"}`})
	asm.setStopReason("tool_use")

	encoded := asm.message()
	if encoded == nil {
		t.Fatal("assembler produced no message")
	}
	if bytes.Contains(encoded, []byte("private reasoning")) {
		t.Fatal("assembled response contains thinking text")
	}

	var msg struct {
		Content []struct {
			Type            string         `json:"type"`
			Text            string         `json:"text"`
			ID              string         `json:"id"`
			Name            string         `json:"name"`
			Input           map[string]any `json:"input"`
			SignatureLength int            `json:"signature_length"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(encoded, &msg); err != nil {
		t.Fatalf("decode assembled message: %v", err)
	}
	if len(msg.Content) != 3 {
		t.Fatalf("content blocks = %d, want 3", len(msg.Content))
	}
	if msg.Content[0].Type != "thinking" || msg.Content[0].SignatureLength != len("sig-123") {
		t.Errorf("thinking block = %+v, want signature_length %d", msg.Content[0], len("sig-123"))
	}
	if msg.Content[1].Type != "text" || msg.Content[1].Text != "done" {
		t.Errorf("text block = %+v", msg.Content[1])
	}
	if msg.Content[2].Type != "tool_use" || msg.Content[2].ID != "toolu_1" ||
		msg.Content[2].Name != "Bash" || msg.Content[2].Input["command"] != "ls" {
		t.Errorf("tool_use block = %+v", msg.Content[2])
	}
	if msg.StopReason != "tool_use" {
		t.Errorf("stop_reason = %q, want tool_use", msg.StopReason)
	}
}

// ErrPayloadBlockMissingForTest is returned by test lookups when a hash is not
// present in the test's block set.
var ErrPayloadBlockMissingForTest = &payloadBlockMissingError{}

type payloadBlockMissingError struct{}

func (*payloadBlockMissingError) Error() string { return "test: payload block missing" }
