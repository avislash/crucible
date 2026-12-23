//go:build e2e

// Benchmarks for the streaming path: direct to a local fake Anthropic, through
// the hub gateway, through the local relay to the gateway, and through the
// relay and gateway with payload storage enabled.
//
// The fake upstream replays the sanitized capture in
// testdata/gw/claude-code-2.1.332/ with its SSE events spread over about two
// seconds. Nothing contacts an external host.

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/server/gw"
)

const (
	benchSessionID  = "bench-session-0001"
	benchStreamTime = 2 * time.Second
)

// splitSSE cuts an SSE body into blocks that each include their trailing blank
// line, so writing the blocks in order reproduces the body exactly.
func splitSSE(s string) []string {
	var blocks []string
	for len(s) > 0 {
		i := strings.Index(s, "\n\n")
		if i < 0 {
			blocks = append(blocks, s)
			break
		}
		blocks = append(blocks, s[:i+2])
		s = s[i+2:]
	}
	return blocks
}

// newTimedUpstream starts a local fake Anthropic that streams the fixture SSE
// over roughly total. The first block is written immediately, so the first
// byte reflects the proxy path, not the fixture timing.
func newTimedUpstream(tb testing.TB, sse string, total time.Duration) *httptest.Server {
	tb.Helper()
	blocks := splitSSE(sse)
	var interval time.Duration
	if len(blocks) > 1 {
		interval = total / time.Duration(len(blocks)-1)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i, block := range blocks {
			if i > 0 && interval > 0 {
				time.Sleep(interval)
			}
			_, _ = io.WriteString(w, block)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	tb.Cleanup(srv.Close)
	return srv
}

// newFastUpstream starts a local fake Anthropic that reads the whole request
// body and answers at once. It isolates request-body forwarding cost.
func newFastUpstream(tb testing.TB) *httptest.Server {
	tb.Helper()
	const response = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"bench\"}}\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, response)
	}))
	tb.Cleanup(srv.Close)
	return srv
}

// benchNoopPayloadSink enables the gateway's side copy but does not build or
// store payloads. It isolates the recorder/tee/parser cost from the
// redact/split/encrypt cost.
type benchNoopPayloadSink struct{}

func (benchNoopPayloadSink) Record(gw.CallPayload) {}

// newBenchGateway starts a gateway pointed at upstream. payloads may be nil.
func newBenchGateway(tb testing.TB, upstreamURL string, payloads gw.PayloadSink) *httptest.Server {
	tb.Helper()
	u, err := url.Parse(upstreamURL)
	if err != nil {
		tb.Fatalf("parse upstream URL: %v", err)
	}
	handler := gw.New(gw.Config{Log: io.Discard, Payloads: payloads})
	gw.SetUpstreamForTest(handler, u)
	srv := httptest.NewServer(handler)
	tb.Cleanup(srv.Close)
	return srv
}

// newBenchRelay starts the local relay pointed at hubURL. Its direct fallback
// also points at a local fake, never at Anthropic.
func newBenchRelay(tb testing.TB, hubURL, directURL string) string {
	tb.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen for relay: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv, err := relay.New(relay.Config{
		Port:          port,
		HubURL:        hubURL,
		Log:           io.Discard,
		ProbeInterval: time.Hour,
	})
	if err != nil {
		_ = ln.Close()
		tb.Fatalf("relay.New: %v", err)
	}
	direct, err := url.Parse(directURL)
	if err != nil {
		_ = ln.Close()
		tb.Fatalf("parse direct URL: %v", err)
	}
	relay.SetDirectURLForTest(srv, direct)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx, ln)
	}()
	tb.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			tb.Errorf("relay did not stop")
		}
	})
	return "http://" + ln.Addr().String()
}

// benchHopResult is one request's time to first byte and total time.
type benchHopResult struct {
	ttfb  time.Duration
	total time.Duration
}

// benchRequest sends body to targetURL and measures the first response byte and
// the end of the response. It sets only the headers the gateway reads; no
// credential is used or written.
func benchRequest(tb testing.TB, client *http.Client, targetURL string, body []byte) benchHopResult {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		tb.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Claude-Code-Session-Id", benchSessionID)

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		tb.Fatalf("send request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		tb.Fatalf("response status = %d, want 200", resp.StatusCode)
	}

	buf := make([]byte, 32*1024)
	var n int
	for {
		n, err = resp.Body.Read(buf)
		if n > 0 {
			break
		}
		if err != nil {
			tb.Fatalf("read first response byte: %v", err)
		}
	}
	ttfb := time.Since(start)
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		tb.Fatalf("read response: %v", err)
	}
	return benchHopResult{ttfb: ttfb, total: time.Since(start)}
}

// benchRunHop runs one warm-up request, then b.N measured requests, and logs
// median and p99 for time to first byte and total time.
func benchRunHop(b *testing.B, targetURL string, body []byte) {
	b.Helper()
	client := benchHTTPClient()
	defer client.CloseIdleConnections()

	_ = benchRequest(b, client, targetURL, body) // establish the connection

	var ttfb, total []time.Duration
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := benchRequest(b, client, targetURL, body)
		ttfb = append(ttfb, res.ttfb)
		total = append(total, res.total)
	}
	b.StopTimer()

	benchLogLatency(b, "ttfb", ttfb)
	benchLogLatency(b, "total", total)
	b.ReportMetric(float64(benchPercentile(ttfb, 0.50)), "ttfb_median_ns")
	b.ReportMetric(float64(benchPercentile(ttfb, 0.99)), "ttfb_p99_ns")
	b.ReportMetric(float64(benchPercentile(total, 0.50)), "total_median_ns")
	b.ReportMetric(float64(benchPercentile(total, 0.99)), "total_p99_ns")
}

// BenchmarkStreamingOverhead measures the same recorded SSE response through
// each hop. Run with -benchtime=30x or so: each iteration streams for about
// two seconds.
func BenchmarkStreamingOverhead(b *testing.B) {
	fx := benchLoadFixture(b)
	requestBody, err := json.Marshal(fx.RequestBody)
	if err != nil {
		b.Fatalf("encode fixture request: %v", err)
	}

	timed := newTimedUpstream(b, fx.ResponseSSE, benchStreamTime)

	gwSrv := newBenchGateway(b, timed.URL, nil)
	relayURL := newBenchRelay(b, gwSrv.URL, timed.URL)

	// The side copy without payload building isolates the recorder and parser
	// cost from redaction, splitting and encryption.
	gwSideSrv := newBenchGateway(b, timed.URL, benchNoopPayloadSink{})
	relaySideURL := newBenchRelay(b, gwSideSrv.URL, timed.URL)

	// Payload storage needs Postgres. The gateway records payloads in the
	// background; forwarding must not wait for them.
	st, _ := benchDB(b)
	key := benchPayloadKey(b)
	queue := gw.NewPayloadQueue(gw.PayloadQueueConfig{
		Writer: st,
		Key:    key,
		Log:    io.Discard,
	})
	b.Cleanup(queue.Close)
	gwPayloadSrv := newBenchGateway(b, timed.URL, queue)
	relayPayloadURL := newBenchRelay(b, gwPayloadSrv.URL, timed.URL)

	hops := []struct {
		name string
		url  string
	}{
		{"direct", timed.URL + "/v1/messages"},
		{"gateway", gwSrv.URL + "/anthropic/v1/messages"},
		{"relay+gateway", relayURL + "/anthropic/v1/messages"},
		{"relay+gateway+sidecopy", relaySideURL + "/anthropic/v1/messages"},
		{"relay+gateway+payloads", relayPayloadURL + "/anthropic/v1/messages"},
	}
	for _, hop := range hops {
		hop := hop
		b.Run(hop.name, func(b *testing.B) {
			benchRunHop(b, hop.url, requestBody)
		})
	}
}

// benchPaddedBody returns a valid JSON request body of approximately target
// bytes by adding a padding field to the fixture request.
func benchPaddedBody(tb testing.TB, base []byte, target int) []byte {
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

// BenchmarkRequestBodyForwarding measures forwarding for 200 KB and 2 MB
// request bodies through the same hops. The upstream answers immediately after
// reading the body, so the measured time is dominated by body forwarding.
func BenchmarkRequestBodyForwarding(b *testing.B) {
	fx := benchLoadFixture(b)
	base, err := json.Marshal(fx.RequestBody)
	if err != nil {
		b.Fatalf("encode fixture request: %v", err)
	}

	fast := newFastUpstream(b)
	gwSrv := newBenchGateway(b, fast.URL, nil)
	relayURL := newBenchRelay(b, gwSrv.URL, fast.URL)

	gwSideSrv := newBenchGateway(b, fast.URL, benchNoopPayloadSink{})
	relaySideURL := newBenchRelay(b, gwSideSrv.URL, fast.URL)

	st, _ := benchDB(b)
	key := benchPayloadKey(b)

	sizes := []struct {
		name string
		size int
	}{
		{"200KB", 200 << 10},
		{"2MB", 2 << 20},
	}
	for _, size := range sizes {
		size := size
		body := benchPaddedBody(b, base, size.size)
		b.Logf("request body %s: %d bytes", size.name, len(body))

		// A fresh queue per size keeps the previous size's database writes out
		// of this size's measurement.
		queue := gw.NewPayloadQueue(gw.PayloadQueueConfig{
			Writer: st,
			Key:    key,
			Log:    io.Discard,
		})
		b.Cleanup(queue.Close)
		gwPayloadSrv := newBenchGateway(b, fast.URL, queue)
		relayPayloadURL := newBenchRelay(b, gwPayloadSrv.URL, fast.URL)

		hops := []struct {
			name string
			url  string
		}{
			{"direct", fast.URL + "/v1/messages"},
			{"gateway", gwSrv.URL + "/anthropic/v1/messages"},
			{"relay+gateway", relayURL + "/anthropic/v1/messages"},
			{"relay+gateway+sidecopy", relaySideURL + "/anthropic/v1/messages"},
			{"relay+gateway+payloads", relayPayloadURL + "/anthropic/v1/messages"},
		}
		for _, hop := range hops {
			hop := hop
			b.Run(size.name+"/"+hop.name, func(b *testing.B) {
				benchRunHop(b, hop.url, body)
			})
		}
	}
}

// benchPayloadKey generates an in-memory payload key for the benchmarks.
func benchPayloadKey(tb testing.TB) *gw.PayloadKey {
	tb.Helper()
	raw := make([]byte, gw.PayloadKeySize)
	if _, err := rand.Read(raw); err != nil {
		tb.Fatalf("generate payload key: %v", err)
	}
	key, err := gw.NewPayloadKey(raw)
	if err != nil {
		tb.Fatalf("NewPayloadKey: %v", err)
	}
	return key
}
