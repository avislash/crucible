package gw

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// benchLoadFixture reads one sanitized capture from testdata.
func benchLoadFixture(tb testing.TB, name string) gwFixture {
	tb.Helper()
	path := filepath.Join("..", "..", "..", "testdata", "gw", "claude-code-2.1.332", name)
	data, err := os.ReadFile(path) //nolint:gosec // fixed fixture name under testdata
	if err != nil {
		tb.Fatalf("read fixture %s: %v", name, err)
	}
	var fx gwFixture
	if err := json.Unmarshal(data, &fx); err != nil {
		tb.Fatalf("decode fixture %s: %v", name, err)
	}
	if len(fx.RequestBody) == 0 || fx.ResponseSSE == "" {
		tb.Fatalf("fixture %s has no request or response", name)
	}
	return fx
}

// benchPayloadKey generates an in-memory payload key.
func benchPayloadKey(tb testing.TB) *PayloadKey {
	tb.Helper()
	raw := make([]byte, PayloadKeySize)
	if _, err := rand.Read(raw); err != nil {
		tb.Fatalf("generate payload key: %v", err)
	}
	key, err := NewPayloadKey(raw)
	if err != nil {
		tb.Fatalf("NewPayloadKey: %v", err)
	}
	return key
}

// benchPaddedRequestBody returns a valid JSON request body of approximately
// target bytes. It is used only to show how payload work scales with size.
func benchPaddedRequestBody(tb testing.TB, base []byte, target int) []byte {
	tb.Helper()
	var obj map[string]any
	if err := json.Unmarshal(base, &obj); err != nil {
		tb.Fatalf("decode base request: %v", err)
	}
	pad := target - len(base)
	for i := 0; i < 6; i++ {
		if pad < 0 {
			pad = 0
		}
		obj["bench_padding"] = strings.Repeat("x", pad)
		out, err := json.Marshal(obj)
		if err != nil {
			tb.Fatalf("encode padded request: %v", err)
		}
		diff := target - len(out)
		if diff == 0 {
			return out
		}
		pad += diff
	}
	out, err := json.Marshal(obj)
	if err != nil {
		tb.Fatalf("encode padded request: %v", err)
	}
	return out
}

// benchCapturePayloadSink keeps the last call handed to the payload sink.
type benchCapturePayloadSink struct {
	last CallPayload
}

func (s *benchCapturePayloadSink) Record(call CallPayload) { s.last = call }

// benchAssembleResponse runs the side parser once with payload storage enabled
// and returns the response message the gateway would store.
func benchAssembleResponse(tb testing.TB, sse string) []byte {
	tb.Helper()
	sink := &benchCapturePayloadSink{}
	r := newRecorder(context.Background(), nil, sink, io.Discard, time.Now(), "bench-session-0001")
	close(r.reqParsed)
	r.status = 200
	p := newSSEParser(r)
	p.feed([]byte(sse))
	p.finish()
	if len(sink.last.ResponseBody) == 0 {
		tb.Fatalf("parser did not assemble a response")
	}
	return sink.last.ResponseBody
}

// BenchmarkGatewaySideWork measures the CPU and allocations of the gateway's
// side copy per model call: request parsing, SSE parsing (with and without
// response assembly), payload splitting, response-block building and the full
// redact/split/encrypt path. Run with -benchmem.
func BenchmarkGatewaySideWork(b *testing.B) {
	fx := benchLoadFixture(b, "03-post-v1_messages.json")
	requestBody := []byte(fx.RequestBody)
	responseSSE := fx.ResponseSSE
	assembled := benchAssembleResponse(b, responseSSE)
	key := benchPayloadKey(b)

	b.Run("ParseRequestBody", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(requestBody)))
		for i := 0; i < b.N; i++ {
			_ = parseRequestBody(requestBody)
		}
	})

	b.Run("SSEParser", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(responseSSE)))
		for i := 0; i < b.N; i++ {
			r := newRecorder(context.Background(), nil, nil, io.Discard, time.Now(), "bench-session-0001")
			close(r.reqParsed)
			r.status = 200
			p := newSSEParser(r)
			p.feed([]byte(responseSSE))
			p.finish()
		}
	})

	b.Run("SSEParserWithAssembly", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(responseSSE)))
		for i := 0; i < b.N; i++ {
			sink := &benchCapturePayloadSink{}
			r := newRecorder(context.Background(), nil, sink, io.Discard, time.Now(), "bench-session-0001")
			close(r.reqParsed)
			r.status = 200
			p := newSSEParser(r)
			p.feed([]byte(responseSSE))
			p.finish()
		}
	})

	b.Run("SplitRequest", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(requestBody)))
		for i := 0; i < b.N; i++ {
			_, _, _, _, _ = SplitRequest(requestBody, key)
		}
	})

	b.Run("BuildResponseBlock", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(assembled)))
		for i := 0; i < b.N; i++ {
			_, _, _ = BuildResponseBlock(assembled, key)
		}
	})

	b.Run("PayloadBuild", func(b *testing.B) {
		b.ReportAllocs()
		q := &PayloadQueue{key: key, now: time.Now, log: io.Discard}
		call := CallPayload{
			RequestID:       "req_bench",
			Session:         "cc_bench-session-0001",
			ClaudeSessionID: "bench-session-0001",
			Class:           "turn",
			CreatedAt:       time.Now(),
			RequestBody:     requestBody,
			ResponseBody:    assembled,
		}
		for i := 0; i < b.N; i++ {
			_ = q.build(call)
		}
	})

	// The 2 MB case shows how the same work scales for a large request body.
	// It is a stress case, not the fixture's model call.
	largeRequest := benchPaddedRequestBody(b, requestBody, 2<<20)
	b.Logf("large request body: %d bytes", len(largeRequest))

	b.Run("SplitRequest2MB", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(largeRequest)))
		for i := 0; i < b.N; i++ {
			_, _, _, _, _ = SplitRequest(largeRequest, key)
		}
	})

	b.Run("PayloadBuild2MB", func(b *testing.B) {
		b.ReportAllocs()
		q := &PayloadQueue{key: key, now: time.Now, log: io.Discard}
		call := CallPayload{
			RequestID:       "req_bench",
			Session:         "cc_bench-session-0001",
			ClaudeSessionID: "bench-session-0001",
			Class:           "turn",
			CreatedAt:       time.Now(),
			RequestBody:     largeRequest,
			ResponseBody:    assembled,
		}
		for i := 0; i < b.N; i++ {
			_ = q.build(call)
		}
	})

	// FullSideCopy is the per-call side path: parse the request metadata, parse
	// and assemble the streaming response, then redact/split/encrypt both.
	b.Run("FullSideCopy", func(b *testing.B) {
		b.ReportAllocs()
		q := &PayloadQueue{key: key, now: time.Now, log: io.Discard}
		call := CallPayload{
			RequestID:       "req_bench",
			Session:         "cc_bench-session-0001",
			ClaudeSessionID: "bench-session-0001",
			Class:           "turn",
			CreatedAt:       time.Now(),
			RequestBody:     requestBody,
		}
		for i := 0; i < b.N; i++ {
			_ = parseRequestBody(requestBody)
			sink := &benchCapturePayloadSink{}
			r := newRecorder(context.Background(), nil, sink, io.Discard, time.Now(), "bench-session-0001")
			close(r.reqParsed)
			r.status = 200
			p := newSSEParser(r)
			p.feed([]byte(responseSSE))
			p.finish()
			call.ResponseBody = sink.last.ResponseBody
			_ = q.build(call)
		}
	})
}
