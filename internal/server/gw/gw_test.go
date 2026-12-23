package gw

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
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

// newGateway starts the gateway with a local fake upstream. Only tests in this
// package may replace the unexported upstream field.
func newGateway(t *testing.T, upstreamURL string, logOut io.Writer) *httptest.Server {
	t.Helper()
	u, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("parse upstream URL %q: %v", upstreamURL, err)
	}
	s := New(Config{Log: logOut})
	s.upstream = u
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv
}

// newGatewayWithServerLog also routes the http.Server error log to logOut, so
// the logging test sees every line the gateway can write.
func newGatewayWithServerLog(t *testing.T, upstreamURL string, logOut io.Writer) *httptest.Server {
	t.Helper()
	u, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("parse upstream URL %q: %v", upstreamURL, err)
	}
	s := New(Config{Log: logOut})
	s.upstream = u
	srv := httptest.NewUnstartedServer(s)
	srv.Config.ErrorLog = log.New(logOut, "crucible server gw: ", 0)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func testClient() *http.Client {
	// DisableCompression keeps the test client from adding Accept-Encoding or
	// decompressing responses on its own. The transport also adds the test
	// machine token so recording tests pass the gateway's token check.
	return &http.Client{Transport: machineTokenTransport{base: &http.Transport{DisableCompression: true}}}
}

func closedURL(t *testing.T) string {
	t.Helper()
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close the reserved listener: %v", err)
	}
	return "http://" + addr
}

// sendRaw sends one hand-written HTTP/1.1 request to the gateway, so a test
// can include hop-by-hop headers a Go client would not send, then reads and
// closes the response.
func sendRaw(t *testing.T, gwSrv *httptest.Server, raw string) {
	t.Helper()
	gwURL, err := url.Parse(gwSrv.URL)
	if err != nil {
		t.Fatalf("parse gateway URL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", gwURL.Host)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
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

// readUntil reads from r until the last len(want) bytes equal want.
func readUntil(r *bufio.Reader, want string) error {
	window := make([]byte, 0, len(want))
	for {
		b, err := r.ReadByte()
		if err != nil {
			return err
		}
		window = append(window, b)
		if len(window) > len(want) {
			window = window[1:]
		}
		if len(window) == len(want) && string(window) == want {
			return nil
		}
	}
}

func logLineCount(s string) int {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func waitForLogLines(t *testing.T, buf *syncBuffer, want int, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		got := buf.String()
		if logLineCount(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d log lines; got %q", want, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func markerRequest(ctx context.Context, t *testing.T, method, rawURL, body, token string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, rawURL, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestRequestBodyForwardedByteForByte(t *testing.T) {
	body := make([]byte, 10<<20)
	for i := range body {
		body[i] = byte((i*31 + 7) % 256)
	}
	// Non-UTF-8 and NUL bytes, which any text re-encoding would change.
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
	gwSrv := newGateway(t, up.URL, io.Discard)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+"/anthropic/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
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

func TestRawQueryForwardedExactly(t *testing.T) {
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
			gwSrv := newGateway(t, up.URL, io.Discard)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
				gwSrv.URL+"/anthropic/v1/messages"+tc.raw, nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			resp, err := testClient().Do(req)
			if err != nil {
				t.Fatalf("GET through gateway: %v", err)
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

func TestRequestHeadersForwardedUnchanged(t *testing.T) {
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
	gwSrv := newGateway(t, up.URL, io.Discard)

	raw := strings.Join([]string{
		"POST /anthropic/v1/messages?x=1 HTTP/1.1",
		"Host: gateway.example",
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
	sendRaw(t, gwSrv, raw)

	got := <-gotCh
	if got.method != http.MethodPost {
		t.Errorf("upstream method = %q, want POST", got.method)
	}
	if got.path != "/v1/messages" {
		t.Errorf("upstream path = %q, want /v1/messages", got.path)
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
		"Accept-Encoding":          {"gzip, identity"},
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
		"Via",
	}
	for _, name := range absent {
		if values, ok := got.header[name]; ok {
			t.Errorf("upstream received hop-by-hop or added header %s = %v", name, values)
		}
	}
}

func TestConnectionNamedHeadersAreDropped(t *testing.T) {
	gotCh := make(chan http.Header, 1)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotCh <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	})
	gwSrv := newGateway(t, up.URL, io.Discard)

	raw := strings.Join([]string{
		"POST /anthropic/v1/messages HTTP/1.1",
		"Host: gateway.example",
		"Authorization: Bearer fake-token-for-tests",
		"Connection: X-Forwarded-For, X-Custom-Hop, keep-alive",
		"X-Forwarded-For: 192.0.2.1",
		"X-Custom-Hop: hop-value",
		"Content-Length: 0",
		"",
		"",
	}, "\r\n")
	sendRaw(t, gwSrv, raw)

	got := <-gotCh
	if values, ok := got["Authorization"]; !ok || !reflect.DeepEqual(values, []string{"Bearer fake-token-for-tests"}) {
		t.Errorf("Authorization = %v, want the forwarded fake token", values)
	}
	for _, name := range []string{"X-Forwarded-For", "X-Custom-Hop", "Connection"} {
		if values, ok := got[name]; ok {
			t.Errorf("header %s was named hop-by-hop but reached upstream: %v", name, values)
		}
	}
}

func TestResponseForwardedUnchanged(t *testing.T) {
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
	gwSrv := newGateway(t, up.URL, io.Discard)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		gwSrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through gateway: %v", err)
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
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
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

func TestSSEIsFlushedImmediately(t *testing.T) {
	firstRead := make(chan struct{})
	upDone := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		_, _ = io.WriteString(w, "data: first\n\n")
		flusher.Flush()
		select {
		case <-firstRead:
		case <-time.After(5 * time.Second):
			return
		}
		_, _ = io.WriteString(w, "data: second\n\n")
		flusher.Flush()
		close(upDone)
	})
	gwSrv := newGateway(t, up.URL, io.Discard)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		gwSrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	br := bufio.NewReader(resp.Body)
	if err := readUntil(br, "data: first\n\n"); err != nil {
		t.Fatalf("gateway did not flush the first event: %v", err)
	}
	close(firstRead)
	if err := readUntil(br, "data: second\n\n"); err != nil {
		t.Fatalf("gateway did not flush the second event: %v", err)
	}
	select {
	case <-upDone:
	case <-ctx.Done():
		t.Fatal("upstream never finished after the test read both events")
	}
}

func TestCompressionNegotiationAndPassThrough(t *testing.T) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte("body that must stay compressed")); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	gzipBody := compressed.Bytes()

	t.Run("client sent gzip", func(t *testing.T) {
		seen := make(chan string, 1)
		up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			seen <- r.Header.Get("Accept-Encoding")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(gzipBody)
		})
		gwSrv := newGateway(t, up.URL, io.Discard)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
			gwSrv.URL+"/anthropic/v1/messages", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatalf("GET through gateway: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}

		if got := <-seen; got != "gzip, identity" {
			t.Errorf("upstream Accept-Encoding = %q, want %q", got, "gzip, identity")
		}
		if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Errorf("Content-Encoding = %q, want gzip", got)
		}
		if !bytes.Equal(body, gzipBody) {
			t.Errorf("client received %d bytes, want the identical %d compressed bytes", len(body), len(gzipBody))
		}
	})

	t.Run("client sent br and zstd", func(t *testing.T) {
		seen := make(chan string, 1)
		up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			seen <- r.Header.Get("Accept-Encoding")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(gzipBody)
		})
		gwSrv := newGateway(t, up.URL, io.Discard)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
			gwSrv.URL+"/anthropic/v1/messages", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Accept-Encoding", "br, zstd")
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatalf("GET through gateway: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}

		if got := <-seen; got != "gzip, identity" {
			t.Errorf("upstream Accept-Encoding = %q, want %q", got, "gzip, identity")
		}
		if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Errorf("Content-Encoding = %q, want gzip", got)
		}
		if !bytes.Equal(body, gzipBody) {
			t.Errorf("client received %d bytes, want the identical %d compressed bytes", len(body), len(gzipBody))
		}
	})

	t.Run("client sent none", func(t *testing.T) {
		seen := make(chan string, 1)
		up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			seen <- r.Header.Get("Accept-Encoding")
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "plain")
		})
		gwSrv := newGateway(t, up.URL, io.Discard)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
			gwSrv.URL+"/anthropic/v1/messages", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatalf("GET through gateway: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}

		if got := <-seen; got != "gzip, identity" {
			t.Errorf("upstream Accept-Encoding = %q, want %q", got, "gzip, identity")
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Errorf("Content-Encoding = %q, want none", got)
		}
		if string(body) != "plain" {
			t.Errorf("body = %q, want plain", body)
		}
	})
}

func TestGatewayAsksUpstreamForDecodableEncodingAndForwardsGzipReply(t *testing.T) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte("gzipped reply body")); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	gzipBody := compressed.Bytes()

	seen := make(chan string, 1)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(gzipBody)
	})
	gwSrv := newGateway(t, up.URL, io.Discard)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+"/anthropic/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Accept-Encoding", "br, zstd")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}

	if got := <-seen; got != "gzip, identity" {
		t.Errorf("upstream Accept-Encoding = %q, want %q", got, "gzip, identity")
	}
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", got)
	}
	if !bytes.Equal(body, gzipBody) {
		t.Errorf("client received %d bytes, want the identical %d compressed bytes", len(body), len(gzipBody))
	}
}

func TestClientCancelCancelsUpstream(t *testing.T) {
	cancelled := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		_, _ = io.WriteString(w, "data: first\n\n")
		flusher.Flush()
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(5 * time.Second):
		}
	})
	gwSrv := newGateway(t, up.URL, io.Discard)

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		gwSrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	br := bufio.NewReader(resp.Body)
	if err := readUntil(br, "data: first\n\n"); err != nil {
		t.Fatalf("read first event: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("upstream request was not cancelled within 1s of the client disconnecting")
	}
}

func TestUpstreamFailureReturns502(t *testing.T) {
	gwSrv := newGateway(t, closedURL(t), io.Discard)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		gwSrv.URL+"/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	if string(body) != "bad gateway" {
		t.Errorf("body = %q, want the fixed %q", body, "bad gateway")
	}
	if len(body) > 64 {
		t.Errorf("error body is %d bytes; want a short fixed string", len(body))
	}
}

func TestLogsNeverContainRequestContent(t *testing.T) {
	const (
		tokenMarker = "test-token-should-not-appear"
		bodyMarker  = "body-should-not-appear"
		queryMarker = "secret=q"
	)
	logOut := &syncBuffer{}
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/messages":
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		case "/v1/fail":
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_ = conn.Close()
		case "/v1/cancel":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			if !ok {
				return
			}
			_, _ = io.WriteString(w, "data: first\n\n")
			flusher.Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	})
	gwSrv := newGatewayWithServerLog(t, up.URL, logOut)
	client := testClient()

	// Success.
	successReq := markerRequest(context.Background(), t, http.MethodPost,
		gwSrv.URL+"/anthropic/v1/messages?"+queryMarker, bodyMarker, tokenMarker)
	successResp, err := client.Do(successReq)
	if err != nil {
		t.Fatalf("success request: %v", err)
	}
	defer func() { _ = successResp.Body.Close() }()
	_, _ = io.Copy(io.Discard, successResp.Body)
	_ = successResp.Body.Close()
	if successResp.StatusCode != http.StatusOK {
		t.Fatalf("success status = %d, want 200", successResp.StatusCode)
	}

	// Failure before a response.
	failReq := markerRequest(context.Background(), t, http.MethodPost,
		gwSrv.URL+"/anthropic/v1/fail?"+queryMarker, bodyMarker, tokenMarker)
	failResp, err := client.Do(failReq)
	if err != nil {
		t.Fatalf("failure request: %v", err)
	}
	defer func() { _ = failResp.Body.Close() }()
	_, _ = io.Copy(io.Discard, failResp.Body)
	_ = failResp.Body.Close()
	if failResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("failure status = %d, want 502", failResp.StatusCode)
	}

	// Client cancel mid-stream.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelReq := markerRequest(cancelCtx, t, http.MethodPost,
		gwSrv.URL+"/anthropic/v1/cancel?"+queryMarker, bodyMarker, tokenMarker)
	cancelResp, err := client.Do(cancelReq)
	if err != nil {
		t.Fatalf("cancel request: %v", err)
	}
	defer func() { _ = cancelResp.Body.Close() }()
	br := bufio.NewReader(cancelResp.Body)
	if err := readUntil(br, "data: first\n\n"); err != nil {
		t.Fatalf("read first event: %v", err)
	}
	cancel()
	_ = cancelResp.Body.Close()

	logs := waitForLogLines(t, logOut, 3, 3*time.Second)
	for _, marker := range []string{tokenMarker, bodyMarker, queryMarker, "secret"} {
		if strings.Contains(logs, marker) {
			t.Errorf("logs contain request content %q: %q", marker, logs)
		}
	}
	lines := strings.Split(strings.TrimRight(logs, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d log lines, want one per request (3): %q", len(lines), logs)
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "gw: ") {
			t.Errorf("unexpected non-request log line: %q", line)
		}
	}
}

func TestUpstreamIsFixed(t *testing.T) {
	if defaultUpstreamURL != "https://api.anthropic.com" {
		t.Fatalf("defaultUpstreamURL = %q, want https://api.anthropic.com", defaultUpstreamURL)
	}
	s := New(Config{})
	if got := s.upstream.String(); got != defaultUpstreamURL {
		t.Errorf("production upstream = %q, want %q", got, defaultUpstreamURL)
	}

	configType := reflect.TypeOf(Config{})
	wantFields := []string{"Log", "Sink", "Payloads", "Tokens", "Now"}
	if configType.NumField() != len(wantFields) {
		t.Errorf("Config fields = %d; want %v so no exported setting can change the upstream",
			configType.NumField(), wantFields)
	} else {
		for i, name := range wantFields {
			if configType.Field(i).Name != name {
				t.Errorf("Config field %d = %q, want %q", i, configType.Field(i).Name, name)
			}
		}
	}
	serverType := reflect.TypeOf(Server{})
	for i := 0; i < serverType.NumField(); i++ {
		if field := serverType.Field(i); field.PkgPath == "" {
			t.Errorf("Server exposes exported field %q; the upstream must not be settable from outside", field.Name)
		}
	}
}

func TestRouting(t *testing.T) {
	var mu sync.Mutex
	var forwarded []string
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		forwarded = append(forwarded, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	gwSrv := newGateway(t, up.URL, io.Discard)
	client := testClient()

	cases := []struct {
		name          string
		path          string
		wantStatus    int
		wantBody      string
		wantForwarded string
	}{
		{"prefixed", "/anthropic/v1/messages", http.StatusOK, "", "/v1/messages"},
		{"root under prefix", "/anthropic/", http.StatusOK, "", "/"},
		{"no prefix", "/v1/messages", http.StatusNotFound, "not found", ""},
		{"bare prefix", "/anthropic", http.StatusNotFound, "not found", ""},
		{"prefix lookalike", "/anthropicx/v1/messages", http.StatusNotFound, "not found", ""},
		{"health", "/healthz", http.StatusOK, "ok", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			before := len(forwarded)
			mu.Unlock()

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
				gwSrv.URL+tc.path, nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("GET %s: %v", tc.path, err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}

			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d; body = %q", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantBody != "" && string(body) != tc.wantBody {
				t.Errorf("body = %q, want %q", body, tc.wantBody)
			}

			mu.Lock()
			after := len(forwarded)
			var last string
			if after > before {
				last = forwarded[after-1]
			}
			mu.Unlock()
			if tc.wantForwarded == "" {
				if after != before {
					t.Errorf("request was forwarded to %q; want 404", last)
				}
				return
			}
			if after != before+1 {
				t.Fatalf("upstream saw %d requests, want 1", after-before)
			}
			if last != tc.wantForwarded {
				t.Errorf("upstream path = %q, want %q", last, tc.wantForwarded)
			}
		})
	}
}

func TestRequestBodyIsStreamed(t *testing.T) {
	firstChunkSeen := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, len("chunk-one"))
		if _, err := io.ReadFull(r.Body, buf); err != nil {
			return
		}
		if string(buf) != "chunk-one" {
			return
		}
		close(firstChunkSeen)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	gwSrv := newGateway(t, up.URL, io.Discard)

	pr, pw := io.Pipe()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+"/anthropic/v1/messages", pr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	result := make(chan error, 1)
	go func() {
		resp, err := testClient().Do(req)
		if err != nil {
			result <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		result <- resp.Body.Close()
	}()

	if _, err := pw.Write([]byte("chunk-one")); err != nil {
		t.Fatalf("write first chunk: %v", err)
	}
	select {
	case <-firstChunkSeen:
	case <-time.After(2 * time.Second):
		_ = pw.Close()
		t.Fatal("gateway buffered the request body instead of streaming it")
	}
	if _, err := pw.Write([]byte("chunk-two")); err != nil {
		t.Fatalf("write second chunk: %v", err)
	}
	if err := pw.Close(); err != nil {
		t.Fatalf("close request body: %v", err)
	}

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not finish")
	}
}

func TestTransportAndServerSettings(t *testing.T) {
	s := New(Config{})
	if !s.transport.DisableCompression {
		t.Error("transport adds Accept-Encoding or decompresses: DisableCompression is false")
	}
	if s.transport.Proxy != nil {
		t.Error("transport uses an environment proxy; the sign-in token must go only to Anthropic")
	}
	if s.transport.ResponseHeaderTimeout != 0 {
		t.Errorf("ResponseHeaderTimeout = %v, want none", s.transport.ResponseHeaderTimeout)
	}
	if s.transport.TLSClientConfig != nil {
		t.Error("TLSClientConfig is set; TLS verification must stay at its default (on)")
	}

	srv := NewHTTPServer("127.0.0.1:0", s, io.Discard)
	if srv.ReadHeaderTimeout <= 0 {
		t.Errorf("ReadHeaderTimeout = %v, want a positive value", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 0 {
		t.Errorf("ReadTimeout = %v, want none", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want none", srv.WriteTimeout)
	}
	if srv.ErrorLog == nil {
		t.Error("ErrorLog is nil")
	}
}

func TestLogLineIsSanitized(t *testing.T) {
	if got := sanitizeLogPath("/v1/messages\nfake"); strings.Contains(got, "\n") {
		t.Errorf("sanitizeLogPath left a newline: %q", got)
	}
}
