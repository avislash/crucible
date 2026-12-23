package relay

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// syncBuffer is a strings.Builder safe to read while handlers write to it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type recordedRequest struct {
	method   string
	path     string
	rawQuery string
	host     string
	header   http.Header
	body     []byte
}

func newUpstream(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// newRelay starts the relay handler with a local fake hub. The direct upstream
// is also a local fake by default, so a test whose fake hub fails can never
// send a request to the real Anthropic. Tests that exercise the direct route
// replace the unexported directURL field with their own fake.
func newRelay(t *testing.T, hubURL string, logOut io.Writer) (*Server, *httptest.Server) {
	t.Helper()
	s, err := New(Config{Port: 8803, HubURL: hubURL, Log: logOut})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var directHits atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		writeError(w, http.StatusBadGateway, "test direct upstream")
	}))
	directURL, err := url.Parse(direct.URL)
	if err != nil {
		t.Fatalf("parse fake direct URL: %v", err)
	}
	s.directURL = directURL
	if err := guardTestDirectUpstream(s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		direct.Close()
		if n := directHits.Load(); n != 0 {
			t.Errorf("a request reached the default direct upstream %d time(s); this test must install its own fake", n)
		}
	})

	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv
}

// guardTestDirectUpstream rejects a test server whose direct route still points
// at the production Anthropic endpoint. Every relay test server is built by
// newRelay, which installs a local fake and then calls this guard, so a test
// cannot reach api.anthropic.com by accident.
func guardTestDirectUpstream(s *Server) error {
	if s.directURL.String() == DefaultDirectURL {
		return fmt.Errorf("relay test server uses the production direct upstream %s", DefaultDirectURL)
	}
	return nil
}

// abruptUpstream sends SSE headers and one event, then closes the connection
// without terminating the response.
func abruptUpstream(t *testing.T, event string) *httptest.Server {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		// Drain the request body so the abort happens after the relay finished
		// sending it, whatever method the test used.
		_, _ = io.Copy(io.Discard, r.Body)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("upstream cannot hijack")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		// Chunked without the terminating zero chunk: the body ends in the
		// middle of the framing, as it does when an upstream dies mid-stream.
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
		_, _ = fmt.Fprintf(buf, "%x\r\n%s\r\n", len(event), event)
		_ = buf.Flush()
	})
}

func testClient() *http.Client {
	return &http.Client{Transport: &http.Transport{Proxy: nil, DisableCompression: true}}
}

func closedURL(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close the reserved listener: %v", err)
	}
	return "http://" + addr
}

// sendRaw sends one hand-written HTTP/1.1 request to the relay.
func sendRaw(t *testing.T, relaySrv *httptest.Server, raw string) {
	t.Helper()
	relayURL, err := url.Parse(relaySrv.URL)
	if err != nil {
		t.Fatalf("parse relay URL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", relayURL.Host)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set connection deadline: %v", err)
	}
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
}

func TestRelayForwardsBodyByteForByte(t *testing.T) {
	body := make([]byte, 10<<20)
	for i := range body {
		body[i] = byte((i*31 + 7) % 256)
	}
	copy(body, []byte{0x00, 0xff, 0xc3, 0x28, 0x80, 0xfe})

	gotCh := make(chan []byte, 1)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		gotCh <- got
		w.WriteHeader(http.StatusOK)
	})
	_, relaySrv := newRelay(t, up.URL, io.Discard)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		relaySrv.URL+"/anthropic/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("read response: %v", err)
	}

	select {
	case got := <-gotCh:
		if !bytes.Equal(got, body) {
			t.Fatalf("upstream received %d bytes, want %d identical bytes", len(got), len(body))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never received the request body")
	}
}

func TestRelayRawQueryForwardedExactly(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"beta", "?beta=true"},
		{"escaped", "?a=%2F&b=&c=%20x"},
		{"order", "?b=1&a=2"},
		{"none", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotCh := make(chan string, 1)
			up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				gotCh <- r.URL.RawQuery
				w.WriteHeader(http.StatusOK)
			})
			_, relaySrv := newRelay(t, up.URL, io.Discard)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
				relaySrv.URL+"/anthropic/v1/messages"+tc.raw, nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			resp, err := testClient().Do(req)
			if err != nil {
				t.Fatalf("GET through relay: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatalf("read response: %v", err)
			}

			want := strings.TrimPrefix(tc.raw, "?")
			select {
			case got := <-gotCh:
				if got != want {
					t.Errorf("upstream RawQuery = %q, want %q", got, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("upstream never received the request")
			}
		})
	}
}

func TestRelayHeadersForwardedUnchanged(t *testing.T) {
	gotCh := make(chan *recordedRequest, 1)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotCh <- &recordedRequest{
			method:   r.Method,
			path:     r.URL.Path,
			rawQuery: r.URL.RawQuery,
			host:     r.Host,
			header:   r.Header.Clone(),
			body:     body,
		}
		w.WriteHeader(http.StatusOK)
	})
	_, relaySrv := newRelay(t, up.URL, io.Discard)

	raw := strings.Join([]string{
		"POST /anthropic/v1/messages?x=1 HTTP/1.1",
		"Host: relay.example",
		"Authorization: Bearer fake-token-for-tests",
		"x-api-key: fake-api-key",
		"anthropic-beta: beta-one,beta-two",
		"X-Claude-Code-Session-Id: session-fixture",
		"User-Agent: claude-cli/0.0.0 (external, cli)",
		"X-Stainless-Retry-Count: 0",
		"X-Stainless-Timeout: 600",
		"X-Multi: alpha",
		"X-Multi: beta",
		"Connection: X-Hop, keep-alive",
		"X-Hop: hop-value",
		"Keep-Alive: timeout=5",
		"Proxy-Connection: keep-alive",
		"Te: trailers",
		"Upgrade: h2c",
		"Proxy-Authorization: Basic fake",
		"Content-Length: 0",
		"",
		"",
	}, "\r\n")
	sendRaw(t, relaySrv, raw)

	got := <-gotCh
	if got.method != http.MethodPost {
		t.Errorf("upstream method = %q, want POST", got.method)
	}
	if got.path != "/anthropic/v1/messages" {
		t.Errorf("upstream path = %q, want /anthropic/v1/messages (the hub keeps the prefix)", got.path)
	}
	if got.rawQuery != "x=1" {
		t.Errorf("upstream RawQuery = %q, want x=1", got.rawQuery)
	}
	upURL, err := url.Parse(up.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	if got.host != upURL.Host {
		t.Errorf("upstream Host = %q, want %q", got.host, upURL.Host)
	}

	want := map[string][]string{
		"Authorization":            {"Bearer fake-token-for-tests"},
		"X-Api-Key":                {"fake-api-key"},
		"Anthropic-Beta":           {"beta-one,beta-two"},
		"X-Claude-Code-Session-Id": {"session-fixture"},
		"User-Agent":               {"claude-cli/0.0.0 (external, cli)"},
		"X-Stainless-Retry-Count":  {"0"},
		"X-Stainless-Timeout":      {"600"},
		"X-Multi":                  {"alpha", "beta"},
	}
	for name, values := range want {
		if gotValues := got.header.Values(name); !reflect.DeepEqual(gotValues, values) {
			t.Errorf("upstream %s = %v, want %v", name, gotValues, values)
		}
	}

	absent := []string{
		"Connection", "X-Hop", "Keep-Alive", "Proxy-Connection", "Te",
		"Upgrade", "Proxy-Authorization", "Trailer", "Transfer-Encoding",
		"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
		"Via", "Accept-Encoding",
	}
	for _, name := range absent {
		if values, ok := got.header[name]; ok {
			t.Errorf("upstream received hop-by-hop or added header %s = %v", name, values)
		}
	}
}

func TestRelayResponseForwardedUnchanged(t *testing.T) {
	const payload = "response-body-bytes"
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Add("X-Repeat", "one")
		h.Add("X-Repeat", "two")
		h.Set("Cache-Control", "no-store")
		h.Set("Connection", "X-Resp-Hop")
		h.Set("X-Resp-Hop", "hop-value")
		h.Set("Keep-Alive", "timeout=5")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, payload)
	})
	_, relaySrv := newRelay(t, up.URL, io.Discard)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		relaySrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}

	if resp.StatusCode != http.StatusCreated {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusCreated)
	}
	if string(body) != payload {
		t.Errorf("body = %q, want %q", body, payload)
	}
	if got := resp.Header.Values("X-Repeat"); !reflect.DeepEqual(got, []string{"one", "two"}) {
		t.Errorf("X-Repeat = %v, want [one two]", got)
	}
	for _, name := range []string{
		"Connection", "X-Resp-Hop", "Keep-Alive", "Te", "Trailer",
		"Transfer-Encoding", "Upgrade", "Proxy-Authenticate", "Proxy-Authorization",
	} {
		if got := resp.Header.Get(name); got != "" {
			t.Errorf("response kept hop-by-hop header %s = %q", name, got)
		}
	}
}

func TestRelaySSEIsFlushedImmediately(t *testing.T) {
	firstRead := make(chan struct{})
	release := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: first\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(firstRead)
		<-release
		_, _ = io.WriteString(w, "data: second\n\n")
	})
	_, relaySrv := newRelay(t, up.URL, io.Discard)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		relaySrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	reader := bufio.NewReader(resp.Body)
	lineCh := make(chan string, 1)
	go func() {
		line, _ := reader.ReadString('\n')
		lineCh <- line
	}()

	select {
	case line := <-lineCh:
		if line != "data: first\n" {
			t.Errorf("first line = %q, want %q", line, "data: first\n")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the first SSE line was not flushed before the upstream finished")
	}
	<-firstRead
	close(release)
}

func TestRelayAbortedHubStreamIsNotCleanEOF(t *testing.T) {
	hub := abruptUpstream(t, "data: first\n\n")
	var log syncBuffer
	_, relaySrv := newRelay(t, hub.URL, &log)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		relaySrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		t.Fatalf("client read ended with a clean EOF after %q; want a broken connection", body)
	}
	if !waitForLog(t, &log, "aborted", 2*time.Second) {
		t.Errorf("log = %q, want an aborted marker", log.String())
	}
}

func TestRelayAbortedDirectStreamIsNotCleanEOF(t *testing.T) {
	direct := abruptUpstream(t, "data: first\n\n")
	s, relaySrv := newRelay(t, "http://127.0.0.1:1", io.Discard)
	directURL, err := url.Parse(direct.URL)
	if err != nil {
		t.Fatalf("parse direct URL: %v", err)
	}
	s.directURL = directURL
	s.noteProbe(false)
	s.noteProbe(false)
	if s.Route() != RouteDirect {
		t.Fatalf("route = %v, want direct", s.Route())
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		relaySrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		t.Fatalf("client read ended with a clean EOF after %q; want a broken connection", body)
	}
}

func TestRelayCompressionPassthrough(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = io.WriteString(gz, "compressed payload")
	_ = gz.Close()
	payload := buf.Bytes()

	gotEncoding := make(chan string, 1)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotEncoding <- r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	})
	_, relaySrv := newRelay(t, up.URL, io.Discard)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		relaySrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}

	if got := <-gotEncoding; got != "gzip" {
		t.Errorf("upstream Accept-Encoding = %q, want gzip", got)
	}
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
	}
	if !bytes.Equal(body, payload) {
		t.Errorf("body was changed (%d bytes, want %d)", len(body), len(payload))
	}
}

func TestRelayClientCancelCancelsUpstream(t *testing.T) {
	upstreamDone := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
		close(upstreamDone)
	})
	_, relaySrv := newRelay(t, up.URL, io.Discard)

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		relaySrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through relay: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	select {
	case <-upstreamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling the client did not cancel the upstream request")
	}
}

func TestRelayRoutesHubWhenHealthy(t *testing.T) {
	var hubHits atomic.Int32
	hubPath := make(chan string, 1)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hubHits.Add(1)
		hubPath <- r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "from hub")
	})
	s, relaySrv := newRelay(t, hub.URL, io.Discard)

	if s.Route() != RouteHub {
		t.Fatalf("initial route = %v, want hub", s.Route())
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, relaySrv.URL+"/anthropic/v1/messages", nil)
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "from hub" {
		t.Errorf("body = %q, want %q", body, "from hub")
	}
	if hubHits.Load() != 1 {
		t.Errorf("hub hits = %d, want 1", hubHits.Load())
	}
	if got := <-hubPath; got != "/anthropic/v1/messages" {
		t.Errorf("hub path = %q, want /anthropic/v1/messages", got)
	}
}

func TestRelaySwitchesDirectAfterTwoProbeFailuresAndBackAfterTwoSuccesses(t *testing.T) {
	var log syncBuffer
	s, _ := newRelay(t, "http://127.0.0.1:1", &log)

	s.noteProbe(false)
	if s.Route() != RouteHub {
		t.Fatalf("after one failure route = %v, want hub", s.Route())
	}
	s.noteProbe(false)
	if s.Route() != RouteDirect {
		t.Fatalf("after two failures route = %v, want direct", s.Route())
	}
	if s.Route() != RouteDirect {
		t.Fatalf("route = %v, want direct", s.Route())
	}
	if !strings.Contains(log.String(), "hub unreachable") {
		t.Errorf("log = %q, want the direct route change", log.String())
	}

	s.noteProbe(true)
	if s.Route() != RouteDirect {
		t.Fatalf("after one success route = %v, want direct", s.Route())
	}
	s.noteProbe(true)
	if s.Route() != RouteHub {
		t.Fatalf("after two successes route = %v, want hub", s.Route())
	}
	if !strings.Contains(log.String(), "hub reachable again") {
		t.Errorf("log = %q, want the hub route change", log.String())
	}
}

// probeHit is one request the fake hub saw from the probe loop.
type probeHit struct {
	method string
	path   string
}

// TestRelayProbeLoopChecksHealthzEveryFiveSeconds drives runProbes itself from
// a fake clock: it must start the loop, probe GET <hub>/healthz every five
// seconds with a one-second timeout, switch to direct after two failures and
// back to the hub after two successes.
func TestRelayProbeLoopChecksHealthzEveryFiveSeconds(t *testing.T) {
	var (
		mu     sync.Mutex
		hits   []probeHit
		status atomic.Int32
	)
	status.Store(http.StatusInternalServerError)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, probeHit{method: r.Method, path: r.URL.Path})
		mu.Unlock()
		w.WriteHeader(int(status.Load()))
	})

	var log syncBuffer
	s, err := New(Config{Port: 8803, HubURL: hub.URL, Log: &log})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.probeEvery != DefaultProbeInterval {
		t.Errorf("probe interval = %s, want %s", s.probeEvery, DefaultProbeInterval)
	}
	if s.probeFor != DefaultProbeTimeout {
		t.Errorf("probe timeout = %s, want %s", s.probeFor, DefaultProbeTimeout)
	}

	ticks := make(chan time.Time)
	factory := make(chan time.Duration, 1)
	stopCalled := make(chan struct{}, 1)
	s.ticks = func(every time.Duration) (<-chan time.Time, func()) {
		factory <- every
		return ticks, func() { stopCalled <- struct{}{} }
	}
	results := make(chan bool, 8)
	s.onProbe = func(ok bool) { results <- ok }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.runProbes(ctx)
		close(done)
	}()

	select {
	case every := <-factory:
		if every != DefaultProbeInterval {
			t.Errorf("probe ticker interval = %s, want %s", every, DefaultProbeInterval)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runProbes did not start its ticker")
	}

	tick := func() bool {
		t.Helper()
		ticks <- time.Now()
		select {
		case ok := <-results:
			return ok
		case <-time.After(2 * time.Second):
			t.Fatal("runProbes did not probe after a tick")
			return false
		}
	}

	if ok := tick(); ok {
		t.Fatal("first probe against a failing hub reported success")
	}
	if s.Route() != RouteHub {
		t.Fatalf("after one failure route = %v, want hub", s.Route())
	}
	if ok := tick(); ok {
		t.Fatal("second probe against a failing hub reported success")
	}
	if s.Route() != RouteDirect {
		t.Fatalf("after two failures route = %v, want direct", s.Route())
	}
	if !strings.Contains(log.String(), "hub unreachable") {
		t.Errorf("log = %q, want the direct route change", log.String())
	}

	status.Store(http.StatusOK)
	if ok := tick(); !ok {
		t.Fatal("first probe against a healthy hub reported failure")
	}
	if s.Route() != RouteDirect {
		t.Fatalf("after one success route = %v, want direct", s.Route())
	}
	if ok := tick(); !ok {
		t.Fatal("second probe against a healthy hub reported failure")
	}
	if s.Route() != RouteHub {
		t.Fatalf("after two successes route = %v, want hub", s.Route())
	}
	if !strings.Contains(log.String(), "hub reachable again") {
		t.Errorf("log = %q, want the hub route change", log.String())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runProbes did not stop when the context was cancelled")
	}
	select {
	case <-stopCalled:
	default:
		t.Error("runProbes did not stop its ticker")
	}

	mu.Lock()
	got := append([]probeHit(nil), hits...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("hub probes = %d, want 4", len(got))
	}
	for i, hit := range got {
		if hit.method != http.MethodGet {
			t.Errorf("probe %d method = %q, want GET", i, hit.method)
		}
		if hit.path != "/healthz" {
			t.Errorf("probe %d path = %q, want /healthz", i, hit.path)
		}
	}
}

// TestRelayProbeHonorsTimeout checks that a hub which never answers makes the
// probe fail within its timeout and that the upstream request is cancelled.
func TestRelayProbeHonorsTimeout(t *testing.T) {
	released := make(chan struct{})
	hub := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(released)
	})
	s, err := New(Config{Port: 8803, HubURL: hub.URL, ProbeTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	start := time.Now()
	if s.probe(context.Background()) {
		t.Fatal("probe against a hanging hub reported healthy")
	}
	elapsed := time.Since(start)
	if elapsed < 40*time.Millisecond || elapsed > time.Second {
		t.Errorf("probe took %s, want about the 50ms timeout", elapsed)
	}
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Error("the probe timeout did not cancel the upstream request")
	}
}

func TestRelayDirectRouteStripsPrefix(t *testing.T) {
	gotPath := make(chan string, 1)
	direct := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	})
	s, relaySrv := newRelay(t, "http://127.0.0.1:1", io.Discard)
	directURL, _ := url.Parse(direct.URL)
	s.directURL = directURL
	s.noteProbe(false)
	s.noteProbe(false)
	if s.Route() != RouteDirect {
		t.Fatalf("route = %v, want direct", s.Route())
	}

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodHead,
		relaySrv.URL+"/anthropic/api/hello", nil)
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("HEAD through relay: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := <-gotPath; got != "/api/hello" {
		t.Errorf("direct path = %q, want /api/hello (prefix stripped)", got)
	}
}

func TestRelayDialFailureFallsBackDirectForRequest(t *testing.T) {
	direct := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.Error(w, "wrong path "+r.URL.Path, http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"model":"x"}` {
			http.Error(w, "wrong body", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-token-should-not-appear" {
			http.Error(w, "wrong auth", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "direct response")
	})

	var log syncBuffer
	s, relaySrv := newRelay(t, closedURL(t), &log)
	directURL, _ := url.Parse(direct.URL)
	s.directURL = directURL

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, relaySrv.URL+"/anthropic/v1/messages",
		strings.NewReader(`{"model":"x"}`))
	req.Header.Set("Authorization", "Bearer test-token-should-not-appear")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "direct response" {
		t.Fatalf("response = %d %q, want 200 direct response", resp.StatusCode, body)
	}
	if !waitForLog(t, &log, "direct", 2*time.Second) {
		t.Errorf("log = %q, want the request logged as direct", log.String())
	}
}

// waitForLog waits until the buffer contains want.
func waitForLog(t *testing.T, buf *syncBuffer, want string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), want) {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return strings.Contains(buf.String(), want)
}

func TestRelayFailureAfterBytesReachedHubIsNotRetried(t *testing.T) {
	var hubHits atomic.Int32
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hubHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		// Close the connection without a response: the request bytes reached
		// the hub, so the relay must not send them to Anthropic again.
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("test hub cannot hijack")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	})

	var directHits atomic.Int32
	direct := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	s, relaySrv := newRelay(t, hub.URL, io.Discard)
	directURL, _ := url.Parse(direct.URL)
	s.directURL = directURL

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, relaySrv.URL+"/anthropic/v1/messages",
		strings.NewReader(`{"model":"x"}`))
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	if hubHits.Load() != 1 {
		t.Errorf("hub hits = %d, want 1", hubHits.Load())
	}
	if directHits.Load() != 0 {
		t.Errorf("direct hits = %d, want 0 (the request must not be re-sent)", directHits.Load())
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", resp.StatusCode)
	}
}

func TestRelayPanicAffectsOnlyOneRequest(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	s, relaySrv := newRelay(t, up.URL, io.Discard)

	var once sync.Once
	s.beforeProxy = func() {
		once.Do(func() { panic("boom") })
	}

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, relaySrv.URL+"/anthropic/v1/messages", nil)
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("first request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("first status = %d, want 502", resp.StatusCode)
	}

	resp, err = testClient().Do(req)
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Errorf("second response = %d %q, want 200 ok", resp.StatusCode, body)
	}
}

func TestRelayLogsNeverContainRequestContent(t *testing.T) {
	const (
		token       = "test-token-should-not-appear"
		bodyMarker  = "body-marker-should-not-appear"
		queryMarker = "query-marker-should-not-appear"
	)
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	var log syncBuffer
	_, relaySrv := newRelay(t, up.URL, &log)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
		relaySrv.URL+"/anthropic/v1/messages?marker="+queryMarker,
		strings.NewReader(`{"marker":"`+bodyMarker+`"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through relay: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if !waitForLog(t, &log, "POST /anthropic/v1/messages hub 200", 2*time.Second) {
		t.Errorf("log = %q, want the method, path without query, route and status", log.String())
	}
	logged := log.String()
	for _, secret := range []string{token, bodyMarker, queryMarker} {
		if strings.Contains(logged, secret) {
			t.Errorf("log contains request content %q:\n%s", secret, logged)
		}
	}
}

// TestRelayLogContentOnErrorPaths checks every failure path the relay can take:
// the log must still carry only method, path without query, route, status and
// duration, never the Authorization header, the body or the query string.
func TestRelayLogContentOnErrorPaths(t *testing.T) {
	const (
		token       = "test-token-should-not-appear"
		bodyMarker  = "body-marker-should-not-appear"
		queryMarker = "query-marker-should-not-appear"
	)
	checkClean := func(t *testing.T, log *syncBuffer) {
		t.Helper()
		logged := log.String()
		for _, secret := range []string{token, bodyMarker, queryMarker} {
			if strings.Contains(logged, secret) {
				t.Errorf("log contains request content %q:\n%s", secret, logged)
			}
		}
	}
	newRequest := func(t *testing.T, target string) *http.Request {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
			target+"?marker="+queryMarker, strings.NewReader(`{"marker":"`+bodyMarker+`"}`))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}

	t.Run("502 when hub and direct are unreachable", func(t *testing.T) {
		var log syncBuffer
		s, relaySrv := newRelay(t, closedURL(t), &log)
		directURL, err := url.Parse(closedURL(t))
		if err != nil {
			t.Fatalf("parse closed direct URL: %v", err)
		}
		s.directURL = directURL

		req := newRequest(t, relaySrv.URL+"/anthropic/v1/messages")
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatalf("POST through relay: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
		if !waitForLog(t, &log, "POST /anthropic/v1/messages", 2*time.Second) {
			t.Fatalf("log = %q, want a request line", log.String())
		}
		checkClean(t, &log)
	})

	t.Run("direct route", func(t *testing.T) {
		direct := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		})
		var log syncBuffer
		s, relaySrv := newRelay(t, "http://127.0.0.1:1", &log)
		directURL, err := url.Parse(direct.URL)
		if err != nil {
			t.Fatalf("parse direct URL: %v", err)
		}
		s.directURL = directURL
		s.noteProbe(false)
		s.noteProbe(false)
		if s.Route() != RouteDirect {
			t.Fatalf("route = %v, want direct", s.Route())
		}

		req := newRequest(t, relaySrv.URL+"/anthropic/v1/messages")
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatalf("POST through relay: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if !waitForLog(t, &log, "direct 200", 2*time.Second) {
			t.Fatalf("log = %q, want the request logged as direct", log.String())
		}
		checkClean(t, &log)
	})

	t.Run("client cancel mid-stream", func(t *testing.T) {
		upstreamDone := make(chan struct{})
		up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			close(upstreamDone)
		})
		var log syncBuffer
		_, relaySrv := newRelay(t, up.URL, &log)

		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			relaySrv.URL+"/anthropic/v1/messages?marker="+queryMarker,
			strings.NewReader(`{"marker":"`+bodyMarker+`"}`))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatalf("POST through relay: %v", err)
		}
		cancel()
		_ = resp.Body.Close()

		select {
		case <-upstreamDone:
		case <-time.After(5 * time.Second):
			t.Fatal("cancelling the client did not cancel the upstream request")
		}
		if !waitForLog(t, &log, "POST /anthropic/v1/messages", 2*time.Second) {
			t.Fatalf("log = %q, want a request line", log.String())
		}
		checkClean(t, &log)
	})

	t.Run("aborted hub stream", func(t *testing.T) {
		hub := abruptUpstream(t, "data: first\n\n")
		var log syncBuffer
		_, relaySrv := newRelay(t, hub.URL, &log)

		req := newRequest(t, relaySrv.URL+"/anthropic/v1/messages")
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatalf("POST through relay: %v", err)
		}
		_, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr == nil {
			t.Fatal("client read ended with a clean EOF; want a broken connection")
		}
		if !waitForLog(t, &log, "aborted", 2*time.Second) {
			t.Fatalf("log = %q, want an aborted marker", log.String())
		}
		checkClean(t, &log)
	})
}

func TestRelayRouting404(t *testing.T) {
	_, relaySrv := newRelay(t, "http://127.0.0.1:1", io.Discard)
	for _, path := range []string{"/", "/healthz", "/anthropic", "/v1/messages", "/other"} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, relaySrv.URL+path, nil)
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestRelayDirectUpstreamIsConstant(t *testing.T) {
	s, err := New(Config{Port: 8803, HubURL: "http://localhost:8801"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := s.directURL.String(); got != DefaultDirectURL {
		t.Errorf("direct URL = %q, want %q", got, DefaultDirectURL)
	}
}

// TestRelayTestServerGuardRejectsProductionDirectUpstream checks the guard that
// every relay test server runs: a server still pointing at the production
// direct upstream is rejected, so no relay test can reach Anthropic.
func TestRelayTestServerGuardRejectsProductionDirectUpstream(t *testing.T) {
	raw, err := New(Config{Port: 8803, HubURL: "http://localhost:8801"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := raw.directURL.String(); got != DefaultDirectURL {
		t.Fatalf("direct URL = %q, want %q", got, DefaultDirectURL)
	}
	if err := guardTestDirectUpstream(raw); err == nil {
		t.Fatal("the guard accepted a relay server with the production direct upstream")
	}

	s, _ := newRelay(t, "http://127.0.0.1:1", io.Discard)
	if err := guardTestDirectUpstream(s); err != nil {
		t.Fatalf("the helper's test server was rejected: %v", err)
	}
	if strings.Contains(s.directURL.String(), "anthropic.com") {
		t.Fatalf("test direct upstream = %q, want a local fake", s.directURL)
	}
}

func TestRelayNewRejectsBadConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"port zero", Config{Port: 0, HubURL: "http://localhost:8801"}},
		{"port too high", Config{Port: 70000, HubURL: "http://localhost:8801"}},
		{"empty hub", Config{Port: 8803}},
		{"plain http remote", Config{Port: 8803, HubURL: "http://hub.example:8801"}},
		{"bad scheme", Config{Port: 8803, HubURL: "ftp://localhost:8801"}},
		{"path", Config{Port: 8803, HubURL: "http://localhost:8801/base"}},
		{"query", Config{Port: 8803, HubURL: "http://localhost:8801/?x=1"}},
		{"userinfo", Config{Port: 8803, HubURL: "http://user:pass@localhost:8801"}}, //nolint:gosec // fake credentials in a test fixture.
	}
	for _, tc := range cases {
		if _, err := New(tc.cfg); err == nil {
			t.Errorf("New(%s) accepted an invalid config", tc.name)
		}
	}
}

func TestActivatedListenerWithoutEnv(t *testing.T) {
	t.Setenv("LISTEN_FDS", "")
	t.Setenv("LISTEN_PID", "")
	ln, activated, err := ActivatedListener()
	if err != nil || activated || ln != nil {
		t.Fatalf("ActivatedListener = (%v, %v, %v), want (nil, false, nil)", ln, activated, err)
	}
}

func TestActivatedListenerIgnoresWrongPID(t *testing.T) {
	t.Setenv("LISTEN_FDS", "1")
	t.Setenv("LISTEN_PID", "1")
	ln, activated, err := ActivatedListener()
	if err != nil || activated || ln != nil {
		t.Fatalf("ActivatedListener = (%v, %v, %v), want (nil, false, nil)", ln, activated, err)
	}
}

// TestActivatedListenerUsesFD3 runs a helper child with an inherited listener
// on fd 3.
func TestActivatedListenerUsesFD3(t *testing.T) {
	if os.Getenv("RELAY_HELPER") == "1" {
		_ = os.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
		ln, activated, err := ActivatedListener()
		if err != nil || !activated || ln == nil {
			os.Exit(3)
		}
		conn, err := ln.Accept()
		if err != nil {
			os.Exit(4)
		}
		_, _ = conn.Write([]byte("ok"))
		_ = conn.Close()
		os.Exit(0)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	tcp, ok := ln.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener is %T, want *net.TCPListener", ln)
	}
	f, err := tcp.File()
	if err != nil {
		t.Fatalf("listener file: %v", err)
	}
	defer func() { _ = f.Close() }()

	// #nosec G204,G702 -- os.Args[0] is this test binary and the argument is a
	// fixed test name.
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=TestActivatedListenerUsesFD3")
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = append(os.Environ(), "RELAY_HELPER=1", "LISTEN_FDS=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("dial helper: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	data, err := io.ReadAll(conn)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("read helper: %v", err)
	}
	if string(data) != "ok" {
		_ = cmd.Process.Kill()
		t.Fatalf("helper wrote %q, want ok", data)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper failed: %v", err)
	}
}

func TestListenIsLoopback(t *testing.T) {
	ln, err := Listen(0)
	if err == nil {
		_ = ln.Close()
		t.Fatal("Listen(0) accepted a zero port")
	}
	ln, err = Listen(8803)
	if err != nil {
		// Port 8803 may be in use on a developer machine; that is not a test
		// failure of the loopback rule.
		return
	}
	defer func() { _ = ln.Close() }()
	addr := ln.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		t.Errorf("listener address = %v, want loopback", addr)
	}
}
