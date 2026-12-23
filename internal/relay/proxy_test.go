package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newProxyRelay(t *testing.T, hubURL, directURL string, logOut io.Writer, mutate func(*Config)) (*Server, *httptest.Server, *CA) {
	t.Helper()
	ca := mustCA(t, filepathJoin(t.TempDir(), "ca"))
	cfg := Config{Port: 8803, HubURL: hubURL, Log: logOut, CA: ca}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if directURL == "" {
		direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusBadGateway, "test direct upstream")
		}))
		t.Cleanup(direct.Close)
		directURL = direct.URL
	}
	u, err := url.Parse(directURL)
	if err != nil {
		t.Fatalf("parse direct URL: %v", err)
	}
	s.directURL = u
	if err := guardTestDirectUpstream(s); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv, ca
}

func filepathJoin(a, b string) string {
	if a == "" {
		return b
	}
	return strings.TrimRight(a, "/") + "/" + b
}

// dialConnect sends a raw CONNECT to relayAddr and reads the status line and
// headers.
func dialConnect(t *testing.T, relayAddr, authority string) (net.Conn, int, *bufio.Reader) {
	t.Helper()
	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", relayAddr)
	if err != nil {
		t.Fatalf("dial relay %s: %v", relayAddr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("deadline: %v", err)
	}
	if _, err := io.WriteString(conn, "CONNECT "+authority+" HTTP/1.1\r\nHost: "+authority+"\r\n\r\n"); err != nil {
		t.Fatalf("send CONNECT: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read CONNECT status: %v", err)
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		t.Fatalf("bad status line %q", statusLine)
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("bad status code in %q", statusLine)
	}
	for {
		line, readErr := br.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read CONNECT headers: %v", readErr)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, code, br
}

// openMITM performs CONNECT api.anthropic.com:443 and a TLS handshake verified
// against ca, returning the TLS connection and its buffered reader.
func openMITM(t *testing.T, relayAddr string, ca *CA, nextProtos []string) (*tls.Conn, *bufio.Reader, tls.ConnectionState) {
	t.Helper()
	conn, code, br := dialConnect(t, relayAddr, "api.anthropic.com:443")
	if code != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", code)
	}
	base := conn
	if br.Buffered() > 0 {
		base = &testBufferedConn{Conn: conn, r: br}
	}
	tlsConn := tls.Client(base, &tls.Config{
		RootCAs:    ca.Pool(),
		ServerName: PermittedCAHost,
		NextProtos: nextProtos,
		MinVersion: tls.VersionTLS12,
	})
	if err := tlsConn.HandshakeContext(context.Background()); err != nil {
		t.Fatalf("TLS handshake: %v", err)
	}
	t.Cleanup(func() { _ = tlsConn.Close() })
	return tlsConn, bufio.NewReader(tlsConn), tlsConn.ConnectionState()
}

type testBufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *testBufferedConn) Read(p []byte) (int, error) {
	if c.r != nil && c.r.Buffered() > 0 {
		return c.r.Read(p)
	}
	return c.Conn.Read(p)
}

// proxyHTTPClient returns a client that reaches https://api.anthropic.com via
// the relay's CONNECT proxy. The Proxy field is nil; CONNECT is performed in
// DialContext so the transport's own TLS handshake verifies the relay's leaf
// against ca.
func proxyHTTPClient(t *testing.T, relayAddr string, ca *CA) *http.Client {
	t.Helper()
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _ string, addr string) (net.Conn, error) {
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "tcp", relayAddr)
			if err != nil {
				return nil, err
			}
			if deadline, ok := ctx.Deadline(); ok {
				_ = conn.SetDeadline(deadline)
			}
			if _, err := io.WriteString(conn, "CONNECT "+addr+" HTTP/1.1\r\nHost: "+addr+"\r\n\r\n"); err != nil {
				_ = conn.Close()
				return nil, err
			}
			br := bufio.NewReader(conn)
			line, err := br.ReadString('\n')
			if err != nil {
				_ = conn.Close()
				return nil, err
			}
			fields := strings.Fields(line)
			if len(fields) < 2 || fields[1] != "200" {
				_ = conn.Close()
				return nil, fmt.Errorf("proxy CONNECT answered %q", strings.TrimSpace(line))
			}
			for {
				h, readErr := br.ReadString('\n')
				if readErr != nil {
					_ = conn.Close()
					return nil, readErr
				}
				if h == "\r\n" || h == "\n" {
					break
				}
			}
			if br.Buffered() > 0 {
				return &testBufferedConn{Conn: conn, r: br}, nil
			}
			return conn, nil
		},
		TLSClientConfig: &tls.Config{
			RootCAs:    ca.Pool(),
			ServerName: PermittedCAHost,
			NextProtos: []string{"http/1.1"},
			MinVersion: tls.VersionTLS12,
		},
		ForceAttemptHTTP2:  false,
		DisableCompression: true,
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

type recordedProxyRequest struct {
	method   string
	path     string
	rawQuery string
	host     string
	header   http.Header
	body     []byte
}

func TestProxyMessagesGoToHubAndStream(t *testing.T) {
	const (
		token  = "test-token-marker"
		first  = "event: message_start\ndata: {}\n\n"
		second = "event: message_stop\ndata: {}\n\n"
	)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(release) }) }
	gotCh := make(chan *recordedProxyRequest, 1)
	var hubHits atomic.Int32
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hubHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		gotCh <- &recordedProxyRequest{
			method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery,
			host: r.Host, header: r.Header.Clone(), body: body,
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, first)
		if flusher != nil {
			flusher.Flush()
		}
		<-release
		_, _ = io.WriteString(w, second)
		if flusher != nil {
			flusher.Flush()
		}
	})
	t.Cleanup(releaseStream)
	var directHits atomic.Int32
	direct := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		writeError(w, http.StatusBadGateway, "wrong route")
	})
	_, relaySrv, ca := newProxyRelay(t, hub.URL, direct.URL, io.Discard, nil)
	client := proxyHTTPClient(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca)

	body := []byte(`{"model":"claude-opus-5-5","stream":true}`)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true&x=%20", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("x-api-key", "fake-api-key")
	req.Header.Set("anthropic-beta", "beta-one,beta-two")
	req.Header.Set("User-Agent", "claude-cli/0.0.0")
	req.Header.Set("X-Multi", "alpha")
	req.Header.Add("X-Multi", "beta")
	req.Header.Set("Connection", "X-Hop, keep-alive")
	req.Header.Set("X-Hop", "hop-value")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	gotFirst := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, gotFirst); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}
	if string(gotFirst) != first {
		t.Fatalf("first chunk = %q, want %q", gotFirst, first)
	}
	releaseStream()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	if string(rest) != second {
		t.Fatalf("rest = %q, want %q", rest, second)
	}

	select {
	case got := <-gotCh:
		if got.method != http.MethodPost {
			t.Errorf("hub method = %q", got.method)
		}
		if got.path != "/anthropic/v1/messages" {
			t.Errorf("hub path = %q, want /anthropic/v1/messages", got.path)
		}
		if got.rawQuery != "beta=true&x=%20" {
			t.Errorf("hub RawQuery = %q, want byte-for-byte query", got.rawQuery)
		}
		if hubURL, _ := url.Parse(hub.URL); got.host != hubURL.Host {
			t.Errorf("hub Host = %q, want %q", got.host, hubURL.Host)
		}
		if !bytes.Equal(got.body, body) {
			t.Errorf("hub body = %q, want %q", got.body, body)
		}
		want := map[string][]string{
			"Authorization":  {"Bearer " + token},
			"X-Api-Key":      {"fake-api-key"},
			"Anthropic-Beta": {"beta-one,beta-two"},
			"User-Agent":     {"claude-cli/0.0.0"},
			"X-Multi":        {"alpha", "beta"},
		}
		for name, wantValues := range want {
			if diff := got.header.Values(name); !equalStrings(diff, wantValues) {
				t.Errorf("hub %s = %v, want %v", name, diff, wantValues)
			}
		}
		for _, absent := range []string{"Connection", "X-Hop", "Keep-Alive", "Proxy-Connection", "Accept-Encoding"} {
			if got.header.Get(absent) != "" {
				t.Errorf("hub received stripped header %s = %q", absent, got.header.Get(absent))
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not receive the request")
	}
	if directHits.Load() != 0 {
		t.Errorf("direct upstream was hit %d times in hub mode", directHits.Load())
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestProxyNonMessagesGoDirect(t *testing.T) {
	var hubHits atomic.Int32
	hub := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hubHits.Add(1)
		writeError(w, http.StatusBadGateway, "hub should not be used")
	})
	gotCh := make(chan *recordedProxyRequest, 4)
	direct := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotCh <- &recordedProxyRequest{
			method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery,
			host: r.Host, header: r.Header.Clone(), body: body,
		}
		w.Header().Set("X-Upstream", "direct")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "direct-ok")
	})
	_, relaySrv, ca := newProxyRelay(t, hub.URL, direct.URL, io.Discard, nil)
	client := proxyHTTPClient(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca)

	for _, tc := range []struct {
		method string
		url    string
		body   string
	}{
		{http.MethodGet, "https://api.anthropic.com/v1/models?foo=bar", ""},
		{http.MethodPost, "https://api.anthropic.com/v1/messages/count_tokens?beta=true", `{"x":1}`},
	} {
		req, err := http.NewRequestWithContext(context.Background(), tc.method, tc.url, strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("build %s: %v", tc.url, err)
		}
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("x-api-key", "fake-key")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s through proxy: %v", tc.method, err)
		}
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(data) != "direct-ok" {
			t.Fatalf("%s response = %d %q", tc.method, resp.StatusCode, data)
		}
		select {
		case got := <-gotCh:
			u, _ := url.Parse(tc.url)
			if got.path != u.Path {
				t.Errorf("direct path = %q, want %q (unchanged)", got.path, u.Path)
			}
			if got.rawQuery != u.RawQuery {
				t.Errorf("direct query = %q, want %q", got.rawQuery, u.RawQuery)
			}
			if got.header.Get("Authorization") != "Bearer test-token" {
				t.Errorf("direct Authorization = %q", got.header.Get("Authorization"))
			}
			if got.body != nil && string(got.body) != tc.body {
				t.Errorf("direct body = %q, want %q", got.body, tc.body)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("direct upstream did not see %s", tc.url)
		}
	}
	if hubHits.Load() != 0 {
		t.Errorf("hub was hit %d times for non-messages paths", hubHits.Load())
	}
}

func TestProxyMessagesFallBackToDirectOnHubDialFailure(t *testing.T) {
	var log syncBuffer
	gotCh := make(chan *recordedProxyRequest, 1)
	direct := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotCh <- &recordedProxyRequest{method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery, host: r.Host, header: r.Header.Clone(), body: body}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "fallback-ok")
	})
	_, relaySrv, ca := newProxyRelay(t, closedURL(t), direct.URL, &log, nil)
	client := proxyHTTPClient(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca)

	body := `{"model":"claude-opus-5-5","messages":[]}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(data) != "fallback-ok" {
		t.Fatalf("response = %d %q, want fallback-ok", resp.StatusCode, data)
	}
	select {
	case got := <-gotCh:
		if got.path != "/v1/messages" {
			t.Errorf("fallback path = %q, want /v1/messages (prefix stripped)", got.path)
		}
		if got.rawQuery != "beta=true" {
			t.Errorf("fallback query = %q", got.rawQuery)
		}
		if string(got.body) != body {
			t.Errorf("fallback body = %q, want %q", got.body, body)
		}
		if got.header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("fallback lost Authorization: %q", got.header.Get("Authorization"))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("direct fallback did not receive the request")
	}
	if !waitForLog(t, &log, "POST /v1/messages direct 200", 2*time.Second) {
		t.Errorf("log = %q, want the direct fallback route line", log.String())
	}
}

func TestProxyBlindTunnelAnyHostAndPort(t *testing.T) {
	var lc net.ListenConfig
	echoLn, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = echoLn.Close() })
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	target := echoLn.Addr().String()

	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", relayAddr)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// Pipeline CONNECT and payload in one write to exercise buffered bytes.
	if _, err := io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\nhello-tunnel"); err != nil {
		t.Fatalf("send CONNECT+payload: %v", err)
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "200") {
		t.Fatalf("CONNECT reply = %q, %v; want 200", line, err)
	}
	for {
		h, readErr := br.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read headers: %v", readErr)
		}
		if h == "\r\n" || h == "\n" {
			break
		}
	}
	buf := make([]byte, len("hello-tunnel"))
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read echoed payload: %v", err)
	}
	if string(buf) != "hello-tunnel" {
		t.Fatalf("echoed payload = %q, want hello-tunnel", buf)
	}
	// The tunnel is opaque bytes: send non-HTTP data and read it back.
	if _, err := conn.Write([]byte{0x16, 0x03, 0x01, 0x00, 0x02, 0xAA, 0xBB}); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	binary := make([]byte, 7)
	if _, err := io.ReadFull(br, binary); err != nil {
		t.Fatalf("read binary echo: %v", err)
	}
	if !bytes.Equal(binary, []byte{0x16, 0x03, 0x01, 0x00, 0x02, 0xAA, 0xBB}) {
		t.Errorf("binary echo = %v", binary)
	}
}

func TestProxyRefusesLoops(t *testing.T) {
	_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	for _, authority := range []string{"127.0.0.1:8803", "localhost:8803", "[::1]:8803", "0.0.0.0:8803", "[::]:8803"} {
		_, code, _ := dialConnect(t, relayAddr, authority)
		if code != http.StatusForbidden {
			t.Errorf("CONNECT %s status = %d, want 403", authority, code)
		}
	}
}

func TestProxyRefusesLoopOnServingListener(t *testing.T) {
	ca := mustCA(t, filepathJoin(t.TempDir(), "ca"))
	s, err := New(Config{Port: 8803, HubURL: "http://127.0.0.1:1", CA: ca, DrainTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("relay did not stop")
		}
	})
	actualPort := ln.Addr().(*net.TCPAddr).Port
	_, code, _ := dialConnect(t, ln.Addr().String(), fmt.Sprintf("127.0.0.1:%d", actualPort))
	if code != http.StatusForbidden {
		t.Errorf("CONNECT to serving listener status = %d, want 403", code)
	}
}

func TestProxyPlainFormReturns405(t *testing.T) {
	_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	for _, raw := range []string{
		"GET http://example.com/foo HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"POST https://example.com/v1/messages HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\n\r\n",
	} {
		var dialer net.Dialer
		conn, err := dialer.DialContext(context.Background(), "tcp", relayAddr)
		if err != nil {
			t.Fatalf("dial relay: %v", err)
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(conn, raw); err != nil {
			_ = conn.Close()
			t.Fatalf("write: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		if err != nil {
			_ = conn.Close()
			t.Fatalf("read response: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		_ = conn.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("plain proxy form status = %d, want 405", resp.StatusCode)
		}
	}
}

func TestProxyConnectMalformedTarget(t *testing.T) {
	_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	for _, authority := range []string{"api.anthropic.com", "api.anthropic.com:0", "api.anthropic.com:99999", "api.anthropic.com:notaport", "user@api.anthropic.com:443"} {
		_, code, _ := dialConnect(t, relayAddr, authority)
		if code != http.StatusBadRequest {
			t.Errorf("CONNECT %q status = %d, want 400", authority, code)
		}
	}
}

func TestProxyALPNIsHTTP11Only(t *testing.T) {
	_, relaySrv, ca := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	_, _, state := openMITM(t, relayAddr, ca, []string{"h2", "http/1.1"})
	if state.NegotiatedProtocol != "http/1.1" {
		t.Errorf("ALPN = %q, want http/1.1", state.NegotiatedProtocol)
	}
	if len(state.PeerCertificates) == 0 {
		t.Fatal("no peer certificate")
	}
	leaf := state.PeerCertificates[0]
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != PermittedCAHost {
		t.Errorf("leaf DNS names = %v", leaf.DNSNames)
	}
	if len(leaf.IPAddresses) != 0 {
		t.Errorf("leaf has IP SANs: %v", leaf.IPAddresses)
	}
}

func TestProxyWebSocketUpgradePassThrough(t *testing.T) {
	var sawUpgrade atomic.Bool
	var sawConnectionUpgrade atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			sawUpgrade.Store(true)
		}
		for _, v := range r.Header.Values("Connection") {
			if strings.Contains(strings.ToLower(v), "upgrade") {
				sawConnectionUpgrade.Store(true)
			}
		}
		if r.URL.Path != "/ws" {
			http.NotFound(w, r)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("upstream cannot hijack")
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Errorf("upstream hijack: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		buf := make([]byte, 4)
		if _, err := io.ReadFull(rw, buf); err != nil {
			return
		}
		_, _ = conn.Write([]byte("pong"))
	}))
	t.Cleanup(upstream.Close)
	_, relaySrv, ca := newProxyRelay(t, "http://127.0.0.1:1", upstream.URL, io.Discard, nil)
	tlsConn, br, _ := openMITM(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca, []string{"http/1.1"})
	if _, err := io.WriteString(tlsConn, "GET /ws HTTP/1.1\r\nHost: api.anthropic.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		t.Fatalf("upgrade status = %q, %v; want 101", statusLine, err)
	}
	for {
		line, readErr := br.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read upgrade headers: %v", readErr)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	if _, err := tlsConn.Write([]byte("ping")); err != nil {
		t.Fatalf("write websocket payload: %v", err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(br, reply); err != nil {
		t.Fatalf("read websocket reply: %v", err)
	}
	if string(reply) != "pong" {
		t.Errorf("websocket reply = %q, want pong", reply)
	}
	if !sawUpgrade.Load() || !sawConnectionUpgrade.Load() {
		t.Errorf("upstream did not receive Upgrade/Connection headers (upgrade=%v connection=%v)", sawUpgrade.Load(), sawConnectionUpgrade.Load())
	}
}

func TestProxyTLSHandshakeTimeoutAndHeaderLimit(t *testing.T) {
	t.Run("TLS handshake timeout", func(t *testing.T) {
		_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, func(cfg *Config) {
			cfg.TLSHandshakeTimeout = 100 * time.Millisecond
		})
		conn, code, _ := dialConnect(t, strings.TrimPrefix(relaySrv.URL, "http://"), "api.anthropic.com:443")
		if code != http.StatusOK {
			t.Fatalf("CONNECT status = %d", code)
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		start := time.Now()
		buf := make([]byte, 1)
		_, err := conn.Read(buf)
		if err == nil {
			t.Fatal("expected the connection to close after the TLS handshake timeout")
		}
		if time.Since(start) > 1500*time.Millisecond {
			t.Errorf("server waited %v, want the configured 100ms handshake timeout", time.Since(start))
		}
	})

	t.Run("oversized MITM request headers", func(t *testing.T) {
		_, relaySrv, ca := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
		tlsConn, br, _ := openMITM(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca, []string{"http/1.1"})
		huge := strings.Repeat("a", maxHeaderBytes+16*1024)
		if _, err := io.WriteString(tlsConn, "GET /v1/models HTTP/1.1\r\nHost: api.anthropic.com\r\nX-Big: "+huge+"\r\n\r\n"); err != nil {
			t.Fatalf("write huge request: %v", err)
		}
		_ = tlsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatalf("read oversized response: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge && resp.StatusCode != http.StatusBadRequest {
			t.Errorf("oversized headers status = %d, want 431", resp.StatusCode)
		}
	})
}

func TestProxyLoggingRules(t *testing.T) {
	const (
		token       = "test-token-should-not-appear"
		bodyMarker  = "body-marker-should-not-appear"
		queryMarker = "query-marker-should-not-appear"
	)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	var log syncBuffer
	_, relaySrv, ca := newProxyRelay(t, up.URL, up.URL, &log, nil)
	client := proxyHTTPClient(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://api.anthropic.com/v1/messages?marker="+queryMarker,
		strings.NewReader(`{"marker":"`+bodyMarker+`"}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("x-api-key", "key-should-not-appear")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if !waitForLog(t, &log, "POST /v1/messages hub 200", 2*time.Second) {
		t.Errorf("log = %q, want inner request line", log.String())
	}
	if !waitForLog(t, &log, "CONNECT api.anthropic.com:443 mitm 200", 2*time.Second) {
		t.Errorf("log = %q, want CONNECT line", log.String())
	}
	logged := log.String()
	for _, secret := range []string{token, bodyMarker, queryMarker, "key-should-not-appear"} {
		if strings.Contains(logged, secret) {
			t.Errorf("log leaked request content %q:\n%s", secret, logged)
		}
	}
}

func TestProxyLogsCleanOnErrorPaths(t *testing.T) {
	const (
		token       = "test-token-should-not-appear"
		bodyMarker  = "body-marker-should-not-appear"
		queryMarker = "query-marker-should-not-appear"
	)
	var log syncBuffer
	_, relaySrv, ca := newProxyRelay(t, closedURL(t), closedURL(t), &log, nil)
	client := proxyHTTPClient(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.anthropic.com/v1/messages?marker="+queryMarker,
		strings.NewReader(`{"marker":"`+bodyMarker+`"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if !waitForLog(t, &log, "POST /v1/messages direct 502", 2*time.Second) {
		t.Errorf("log = %q, want the failing request line", log.String())
	}
	logged := log.String()
	for _, secret := range []string{token, bodyMarker, queryMarker} {
		if strings.Contains(logged, secret) {
			t.Errorf("log leaked request content %q:\n%s", secret, logged)
		}
	}
}

func TestProbeCONNECT(t *testing.T) {
	ca := mustCA(t, filepathJoin(t.TempDir(), "ca"))
	s, err := New(Config{Port: 8803, HubURL: "http://127.0.0.1:1", CA: ca, DrainTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("relay did not stop")
		}
	})
	addr := ln.Addr().String()
	if err := ProbeCONNECT(context.Background(), addr, ca); err != nil {
		t.Fatalf("ProbeCONNECT healthy relay: %v", err)
	}
	// A different CA must not verify the relay's leaf.
	other := mustCA(t, filepathJoin(t.TempDir(), "other-ca"))
	if err := ProbeCONNECT(context.Background(), addr, other); err == nil {
		t.Error("ProbeCONNECT accepted a relay leaf signed by a different CA")
	}
	// A closed port fails.
	closed := closedURL(t)
	if err := ProbeCONNECT(context.Background(), strings.TrimPrefix(closed, "http://"), ca); err == nil {
		t.Error("ProbeCONNECT succeeded against a closed port")
	}
}

func TestProxyHonorsNoEnvironmentProxy(t *testing.T) {
	// A poisoned HTTPS_PROXY in the environment must not divert the relay's
	// upstream requests.
	poison := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "env proxy used", http.StatusBadGateway)
	}))
	t.Cleanup(poison.Close)
	t.Setenv("HTTPS_PROXY", poison.URL)
	t.Setenv("HTTP_PROXY", poison.URL)
	t.Setenv("ALL_PROXY", poison.URL)

	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "direct-not-env-proxy")
	})
	_, relaySrv, ca := newProxyRelay(t, up.URL, up.URL, io.Discard, nil)
	client := proxyHTTPClient(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(`{}`))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(data) != "direct-not-env-proxy" {
		t.Errorf("response = %q, want the upstream body (env proxy was used)", data)
	}
}

func TestProxyDrainCutsTunnel(t *testing.T) {
	var lc net.ListenConfig
	echoLn, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = echoLn.Close() })
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	const drain = 150 * time.Millisecond
	ca := mustCA(t, filepathJoin(t.TempDir(), "ca"))
	var log syncBuffer
	s, err := New(Config{Port: 8803, HubURL: "http://127.0.0.1:1", CA: ca, Log: &log, DrainTimeout: drain})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var relayLC net.ListenConfig
	ln, err := relayLC.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	conn, code, _ := dialConnect(t, ln.Addr().String(), echoLn.Addr().String())
	if code != http.StatusOK {
		t.Fatalf("CONNECT status = %d", code)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after draining")
	}
	if elapsed := time.Since(start); elapsed < drain {
		t.Errorf("Serve returned after %v, want at least drain limit %v", elapsed, drain)
	}
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err == nil {
		t.Error("tunnel connection stayed open after drain timeout")
	}
	if !strings.Contains(log.String(), "tunnels closed 1") {
		t.Errorf("log = %q, want tunnels closed 1", log.String())
	}
}

func TestProxyDrainCutsMITMStreamAndUpgrade(t *testing.T) {
	t.Run("event stream", func(t *testing.T) {
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseStream := func() { releaseOnce.Do(func() { close(release) }) }
		hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: first\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			<-release
		})
		t.Cleanup(releaseStream)

		const drain = 150 * time.Millisecond
		ca := mustCA(t, filepathJoin(t.TempDir(), "ca"))
		var log syncBuffer
		s, err := New(Config{Port: 8803, HubURL: hub.URL, CA: ca, Log: &log, DrainTimeout: drain})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var lc net.ListenConfig
		ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.Serve(ctx, ln) }()
		client := proxyHTTPClient(t, ln.Addr().String(), ca)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(`{}`))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST through proxy: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		first := make([]byte, len("data: first\n\n"))
		if _, err := io.ReadFull(resp.Body, first); err != nil {
			t.Fatalf("read first chunk: %v", err)
		}
		start := time.Now()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not return after drain timeout")
		}
		if elapsed := time.Since(start); elapsed < drain {
			t.Errorf("Serve returned after %v, want at least %v", elapsed, drain)
		}
		_, readErr := io.Copy(io.Discard, resp.Body)
		if readErr == nil {
			t.Error("MITM event stream ended cleanly instead of being cut")
		}
		if !strings.Contains(log.String(), "model calls cut 1") {
			t.Errorf("log = %q, want model calls cut 1", log.String())
		}
	})

	t.Run("upgraded connection", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("upstream cannot hijack")
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
			_, _ = io.Copy(io.Discard, conn)
		}))
		t.Cleanup(upstream.Close)

		const drain = 150 * time.Millisecond
		ca := mustCA(t, filepathJoin(t.TempDir(), "ca"))
		var log syncBuffer
		s, err := New(Config{Port: 8803, HubURL: "http://127.0.0.1:1", CA: ca, Log: &log, DrainTimeout: drain})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		directURL, _ := url.Parse(upstream.URL)
		s.directURL = directURL
		if err := guardTestDirectUpstream(s); err != nil {
			t.Fatal(err)
		}
		var lc net.ListenConfig
		ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.Serve(ctx, ln) }()
		tlsConn, br, _ := openMITM(t, ln.Addr().String(), ca, []string{"http/1.1"})
		_ = tlsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(tlsConn, "GET /ws HTTP/1.1\r\nHost: api.anthropic.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
			t.Fatalf("write upgrade: %v", err)
		}
		line, err := br.ReadString('\n')
		if err != nil || !strings.Contains(line, "101") {
			t.Fatalf("upgrade status = %q, %v", line, err)
		}
		for {
			h, readErr := br.ReadString('\n')
			if readErr != nil {
				t.Fatalf("headers: %v", readErr)
			}
			if h == "\r\n" || h == "\n" {
				break
			}
		}
		start := time.Now()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not return after drain timeout")
		}
		if elapsed := time.Since(start); elapsed < drain {
			t.Errorf("Serve returned after %v, want at least %v", elapsed, drain)
		}
		buf := make([]byte, 1)
		if _, err := br.Read(buf); err == nil {
			t.Error("upgraded connection stayed open after drain timeout")
		}
		if !strings.Contains(log.String(), "upgrades closed 1") {
			t.Errorf("log = %q, want upgrades closed 1", log.String())
		}
	})
}

// Sanity check the test helper's root pool works with the generated cert.
func TestProxyLeafVerifiesWithStandardPool(t *testing.T) {
	ca := mustCA(t, filepathJoin(t.TempDir(), "ca"))
	leaf, err := ca.LeafAt(PermittedCAHost, time.Now())
	if err != nil {
		t.Fatalf("LeafAt: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM())
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: PermittedCAHost}); err != nil {
		t.Fatalf("leaf verification: %v", err)
	}
}

var _ = errors.Is
