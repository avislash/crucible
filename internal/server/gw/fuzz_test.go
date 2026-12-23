package gw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

// maxFuzzInput caps a fuzz input at a few MiB so a target cannot allocate
// without bound.
const maxFuzzInput = 2 << 20

type fuzzEventSink struct{}

func (fuzzEventSink) Send(event.Event) {}

type fuzzPayloadSink struct{}

func (fuzzPayloadSink) Record(CallPayload) {}

// FuzzSSEParser feeds arbitrary bytes to the incremental server-sent-events
// parser used by the gateway, with the response assembler enabled. Arbitrary
// data, chunk boundaries and malformed JSON must never panic.
func FuzzSSEParser(f *testing.F) {
	f.Add([]byte(testResponseSSE))
	f.Add([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":1}}}\n\n"))
	f.Add([]byte("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t\",\"name\":\"Bash\"}}\n\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"x\\\":1}\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"))
	f.Add([]byte("data: {\"type\":\"content_block_delta\",\"index\":-1,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n"))
	f.Add([]byte("data: not json\n\n"))
	f.Add([]byte("data: {\"type\":\"error\"}\n\n"))
	f.Add([]byte("event: ping\n\n"))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}

		r := newRecorder(context.Background(), fuzzEventSink{}, fuzzPayloadSink{}, io.Discard, time.Now(), "")
		// emitResponse and emitToolIntent wait for the request record; the
		// fuzz target has no request side, so mark it complete.
		close(r.reqParsed)
		p := newSSEParser(r)

		chunk := 1
		if len(data) > 0 {
			chunk = 1 + int(data[0]%64)
		}
		for len(data) > 0 {
			n := chunk
			if n > len(data) {
				n = len(data)
			}
			p.feed(data[:n])
			data = data[n:]
		}
		p.finish()

		if len(p.buf) != 0 {
			t.Fatalf("parser left %d buffered bytes after finish", len(p.buf))
		}
	})
}

// FuzzSplitRequest feeds arbitrary bytes to the request splitter and redactor.
// It checks that a non-incomplete result is a valid JSON skeleton whose hashes
// match the blocks, and that a planted secret-shaped string and a planted email
// address are masked wherever they appear, including as map keys.
func FuzzSplitRequest(f *testing.F) {
	// A fixed, deterministic key: the test never stores or prints it.
	key, err := NewPayloadKey(bytes.Repeat([]byte{7}, PayloadKeySize))
	if err != nil {
		f.Fatalf("NewPayloadKey: %v", err)
	}

	f.Add([]byte(`{}`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`null`))
	f.Add([]byte(`not json`))
	f.Add([]byte(`{"system":[{"type":"text","text":"hi"}],"messages":[]}`))
	f.Add([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`))
	if data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "gw", "claude-code-2.1.332", "02-post-v1_messages.json")); err == nil {
		var fixture struct {
			RequestBody json.RawMessage `json:"request_body"`
		}
		if json.Unmarshal(data, &fixture) == nil && len(fixture.RequestBody) > 0 {
			f.Add([]byte(fixture.RequestBody))
		}
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}

		skeleton, hash, blocks, ordered, incomplete := SplitRequest(data, key)
		if incomplete {
			if string(skeleton) != `{"incomplete":true}` {
				t.Fatalf("incomplete skeleton = %q", skeleton)
			}
			if len(hash) != sha256.Size {
				t.Fatalf("incomplete skeleton hash length = %d", len(hash))
			}
			if len(blocks) != 0 || len(ordered) != 0 {
				t.Fatalf("incomplete result has %d blocks and %d hashes", len(blocks), len(ordered))
			}
		} else {
			if !json.Valid(skeleton) {
				t.Fatalf("non-incomplete skeleton is not valid JSON: %q", skeleton)
			}
			sum := sha256.Sum256(skeleton)
			if !bytes.Equal(sum[:], hash) {
				t.Fatalf("skeleton hash does not match the skeleton bytes")
			}
			if len(blocks) != len(ordered) {
				t.Fatalf("%d blocks but %d ordered hashes", len(blocks), len(ordered))
			}
			for i, block := range blocks {
				if len(block.Hash) != sha256.Size {
					t.Fatalf("block %d hash length = %d", i, len(block.Hash))
				}
				sum := sha256.Sum256(block.Plain)
				if !bytes.Equal(sum[:], block.Hash) {
					t.Fatalf("block %d hash does not match its bytes", i)
				}
				if !bytes.Equal(block.Hash, ordered[i]) {
					t.Fatalf("block %d hash differs from the ordered hash", i)
				}
			}
		}

		// Plant a fake secret-shaped string and an example-domain email in a
		// valid request object, both as a map key and as values. Redaction must
		// remove them from the skeleton and every block.
		const (
			secret = "sk-ant-api03-fakefuzzsecret0123456789" //nolint:gosec // fake shape, not a credential
			email  = "someone@example.org"
		)
		planted := "pre " + secret + " " + email + " " + string(data)
		body, err := json.Marshal(map[string]any{
			planted: planted,
			"system": []any{
				map[string]any{"type": "text", "text": planted},
			},
			"tools": []any{
				map[string]any{
					"name":         planted,
					"description":  planted,
					"input_schema": map[string]any{planted: planted},
				},
			},
			"messages": []any{
				map[string]any{
					"role": "user",
					"content": []any{
						map[string]any{"type": "text", "text": planted},
					},
				},
			},
			"metadata": map[string]any{"user_id": planted},
		})
		if err != nil {
			t.Fatalf("marshal planted body: %v", err)
		}
		skeleton, _, blocks, _, incomplete = SplitRequest(body, key)
		if incomplete {
			t.Fatalf("valid planted request reported incomplete")
		}
		for _, plain := range plaintexts(skeleton, blocks) {
			if bytes.Contains(plain, []byte(secret)) {
				t.Fatalf("planted secret leaked into stored plaintext")
			}
			if bytes.Contains(plain, []byte(email)) {
				t.Fatalf("planted email leaked into stored plaintext")
			}
		}
	})
}
