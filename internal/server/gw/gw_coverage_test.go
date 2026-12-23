package gw

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

func TestCoverageHTTPServerAndUnwrap(t *testing.T) {
	srv := NewHTTPServer("127.0.0.1:8801", http.NotFoundHandler(), nil)
	if srv.ErrorLog == nil {
		t.Error("NewHTTPServer(nil) left ErrorLog nil")
	}
	var buf strings.Builder
	srv = NewHTTPServer("127.0.0.1:8801", http.NotFoundHandler(), &buf)
	if srv.ErrorLog == nil {
		t.Error("NewHTTPServer(writer) left ErrorLog nil")
	}

	rec := httptest.NewRecorder()
	cw := &countingWriter{ResponseWriter: rec}
	if cw.Unwrap() != http.ResponseWriter(rec) {
		t.Error("Unwrap() did not return the wrapped ResponseWriter")
	}
}

func TestCoverageWritePayloadKeyErrors(t *testing.T) {
	if err := WritePayloadKey(" "); err == nil {
		t.Error("WritePayloadKey(blank) returned no error")
	}

	// MkdirAll fails when a parent path component is a regular file.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if err := WritePayloadKey(filepath.Join(blocker, "sub", "payload.key")); err == nil ||
		!strings.Contains(err.Error(), "directory") {
		t.Errorf("WritePayloadKey(blocked dir) = %v, want a directory error", err)
	}

	// OpenFile fails for a non-existent path in a read-only folder.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // the test needs a read-only folder
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // restore the test folder's private mode.
	if err := WritePayloadKey(filepath.Join(dir, "payload.key")); err == nil ||
		!strings.Contains(err.Error(), "create payload key file") {
		t.Errorf("WritePayloadKey(read-only dir) = %v, want a create error", err)
	}
	// The Write and Close failure branches need filesystem fault injection;
	// there is no seam for them.
}

func TestCoverageInsertIncomplete(t *testing.T) {
	// A writer that does not implement incompleteWriter still receives the row
	// through InsertModelCall with the placeholder skeleton.
	writer := &recordingPayloadWriter{}
	q := &PayloadQueue{writer: writer}
	call := coverageModelCall("req_coverage")
	if err := q.insertIncomplete(context.Background(), call); err != nil {
		t.Fatalf("insertIncomplete(fallback) = %v", err)
	}
	_, calls := writer.snapshot()
	if len(calls) != 1 {
		t.Fatalf("fallback stored %d calls, want 1", len(calls))
	}
	got := calls[0]
	if !got.Incomplete || got.ResponseBlock != nil || len(got.RequestBlocks) != 0 ||
		len(got.RequestSkeleton) == 0 {
		t.Errorf("fallback call = %+v, want an incomplete row with a placeholder skeleton", got)
	}

	// A writer that implements incompleteWriter is used directly.
	incomplete := &blockingPayloadWriter{}
	q = &PayloadQueue{writer: incomplete}
	if err := q.insertIncomplete(context.Background(), call); err != nil {
		t.Fatalf("insertIncomplete(preferred) = %v", err)
	}
	if got := incomplete.incompleteSnapshot(); len(got) != 1 || got[0].RequestID != call.RequestID {
		t.Errorf("preferred call = %+v, want one row for %s", got, call.RequestID)
	}

	// A writer error is returned.
	q = &PayloadQueue{writer: errorIncompleteWriter{}}
	if err := q.insertIncomplete(context.Background(), call); err == nil {
		t.Error("insertIncomplete(error writer) returned no error")
	}
}

type errorIncompleteWriter struct{}

func (errorIncompleteWriter) InsertPayloadBlocks(context.Context, []store.PayloadBlock) error {
	return nil
}
func (errorIncompleteWriter) InsertModelCall(context.Context, store.ModelCall) error { return nil }
func (errorIncompleteWriter) InsertIncompleteModelCall(context.Context, store.ModelCall) error {
	return io.ErrUnexpectedEOF
}

// coverageModelCall builds a minimal call row for insertIncomplete tests.
func coverageModelCall(id string) store.ModelCall {
	return store.ModelCall{RequestID: id}
}

func coverageRecorder(sink Sink) *recorder {
	r := newRecorder(context.Background(), sink, nil, io.Discard, time.Now(), "")
	// Emulate finishRequest's result for a call with no Claude session.
	r.unlinked = true
	close(r.reqParsed)
	return r
}

func TestCoverageMarkersAndMissingResponse(t *testing.T) {
	r := coverageRecorder(newCaptureSink())
	r.markClientCancelled()
	if !r.clientCancelled.Load() {
		t.Error("markClientCancelled did not set the flag")
	}
	r.markGatewayFailed()
	if !r.gatewayFailed.Load() {
		t.Error("markGatewayFailed did not set the flag")
	}

	t.Run("client cancelled", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.clientCancelled.Store(true)
		r.emitMissingResponse()
		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("events = %d, want 1", len(evs))
		}
		if reason := evs[0].Data["reason"]; reason != "client-cancelled" {
			t.Errorf("reason = %v, want client-cancelled", reason)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		sink := newCaptureSink()
		r := newRecorder(context.Background(), sink, nil, io.Discard, time.Now(), "")
		r.unlinked = true
		close(r.reqParsed)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r.ctx = ctx
		r.emitMissingResponse()
		if evs := sink.snapshot(); len(evs) != 1 || evs[0].Data["reason"] != "client-cancelled" {
			t.Errorf("events = %+v, want one client-cancelled event", evs)
		}
	})

	t.Run("gateway failed", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.gatewayFailed.Store(true)
		r.emitMissingResponse()
		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("events = %+v, want one upstream-error event", evs)
		}
		if evs[0].Data["reason"] != "upstream-error" {
			t.Errorf("reason = %v, want upstream-error", evs[0].Data["reason"])
		}
		if status := evs[0].Data["status"]; status != 502 {
			t.Errorf("status = %v, want 502", status)
		}
	})

	t.Run("neither", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.emitMissingResponse()
		if evs := sink.snapshot(); len(evs) != 0 {
			t.Errorf("events = %+v, want none", evs)
		}
	})
}

func TestCoverageAddResponse(t *testing.T) {
	// The side reader gave up: bytes are ignored.
	r := coverageRecorder(newCaptureSink())
	r.sideGaveUp.Store(true)
	r.addResponse([]byte("ignored"))
	if r.respBytes != 0 {
		t.Error("addResponse copied bytes after the side reader gave up")
	}

	// No parser channel yet: bytes are counted but not queued.
	r = coverageRecorder(newCaptureSink())
	r.addResponse([]byte("abc"))
	if r.respBytes != 3 || r.chunks != nil {
		t.Errorf("respBytes = %d, chunks = %v", r.respBytes, r.chunks)
	}

	// A queued chunk is delivered.
	r = coverageRecorder(newCaptureSink())
	r.chunks = make(chan []byte, 1)
	r.addResponse([]byte("abc"))
	select {
	case chunk := <-r.chunks:
		if string(chunk) != "abc" {
			t.Errorf("chunk = %q, want abc", chunk)
		}
	default:
		t.Error("addResponse did not queue a chunk")
	}

	// Over the byte limit: the side reader gives up.
	r = coverageRecorder(newCaptureSink())
	r.chunks = make(chan []byte, 1)
	r.respBytes = maxSideBytes
	r.addResponse([]byte("x"))
	if !r.sideGaveUp.Load() {
		t.Error("addResponse did not give up over the byte limit")
	}

	// A full parser queue also makes the side reader give up.
	r = coverageRecorder(newCaptureSink())
	r.chunks = make(chan []byte)
	r.addResponse([]byte("x"))
	if !r.sideGaveUp.Load() {
		t.Error("addResponse did not give up when the queue was full")
	}
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func zlibBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatalf("zlib write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	return buf.Bytes()
}

func flateBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("flate writer: %v", err)
	}
	if _, err := zw.Write(data); err != nil {
		t.Fatalf("flate write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("flate close: %v", err)
	}
	return buf.Bytes()
}

func closedChunks(data []byte) chan []byte {
	ch := make(chan []byte, 1)
	ch <- data
	close(ch)
	return ch
}

func TestCoverageParseEncoded(t *testing.T) {
	const sse = "data: {\"type\":\"message_stop\"}\n\n"

	t.Run("gzip streaming", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.status = http.StatusOK
		r.chunks = closedChunks(gzipBytes(t, []byte(sse)))
		r.parseEncoded("gzip", true, http.StatusOK)
		if evs := sink.snapshot(); len(evs) == 0 {
			t.Error("gzip streaming produced no event")
		}
	})

	t.Run("deflate streaming", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.status = http.StatusOK
		r.chunks = closedChunks(flateBytes(t, []byte(sse)))
		r.parseEncoded("deflate", true, http.StatusOK)
		if evs := sink.snapshot(); len(evs) == 0 {
			t.Error("deflate streaming produced no event")
		}
	})

	t.Run("gzip non-streaming", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.status = http.StatusOK
		body := []byte(`{"stop_reason":"end_turn","usage":{"output_tokens":3}}`)
		r.chunks = closedChunks(gzipBytes(t, body))
		r.parseEncoded("gzip", false, http.StatusOK)
		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("events = %d, want 1", len(evs))
		}
		if evs[0].Data["stop_reason"] != "end_turn" {
			t.Errorf("stop_reason = %v", evs[0].Data["stop_reason"])
		}
	})

	t.Run("decoder failure", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.status = http.StatusOK
		r.chunks = closedChunks([]byte("not gzip data"))
		r.parseEncoded("gzip", true, http.StatusOK)
		if !r.encodingNotDecoded.Load() {
			t.Error("parseEncoded did not mark the undecoded encoding")
		}
		if evs := sink.snapshot(); len(evs) != 1 || evs[0].Data["reason"] != "encoding-not-decoded" {
			t.Errorf("events = %+v, want one encoding-not-decoded event", evs)
		}
	})

	t.Run("truncated gzip sets a read error", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.status = http.StatusOK
		full := gzipBytes(t, []byte(sse))
		r.chunks = closedChunks(full[:len(full)/2])
		r.parseEncoded("gzip", true, http.StatusOK)
		r.respMu.Lock()
		readErr := r.readErr
		r.respMu.Unlock()
		if readErr == nil {
			t.Error("truncated gzip did not record a read error")
		}
	})
}

func TestCoverageNewDeflateReader(t *testing.T) {
	data := []byte("deflate payload")

	zr, err := newDeflateReader(bytes.NewReader(zlibBytes(t, data)))
	if err != nil {
		t.Fatalf("newDeflateReader(zlib) = %v", err)
	}
	got, err := io.ReadAll(zr)
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("zlib reader = (%q, %v)", got, err)
	}

	fr, err := newDeflateReader(bytes.NewReader(flateBytes(t, data)))
	if err != nil {
		t.Fatalf("newDeflateReader(raw) = %v", err)
	}
	got, err = io.ReadAll(fr)
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("raw reader = (%q, %v)", got, err)
	}
}

func TestCoverageIncompleteReason(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(r *recorder)
		stopped   bool
		streaming bool
		want      string
	}{
		{"panic", func(r *recorder) { r.sidePanicked.Store(true) }, false, false, "parser-panic"},
		{"encoding", func(r *recorder) { r.encodingNotDecoded.Store(true) }, false, false, "encoding-not-decoded"},
		{"gave up", func(r *recorder) { r.sideGaveUp.Store(true) }, false, false, "side-reader"},
		{"client cancelled", func(r *recorder) { r.clientCancelled.Store(true) }, false, true, "client-cancelled"},
		{"ctx cancelled", func(r *recorder) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			r.ctx = ctx
		}, false, true, "client-cancelled"},
		{"gateway failed", func(r *recorder) { r.gatewayFailed.Store(true) }, false, false, "upstream-error"},
		{"read error", func(r *recorder) { r.readErr = io.ErrUnexpectedEOF }, false, false, "upstream-error"},
		{"stream ended", func(*recorder) {}, false, true, "stream-ended"},
		{"complete", func(*recorder) {}, true, true, ""},
		{"non-streaming", func(*recorder) {}, false, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := coverageRecorder(newCaptureSink())
			tc.setup(r)
			if got := r.incompleteReason(tc.stopped, tc.streaming); got != tc.want {
				t.Errorf("incompleteReason() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCoverageFormatHasTitle(t *testing.T) {
	cases := map[string]bool{
		``:                            false,
		`null`:                        false,
		`{"title":{"type":"object"}}`: true,
		`{"schema":{"title":"x"}}`:    true,
		`{"schema":{}}`:               false,
		`{"schema":"not an object"}`:  false,
		`{}`:                          false,
		`not json`:                    false,
	}
	for raw, want := range cases {
		if got := formatHasTitle(json.RawMessage(raw)); got != want {
			t.Errorf("formatHasTitle(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestCoverageToolInput(t *testing.T) {
	if got := toolInput(&responseBlockState{}); len(got.(map[string]any)) != 0 {
		t.Errorf("toolInput(empty) = %v, want an empty object", got)
	}

	start := &responseBlockState{startInput: json.RawMessage(`{"a":1}`)}
	if got := toolInput(start); got.(map[string]any)["a"] != float64(1) {
		t.Errorf("toolInput(startInput) = %v", got)
	}

	streamed := &responseBlockState{}
	streamed.input.WriteString(`{"b":2}`)
	if got := toolInput(streamed); got.(map[string]any)["b"] != float64(2) {
		t.Errorf("toolInput(streamed) = %v", got)
	}

	bad := &responseBlockState{}
	bad.input.WriteString(`{"broken`)
	got := toolInput(bad)
	if m, ok := got.(map[string]any); !ok || m["unparsed_input"] != `{"broken` {
		t.Errorf("toolInput(invalid) = %v, want unparsed_input", got)
	}
}

func TestCoverageUsageInt(t *testing.T) {
	cases := []struct {
		name  string
		usage map[string]any
		key   string
		want  int64
		ok    bool
	}{
		{"nil", nil, "output_tokens", 0, false},
		{"missing", map[string]any{"input_tokens": float64(1)}, "output_tokens", 0, false},
		{"float64", map[string]any{"output_tokens": float64(7)}, "output_tokens", 7, true},
		{"int64", map[string]any{"output_tokens": int64(8)}, "output_tokens", 8, true},
		{"int", map[string]any{"output_tokens": 9}, "output_tokens", 9, true},
		{"json.Number", map[string]any{"output_tokens": json.Number("10")}, "output_tokens", 10, true},
		{"bad json.Number", map[string]any{"output_tokens": json.Number("x")}, "output_tokens", 0, false},
		{"string", map[string]any{"output_tokens": "eleven"}, "output_tokens", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := usageInt(tc.usage, tc.key)
			if got != tc.want || ok != tc.ok {
				t.Errorf("usageInt() = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestCoverageSSEParserFinish(t *testing.T) {
	t.Run("partial buffer", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.status = http.StatusOK
		p := newSSEParser(r)
		p.buf = []byte(`data: {"type":"message_stop"}`)
		p.finish()
		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("events = %d, want 1", len(evs))
		}
		if _, ok := evs[0].Data["reason"]; ok {
			t.Errorf("reason = %v, want no reason for a complete stream", evs[0].Data["reason"])
		}
	})

	t.Run("empty buffer", func(t *testing.T) {
		sink := newCaptureSink()
		r := coverageRecorder(sink)
		r.status = http.StatusOK
		p := newSSEParser(r)
		p.finish()
		if evs := sink.snapshot(); len(evs) != 1 {
			t.Errorf("events = %d, want one response event", len(evs))
		}
	})
}

func TestCoverageCountingWriterWriteError(t *testing.T) {
	// A writer that fails exercises countingWriter's error callback.
	failing := &failingResponseWriter{header: http.Header{}}
	cw := &countingWriter{ResponseWriter: failing}
	called := false
	cw.onWriteError = func() { called = true }
	if _, err := cw.Write([]byte("x")); err == nil {
		t.Fatal("Write() returned no error")
	}
	if !called {
		t.Error("Write() did not call onWriteError")
	}
	if got := cw.status.Load(); got != http.StatusOK {
		t.Errorf("status = %d, want 200", got)
	}
}

type failingResponseWriter struct {
	header http.Header
}

func (f *failingResponseWriter) Header() http.Header       { return f.header }
func (f *failingResponseWriter) WriteHeader(int)           {}
func (f *failingResponseWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
