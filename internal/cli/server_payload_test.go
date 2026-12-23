package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/server/gw"
	"github.com/avislash/crucible/internal/server/store"
)

// fakePayloadWriter records stored calls for the retrying-opener test.
type fakePayloadWriter struct {
	mu     sync.Mutex
	blocks int
	calls  []store.ModelCall
}

func (w *fakePayloadWriter) InsertPayloadBlocks(_ context.Context, blocks []store.PayloadBlock) error {
	w.mu.Lock()
	w.blocks += len(blocks)
	w.mu.Unlock()
	return nil
}

func (w *fakePayloadWriter) InsertModelCall(_ context.Context, call store.ModelCall) error {
	w.mu.Lock()
	w.calls = append(w.calls, call)
	w.mu.Unlock()
	return nil
}

func (w *fakePayloadWriter) Close() {}

func TestOpenGWPayloadsRetriesUntilReady(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "payload.key")
	if err := gw.WritePayloadKey(keyPath); err != nil {
		t.Fatalf("WritePayloadKey: %v", err)
	}
	t.Setenv("CRUCIBLE_PAYLOAD_KEY_FILE", keyPath)
	t.Setenv("CRUCIBLE_DATABASE_URL", "postgres://unused.invalid/crucible")

	writer := &fakePayloadWriter{}
	var attempts atomic.Int32
	oldOpen := openPayloadStore
	oldInitial, oldMax := payloadRetryInitial, payloadRetryMax
	t.Cleanup(func() {
		openPayloadStore = oldOpen
		payloadRetryInitial, payloadRetryMax = oldInitial, oldMax
	})
	openPayloadStore = func(context.Context, string, io.Writer) (payloadStore, error) {
		if attempts.Add(1) <= 2 {
			return nil, errors.New("database not ready")
		}
		return writer, nil
	}
	payloadRetryInitial = 10 * time.Millisecond
	payloadRetryMax = 40 * time.Millisecond

	var log lockedBuffer
	sink, closeFn := openGWPayloads(context.Background(), &log)
	defer closeFn()

	// A payload before the store is ready is dropped, not queued.
	sink.Record(gw.CallPayload{RequestID: "req_before", RequestBody: []byte(`{"model":"x"}`)})

	deadline := time.Now().Add(3 * time.Second)
	for attempts.Load() < 3 || !strings.Contains(log.String(), "payload storage ready") {
		if time.Now().After(deadline) {
			t.Fatalf("store did not open; attempts=%d log=%q", attempts.Load(), log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}

	sink.Record(gw.CallPayload{
		RequestID:    "req_after",
		Class:        "turn",
		RequestBody:  []byte(`{"model":"x"}`),
		ResponseBody: []byte(`{"type":"message"}`),
	})
	closeFn()

	writer.mu.Lock()
	calls := append([]store.ModelCall(nil), writer.calls...)
	writer.mu.Unlock()
	if len(calls) != 1 || calls[0].RequestID != "req_after" {
		t.Fatalf("stored calls = %+v, want only req_after", calls)
	}
	if retrySink, ok := sink.(*retryingPayloadSink); ok {
		if got := retrySink.dropped.Load(); got != 1 {
			t.Errorf("dropped = %d, want 1", got)
		}
	}
	if n := strings.Count(log.String(), "payload storage ready"); n != 1 {
		t.Errorf("success line appeared %d times, want once: %q", n, log.String())
	}
}

func TestServerKeygenCreatesPrivateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "payload.key")
	code, stdout, stderr := run("server", "keygen", "--out", path)
	if code != 0 {
		t.Fatalf("Execute(server keygen) = %d, want 0; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, path) || !strings.Contains(stdout, "back up") {
		t.Errorf("stdout = %q, want the path and a backup reminder", stdout)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if info.Mode().Perm() != 0o600 || info.Size() != gw.PayloadKeySize {
		t.Errorf("key file = mode %o size %d, want 600 and %d", info.Mode().Perm(), info.Size(), gw.PayloadKeySize)
	}

	code, _, stderr = run("server", "keygen", "--out", path)
	if code != 1 || !strings.Contains(stderr, "already exists") {
		t.Fatalf("second keygen = %d, stderr = %q; want 1 and an existing-file error", code, stderr)
	}
}

func TestServerKeygenRequiresOut(t *testing.T) {
	code, _, stderr := run("server", "keygen")
	if code != 1 || !strings.Contains(stderr, "--out") {
		t.Fatalf("Execute(server keygen) = %d, stderr = %q; want --out error", code, stderr)
	}
}

func TestServerPurgeRequiresDatabaseURL(t *testing.T) {
	t.Setenv("CRUCIBLE_DATABASE_URL", "")
	code, _, stderr := run("server", "purge")
	if code != 1 || !strings.Contains(stderr, "CRUCIBLE_DATABASE_URL") {
		t.Fatalf("Execute(server purge) = %d, stderr = %q; want database URL error", code, stderr)
	}
}

func TestServerPurgeRejectsNonPositiveDuration(t *testing.T) {
	code, _, stderr := run("server", "purge", "--older-than", "0s")
	if code != 1 || !strings.Contains(stderr, "positive") {
		t.Fatalf("Execute(server purge --older-than 0s) = %d, stderr = %q", code, stderr)
	}
}

func TestServerCallShowRequiresKeyFile(t *testing.T) {
	t.Setenv("CRUCIBLE_PAYLOAD_KEY_FILE", "")
	code, _, stderr := run("server", "call", "show", "req_missing")
	if code != 1 || !strings.Contains(stderr, "CRUCIBLE_PAYLOAD_KEY_FILE") {
		t.Fatalf("Execute(server call show) = %d, stderr = %q; want key file error", code, stderr)
	}
}

func TestServerCallShowReassemblesRequest(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)

	keyPath := filepath.Join(t.TempDir(), "payload.key")
	if err := gw.WritePayloadKey(keyPath); err != nil {
		t.Fatalf("WritePayloadKey: %v", err)
	}
	key, err := gw.LoadPayloadKey(keyPath)
	if err != nil {
		t.Fatalf("LoadPayloadKey: %v", err)
	}

	email := "someone@example.org"
	secret := "sk-ant-oat01-another-test-token" //nolint:gosec // fake test token
	body := map[string]any{
		"model": "claude-test",
		"system": []any{
			map[string]any{"type": "text", "text": "be helpful"},
		},
		"tools": []any{
			map[string]any{"name": "Bash", "description": "run a command"},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "mail " + email + " and use " + secret},
		},
		"metadata": map[string]any{
			"user_id": `{"device_id":"device-raw-1","account_uuid":"account-raw-1"}`,
		},
		"max_tokens": 10,
	}
	encodedBody, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	response := []byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}]}`)

	queue := gw.NewPayloadQueue(gw.PayloadQueueConfig{Writer: st, Key: key})
	queue.Record(gw.CallPayload{
		RequestID:    "req_cli_show",
		Class:        "turn",
		RequestBody:  encodedBody,
		ResponseBody: response,
	})
	queue.Close()

	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)
	t.Setenv("CRUCIBLE_PAYLOAD_KEY_FILE", keyPath)

	code, stdout, stderr := run("server", "call", "show", "req_cli_show")
	if code != 0 {
		t.Fatalf("Execute(server call show) = %d, stderr = %q", code, stderr)
	}
	for _, forbidden := range []string{email, secret, "device-raw-1", "account-raw-1"} {
		if strings.Contains(stdout, forbidden) || strings.Contains(stderr, forbidden) {
			t.Fatalf("call show output contains %q: %s %s", forbidden, stdout, stderr)
		}
	}

	var output struct {
		RequestID  string         `json:"request_id"`
		Class      string         `json:"class"`
		Incomplete bool           `json:"incomplete"`
		Request    map[string]any `json:"request"`
		Response   map[string]any `json:"response"`
	}
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		t.Fatalf("decode call show output: %v\n%s", err, stdout)
	}
	if output.RequestID != "req_cli_show" || output.Class != "turn" || output.Incomplete {
		t.Errorf("output metadata = %+v", output)
	}

	// Build the expected redacted request independently of the reassembly code.
	want := map[string]any{
		"model": "claude-test",
		"system": []any{
			map[string]any{"type": "text", "text": "be helpful"},
		},
		"tools": []any{
			map[string]any{"name": "Bash", "description": "run a command"},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "mail " + key.PseudonymEmail(email) + " and use [redacted:anthropic]"},
		},
		"metadata": map[string]any{
			"user_id": fmt.Sprintf(`{"account_uuid":%q,"device_id":%q}`,
				key.PseudonymAccountID("account-raw-1"), key.PseudonymDeviceID("device-raw-1")),
		},
		"max_tokens": float64(10),
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal expected request: %v", err)
	}
	gotJSON, err := json.Marshal(output.Request)
	if err != nil {
		t.Fatalf("marshal output request: %v", err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("reassembled request mismatch:\n got: %s\nwant: %s", gotJSON, wantJSON)
	}

	content, ok := output.Response["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("response content = %v", output.Response["content"])
	}
	block, ok := content[0].(map[string]any)
	if !ok || block["text"] != "hi" {
		t.Errorf("response block = %v", content[0])
	}
}

func TestServerPurgeRemovesOldEvents(t *testing.T) {
	databaseURL, _ := newCLIPairStore(t)
	conn, err := pgx.Connect(t.Context(), databaseURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(), `INSERT INTO events
		(id, ts, machine, harness, kind, source, received_at)
		VALUES
		  ('evt_old_purge', now(), 'laptop', 'claude-code', 'prompt', 'hook', now() - interval '60 days'),
		  ('evt_fresh_purge', now(), 'laptop', 'claude-code', 'prompt', 'hook', now())`); err != nil {
		t.Fatalf("insert events: %v", err)
	}

	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)
	code, stdout, stderr := run("server", "purge", "--older-than", "720h")
	if code != 0 {
		t.Fatalf("Execute(server purge) = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "1 events") {
		t.Errorf("stdout = %q, want the event purge count", stdout)
	}
	var oldCount, freshCount int
	if err := conn.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM events WHERE id = 'evt_old_purge'`).Scan(&oldCount); err != nil {
		t.Fatalf("count old event: %v", err)
	}
	if err := conn.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM events WHERE id = 'evt_fresh_purge'`).Scan(&freshCount); err != nil {
		t.Fatalf("count fresh event: %v", err)
	}
	if oldCount != 0 {
		t.Errorf("old event survived server purge: count = %d", oldCount)
	}
	if freshCount != 1 {
		t.Errorf("fresh event was removed by server purge: count = %d", freshCount)
	}
}

func TestServerPurgeReportsCounts(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	now := time.Now()

	oldSkeleton := make([]byte, 32)
	oldResponse := make([]byte, 32)
	for i := range oldSkeleton {
		oldSkeleton[i] = 1
		oldResponse[i] = 2
	}
	if err := st.InsertPayloadBlocks(t.Context(), []store.PayloadBlock{
		{Hash: oldSkeleton, Nonce: make([]byte, 12), Ciphertext: []byte{1}, PlainSize: 1},
		{Hash: oldResponse, Nonce: make([]byte, 12), Ciphertext: []byte{2}, PlainSize: 1},
	}); err != nil {
		t.Fatalf("InsertPayloadBlocks: %v", err)
	}
	if err := st.InsertModelCall(t.Context(), store.ModelCall{
		RequestID:       "req_old",
		CreatedAt:       now.Add(-40 * 24 * time.Hour),
		Class:           "turn",
		RequestSkeleton: oldSkeleton,
		ResponseBlock:   oldResponse,
	}); err != nil {
		t.Fatalf("InsertModelCall: %v", err)
	}

	// Orphan blocks are only deleted after the documented one-hour grace
	// period, so age them past it before purging.
	conn, err := pgx.Connect(t.Context(), databaseURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(),
		`UPDATE payload_blocks SET last_used_at = now() - interval '2 hours'
		 WHERE hash = $1 OR hash = $2`, oldSkeleton, oldResponse); err != nil {
		t.Fatalf("age payload blocks: %v", err)
	}

	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)
	code, stdout, stderr := run("server", "purge", "--older-than", "720h")
	if code != 0 {
		t.Fatalf("Execute(server purge) = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "1 model calls") || !strings.Contains(stdout, "2 payload blocks") {
		t.Errorf("stdout = %q, want the purge counts", stdout)
	}
}
