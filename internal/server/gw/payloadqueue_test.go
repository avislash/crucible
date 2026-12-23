package gw

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

type recordingPayloadWriter struct {
	mu     sync.Mutex
	blocks []store.PayloadBlock
	calls  []store.ModelCall
	err    error
}

func (w *recordingPayloadWriter) InsertPayloadBlocks(_ context.Context, blocks []store.PayloadBlock) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	w.blocks = append(w.blocks, blocks...)
	return nil
}

func (w *recordingPayloadWriter) InsertModelCall(_ context.Context, call store.ModelCall) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, call)
	return nil
}

func (w *recordingPayloadWriter) snapshot() ([]store.PayloadBlock, []store.ModelCall) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]store.PayloadBlock(nil), w.blocks...), append([]store.ModelCall(nil), w.calls...)
}

type blockingPayloadWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu         sync.Mutex
	incomplete []store.ModelCall
}

func newBlockingPayloadWriter() *blockingPayloadWriter {
	return &blockingPayloadWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingPayloadWriter) InsertPayloadBlocks(context.Context, []store.PayloadBlock) error {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return nil
}

func (w *blockingPayloadWriter) InsertModelCall(context.Context, store.ModelCall) error {
	return nil
}

func (w *blockingPayloadWriter) InsertIncompleteModelCall(_ context.Context, call store.ModelCall) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.incomplete = append(w.incomplete, call)
	return nil
}

func (w *blockingPayloadWriter) incompleteSnapshot() []store.ModelCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]store.ModelCall(nil), w.incomplete...)
}

func newPayloadGateway(t *testing.T, upstreamURL string, payloads PayloadSink, logOut io.Writer) *httptest.Server {
	t.Helper()
	u, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	s := New(Config{Log: logOut, Payloads: payloads, Tokens: newTestTokenLookup()})
	s.upstream = u
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv
}

func TestPayloadQueueStoresCall(t *testing.T) {
	writer := &recordingPayloadWriter{}
	key := testPayloadKey(t)
	queue := NewPayloadQueue(PayloadQueueConfig{Writer: writer, Key: key, Now: func() time.Time {
		return time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	}})

	body := sampleBody(t, "no-secret", "someone@example.org", []any{
		map[string]any{"role": "user", "content": "hello"},
	})
	response := encodeBody(t, map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": []any{map[string]any{"type": "text", "text": "hi"}},
	})
	queue.Record(CallPayload{
		RequestID:       "req_1",
		Session:         "cc_0123456789abcdef",
		ClaudeSessionID: "0123456789abcdef",
		Class:           "turn",
		RequestBody:     body,
		ResponseBody:    response,
	})
	queue.Close()

	blocks, calls := writer.snapshot()
	if len(calls) != 1 {
		t.Fatalf("stored calls = %d, want 1", len(calls))
	}
	if len(blocks) == 0 {
		t.Fatal("no blocks were stored")
	}
	call := calls[0]
	if call.RequestID != "req_1" || call.Class != "turn" || call.Incomplete {
		t.Errorf("stored call = %+v", call)
	}
	if len(call.RequestSkeleton) != 32 {
		t.Errorf("skeleton hash length = %d, want 32", len(call.RequestSkeleton))
	}
	if call.ResponseBlock == nil {
		t.Error("response block hash is nil")
	}
	if call.Session == nil || *call.Session != "cc_0123456789abcdef" {
		t.Errorf("session = %v", call.Session)
	}
}

func TestPayloadQueueKeepsCallWhenBlockStorageFails(t *testing.T) {
	writer := &recordingPayloadWriter{err: errors.New("database unavailable")}
	queue := NewPayloadQueue(PayloadQueueConfig{Writer: writer, Key: testPayloadKey(t)})

	queue.Record(CallPayload{
		RequestID:   "req_failed",
		Class:       "turn",
		RequestBody: []byte(`{"system":[],"tools":[],"messages":[]}`),
	})
	queue.Close()

	_, calls := writer.snapshot()
	if len(calls) != 1 {
		t.Fatalf("stored calls = %d, want 1", len(calls))
	}
	if !calls[0].Incomplete {
		t.Error("call is not marked incomplete after block storage failed")
	}
}

func TestPayloadQueueDropsWithoutBlocking(t *testing.T) {
	writer := newBlockingPayloadWriter()
	queue := NewPayloadQueue(PayloadQueueConfig{
		Writer:    writer,
		Key:       testPayloadKey(t),
		QueueSize: 1,
	})

	body := []byte(`{"system":[],"tools":[],"messages":[]}`)
	start := time.Now()
	queue.Record(CallPayload{RequestID: "req_1", Class: "turn", RequestBody: body})
	select {
	case <-writer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never picked up the first job")
	}

	// The worker is blocked; one job fits in the buffer and the next is
	// dropped. Neither call may wait for the database.
	for i := 2; i <= 4; i++ {
		before := time.Now()
		queue.Record(CallPayload{RequestID: "req_" + strconv.Itoa(i), Class: "turn", RequestBody: body})
		if elapsed := time.Since(before); elapsed > 100*time.Millisecond {
			t.Fatalf("Record blocked for %s", elapsed)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("record path took %s", elapsed)
	}
	if queue.Dropped() == 0 {
		t.Error("queue did not drop any job while full")
	}

	close(writer.release)
	queue.Close()
}

func TestPayloadQueueRecordsDroppedCallIncomplete(t *testing.T) {
	writer := newBlockingPayloadWriter()
	queue := NewPayloadQueue(PayloadQueueConfig{
		Writer:    writer,
		Key:       testPayloadKey(t),
		QueueSize: 1,
	})

	body := []byte(`{"system":[],"tools":[],"messages":[]}`)
	queue.Record(CallPayload{RequestID: "req_1", Class: "turn", RequestBody: body})
	select {
	case <-writer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never picked up the first job")
	}

	// The worker is blocked, one job fits in the buffer, and the third is
	// dropped from the payload queue.
	queue.Record(CallPayload{
		RequestID:       "req_2",
		Session:         "cc_session",
		ClaudeSessionID: "session",
		Class:           "turn",
		CreatedAt:       time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC),
		RequestBody:     body,
	})
	queue.Record(CallPayload{
		RequestID:       "req_3",
		Session:         "cc_session",
		ClaudeSessionID: "session",
		Class:           "turn",
		CreatedAt:       time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC),
		RequestBody:     body,
	})

	if queue.Dropped() != 1 {
		t.Fatalf("dropped = %d, want 1", queue.Dropped())
	}

	var incomplete []store.ModelCall
	deadline := time.Now().Add(2 * time.Second)
	for {
		incomplete = writer.incompleteSnapshot()
		if len(incomplete) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(incomplete) != 1 {
		t.Fatalf("incomplete rows = %d, want 1", len(incomplete))
	}
	got := incomplete[0]
	if got.RequestID != "req_3" || got.Class != "turn" || !got.Incomplete {
		t.Errorf("incomplete row = %+v, want req_3, turn and incomplete", got)
	}
	if got.Session == nil || *got.Session != "cc_session" {
		t.Errorf("session = %v, want cc_session", got.Session)
	}
	if len(got.RequestBlocks) != 0 || got.ResponseBlock != nil {
		t.Errorf("incomplete row references blocks: blocks=%d response=%v",
			len(got.RequestBlocks), got.ResponseBlock)
	}
	if !got.CreatedAt.Equal(time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)) {
		t.Errorf("created_at = %v, want the call's time", got.CreatedAt)
	}

	close(writer.release)
	queue.Close()
}

func TestForwardingNotBlockedByPayloadQueue(t *testing.T) {
	writer := newBlockingPayloadWriter()
	queue := NewPayloadQueue(PayloadQueueConfig{
		Writer:    writer,
		Key:       testPayloadKey(t),
		QueueSize: 1,
	})

	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"model":"claude-test","usage":{"input_tokens":1,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, sse)
	})
	gwSrv := newPayloadGateway(t, up.URL, queue, io.Discard)

	body := sampleBody(t, "no-secret", "someone@example.org", []any{
		map[string]any{"role": "user", "content": "hello"},
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+"/anthropic/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("forwarding took %s while the payload store was stuck", elapsed)
	}
	if !bytes.Contains(got, []byte("message_stop")) {
		t.Fatalf("response did not stream through: %q", got)
	}

	close(writer.release)
	queue.Close()
}
