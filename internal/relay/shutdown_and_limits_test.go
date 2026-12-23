package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// startTestRelay starts s.Serve on a loopback listener and stops it at cleanup.
func startTestRelay(t *testing.T, s *Server) (net.Listener, context.CancelFunc, <-chan error) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(ctx, ln)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			_ = err
		case <-time.After(5 * time.Second):
			t.Error("relay Serve did not stop")
		}
	})
	return ln, cancel, done
}

// newEchoListener starts a loopback TCP server that echoes bytes.
func newEchoListener(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln
}

func newTestRelayServer(t *testing.T, logOut io.Writer, hubURL, directURL string, mutate func(*Config)) (*Server, *CA) {
	t.Helper()
	ca := mustCA(t, filepathJoin(t.TempDir(), "ca"))
	cfg := Config{
		Port:          8803,
		HubURL:        hubURL,
		Log:           logOut,
		CA:            ca,
		ProbeInterval: time.Hour,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if directURL == "" {
		directURL = closedURL(t)
	}
	u, err := url.Parse(directURL)
	if err != nil {
		t.Fatalf("parse direct URL: %v", err)
	}
	s.directURL = u
	if err := guardTestDirectUpstream(s); err != nil {
		t.Fatal(err)
	}
	return s, ca
}

func TestShutdownClosesEventStreamAndTunnelWithinGrace(t *testing.T) {
	streamStarted := make(chan struct{})
	var startOnce sync.Once
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(release) }) }
	direct := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}
		startOnce.Do(func() { close(streamStarted) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	t.Cleanup(releaseStream)
	hub := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	var logBuf syncBuffer
	// Default 60s drain and 2s grace: the test proves the grace closes the
	// stream and tunnel and Serve returns well before the drain limit.
	s, ca := newTestRelayServer(t, &logBuf, hub.URL, direct.URL, nil)
	ln, cancel, done := startTestRelay(t, s)

	tlsConn, br, _ := openMITM(t, ln.Addr().String(), ca, []string{"http/1.1"})
	if _, err := io.WriteString(tlsConn, "GET /v1/code/sessions/s1/worker/events/stream HTTP/1.1\r\nHost: api.anthropic.com\r\n\r\n"); err != nil {
		t.Fatalf("write event stream request: %v", err)
	}
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		t.Fatalf("event stream status = %q, %v; want 200", statusLine, err)
	}
	for {
		line, readErr := br.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read event stream headers: %v", readErr)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	select {
	case <-streamStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("event stream did not start")
	}

	echoLn := newEchoListener(t)
	tunnelConn, code, _ := dialConnect(t, ln.Addr().String(), echoLn.Addr().String())
	if code != http.StatusOK {
		t.Fatalf("tunnel CONNECT status = %d, want 200", code)
	}
	// Let handleTunnel register the tunnel after writing its 200 reply.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Serve did not return promptly after cancel")
	}
	if elapsed := time.Since(start); elapsed > 3500*time.Millisecond {
		t.Errorf("Serve returned after %v, want within about 3s", elapsed)
	}

	_ = tunnelConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := tunnelConn.Read(buf); err == nil {
		t.Error("idle tunnel stayed open after shutdown")
	}
	_ = tlsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.Read(buf); err == nil {
		t.Error("event stream stayed open after shutdown")
	}

	logText := logBuf.String()
	for _, want := range []string{"tunnels closed 1", "event streams closed 1", "model calls completed 0", "model calls cut 0"} {
		if !strings.Contains(logText, want) {
			t.Errorf("shutdown log missing %q:\n%s", want, logText)
		}
	}
	if strings.Contains(logText, echoLn.Addr().String()) {
		t.Errorf("shutdown log leaked the tunnel host: %s", logText)
	}
}

func TestShutdownWaitsForModelCallToFinish(t *testing.T) {
	const first = "event: message_start\ndata: {}\n\n"
	const last = "event: message_stop\ndata: {}\n\n"
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(release) }) }
	started := make(chan struct{})
	var startOnce sync.Once
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/anthropic/v1/messages" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, first)
		if flusher != nil {
			flusher.Flush()
		}
		startOnce.Do(func() { close(started) })
		<-release
		_, _ = io.WriteString(w, last)
		if flusher != nil {
			flusher.Flush()
		}
	})
	t.Cleanup(releaseStream)
	direct := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusBadGateway, "unexpected direct")
	})
	var logBuf syncBuffer
	s, ca := newTestRelayServer(t, &logBuf, hub.URL, direct.URL, func(cfg *Config) {
		cfg.DrainTimeout = 5 * time.Second
	})
	ln, cancel, done := startTestRelay(t, s)
	client := proxyHTTPClient(t, ln.Addr().String(), ca)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	firstBuf := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, firstBuf); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("hub model call did not start")
	}

	cancel()
	select {
	case err := <-done:
		t.Fatalf("Serve returned before the model call finished: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	releaseStream()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read stream rest: %v", err)
	}
	if string(rest) != last {
		t.Fatalf("stream rest = %q, want %q", rest, last)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after the model call completed")
	}
	logText := logBuf.String()
	for _, want := range []string{"model calls completed 1", "model calls cut 0"} {
		if !strings.Contains(logText, want) {
			t.Errorf("shutdown log missing %q:\n%s", want, logText)
		}
	}
}

func TestShutdownLogsAllCounts(t *testing.T) {
	releaseModel := make(chan struct{})
	var modelReleaseOnce sync.Once
	releaseModelStream := func() { modelReleaseOnce.Do(func() { close(releaseModel) }) }
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: first\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-releaseModel
		_, _ = io.WriteString(w, "data: last\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	})
	t.Cleanup(releaseModelStream)

	direct := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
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
			_, _ = io.Copy(io.Discard, conn)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	})

	var logBuf syncBuffer
	s, ca := newTestRelayServer(t, &logBuf, hub.URL, direct.URL, func(cfg *Config) {
		cfg.DrainTimeout = 5 * time.Second
		cfg.ShutdownGrace = 150 * time.Millisecond
	})
	ln, cancel, done := startTestRelay(t, s)

	// 1. GET event stream.
	streamConn, streamBr, _ := openMITM(t, ln.Addr().String(), ca, []string{"http/1.1"})
	if _, err := io.WriteString(streamConn, "GET /v1/code/sessions/s/worker/events/stream HTTP/1.1\r\nHost: api.anthropic.com\r\n\r\n"); err != nil {
		t.Fatalf("write stream: %v", err)
	}
	if line, err := streamBr.ReadString('\n'); err != nil || !strings.Contains(line, "200") {
		t.Fatalf("stream status = %q, %v", line, err)
	}
	for {
		line, err := streamBr.ReadString('\n')
		if err != nil {
			t.Fatalf("stream headers: %v", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	// 2. Upgraded connection on its own decrypted connection.
	upgradeConn, upgradeBr, _ := openMITM(t, ln.Addr().String(), ca, []string{"http/1.1"})
	if _, err := io.WriteString(upgradeConn, "GET /ws HTTP/1.1\r\nHost: api.anthropic.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	if line, err := upgradeBr.ReadString('\n'); err != nil || !strings.Contains(line, "101") {
		t.Fatalf("upgrade status = %q, %v", line, err)
	}
	for {
		line, err := upgradeBr.ReadString('\n')
		if err != nil {
			t.Fatalf("upgrade headers: %v", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	// 3. Blind tunnel.
	echoLn := newEchoListener(t)
	tunnelConn, code, _ := dialConnect(t, ln.Addr().String(), echoLn.Addr().String())
	if code != http.StatusOK {
		t.Fatalf("tunnel status = %d", code)
	}
	_ = tunnelConn

	// 4. In-flight model call.
	client := proxyHTTPClient(t, ln.Addr().String(), ca)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build model call: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	first := make([]byte, len("data: first\n\n"))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read model first chunk: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	cancel()
	// Let the model call complete during the grace period.
	releaseModelStream()
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return")
	}
	logText := logBuf.String()
	for _, want := range []string{
		"tunnels closed 1",
		"upgrades closed 1",
		"event streams closed 1",
		"model calls completed 1",
		"model calls cut 0",
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("shutdown log missing %q:\n%s", want, logText)
		}
	}
}

func TestProxyTunnelConcurrencyCapReturns503(t *testing.T) {
	t.Run("tunnels", func(t *testing.T) {
		echoLn := newEchoListener(t)
		s, _ := newTestRelayServer(t, io.Discard, "http://127.0.0.1:1", "", func(cfg *Config) {
			cfg.MaxConcurrentConnections = 1
		})
		ln, _, _ := startTestRelay(t, s)
		_, code, _ := dialConnect(t, ln.Addr().String(), echoLn.Addr().String())
		if code != http.StatusOK {
			t.Fatalf("first tunnel status = %d, want 200", code)
		}
		_, code, _ = dialConnect(t, ln.Addr().String(), echoLn.Addr().String())
		if code != http.StatusServiceUnavailable {
			t.Errorf("CONNECT above the cap status = %d, want 503", code)
		}
	})

	t.Run("decrypted connection counts", func(t *testing.T) {
		s, ca := newTestRelayServer(t, io.Discard, "http://127.0.0.1:1", "", func(cfg *Config) {
			cfg.MaxConcurrentConnections = 1
		})
		ln, _, _ := startTestRelay(t, s)
		tlsConn, _, _ := openMITM(t, ln.Addr().String(), ca, []string{"http/1.1"})
		_, code, _ := dialConnect(t, ln.Addr().String(), "api.anthropic.com:443")
		if code != http.StatusServiceUnavailable {
			t.Errorf("CONNECT above the decrypted-connection cap status = %d, want 503", code)
		}
		_ = tlsConn
	})
}

func TestProxyTunnelIdleTimeout(t *testing.T) {
	const idle = 150 * time.Millisecond
	t.Run("idle tunnel closes", func(t *testing.T) {
		echoLn := newEchoListener(t)
		s, _ := newTestRelayServer(t, io.Discard, "http://127.0.0.1:1", "", func(cfg *Config) {
			cfg.TunnelIdleTimeout = idle
		})
		ln, _, _ := startTestRelay(t, s)
		conn, code, _ := dialConnect(t, ln.Addr().String(), echoLn.Addr().String())
		if code != http.StatusOK {
			t.Fatalf("CONNECT status = %d", code)
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 1)
		start := time.Now()
		if _, err := conn.Read(buf); err == nil {
			t.Fatal("idle tunnel stayed open")
		}
		if elapsed := time.Since(start); elapsed < idle/2 {
			t.Errorf("idle tunnel closed after %v, want around %v", elapsed, idle)
		}
	})

	t.Run("active tunnel stays open", func(t *testing.T) {
		echoLn := newEchoListener(t)
		s, _ := newTestRelayServer(t, io.Discard, "http://127.0.0.1:1", "", func(cfg *Config) {
			cfg.TunnelIdleTimeout = idle
		})
		ln, _, _ := startTestRelay(t, s)
		conn, code, br := dialConnect(t, ln.Addr().String(), echoLn.Addr().String())
		if code != http.StatusOK {
			t.Fatalf("CONNECT status = %d", code)
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		payload := []byte("ping")
		reply := make([]byte, len(payload))
		for i := 0; i < 10; i++ {
			if _, err := conn.Write(payload); err != nil {
				t.Fatalf("write ping %d: %v", i, err)
			}
			if _, err := io.ReadFull(br, reply); err != nil {
				t.Fatalf("read pong %d: %v", i, err)
			}
			if !bytes.Equal(reply, payload) {
				t.Fatalf("echo %d = %q", i, reply)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

func TestProxyConnectDialFailureReturns502(t *testing.T) {
	if DefaultConnectDialTimeout != 10*time.Second || dialTimeout != DefaultConnectDialTimeout {
		t.Errorf("CONNECT dial timeout = %v / %v, want 10s", DefaultConnectDialTimeout, dialTimeout)
	}
	_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	target := strings.TrimPrefix(closedURL(t), "http://")
	_, code, br := dialConnect(t, relayAddr, target)
	if code != http.StatusBadGateway && code != http.StatusGatewayTimeout {
		t.Fatalf("CONNECT to closed upstream status = %d, want 502/504", code)
	}
	_ = br
}

func TestProxyDecryptedTunnelPresentsAnthropicLeafWhateverSNI(t *testing.T) {
	for _, sni := range []string{"", "other.example", "api.anthropic.com"} {
		t.Run("sni:"+sni, func(t *testing.T) {
			_, relaySrv, ca := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
			conn, code, br := dialConnect(t, strings.TrimPrefix(relaySrv.URL, "http://"), "api.anthropic.com:443")
			if code != http.StatusOK {
				t.Fatalf("CONNECT status = %d", code)
			}
			base := conn
			if br.Buffered() > 0 {
				base = &testBufferedConn{Conn: conn, r: br}
			}
			tlsConn := tls.Client(base, &tls.Config{
				ServerName:         sni,
				InsecureSkipVerify: true, //nolint:gosec // test inspects the presented leaf against the CA.
				NextProtos:         []string{"http/1.1"},
				MinVersion:         tls.VersionTLS12,
			})
			defer func() { _ = tlsConn.Close() }()
			if err := tlsConn.HandshakeContext(context.Background()); err != nil {
				t.Fatalf("TLS handshake with SNI %q: %v", sni, err)
			}
			state := tlsConn.ConnectionState()
			if len(state.PeerCertificates) == 0 {
				t.Fatal("no peer certificate")
			}
			leaf := state.PeerCertificates[0]
			if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != PermittedCAHost {
				t.Errorf("SNI %q presented leaf DNS names %v, want [%s]", sni, leaf.DNSNames, PermittedCAHost)
			}
			if err := leaf.CheckSignatureFrom(ca.Cert()); err != nil {
				t.Errorf("SNI %q leaf is not signed by the crucible CA: %v", sni, err)
			}
		})
	}
}

func TestProxyConnectOtherHostIsBlindEvenWithAnthropicSNI(t *testing.T) {
	var lc net.ListenConfig
	echoLn, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = echoLn.Close() })
	gotCh := make(chan []byte, 1)
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				buf := make([]byte, 2048)
				n, err := conn.Read(buf)
				if n > 0 {
					select {
					case gotCh <- append([]byte(nil), buf[:n]...):
					default:
					}
					_, _ = conn.Write(buf[:n])
				}
				if err == nil {
					_, _ = io.Copy(conn, conn)
				}
			}(c)
		}
	}()

	_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	conn, code, br := dialConnect(t, relayAddr, echoLn.Addr().String())
	if code != http.StatusOK {
		t.Fatalf("CONNECT other host status = %d, want 200 (blind tunnel)", code)
	}
	base := conn
	if br.Buffered() > 0 {
		base = &testBufferedConn{Conn: conn, r: br}
	}
	tlsConn := tls.Client(base, &tls.Config{
		ServerName:         PermittedCAHost,
		InsecureSkipVerify: true, //nolint:gosec // test proves the relay forwarded the raw ClientHello.
		NextProtos:         []string{"http/1.1"},
	})
	handshakeDone := make(chan error, 1)
	go func() { handshakeDone <- tlsConn.HandshakeContext(context.Background()) }()

	var hello []byte
	select {
	case hello = <-gotCh:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream tunnel did not receive the TLS ClientHello (relay intercepted it)")
	}
	if len(hello) < 2 || hello[0] != 0x16 {
		t.Fatalf("upstream received %x, want a TLS handshake record", hello[:min(len(hello), 8)])
	}
	if !bytes.Contains(hello, []byte(PermittedCAHost)) {
		t.Errorf("upstream ClientHello did not contain SNI %s", PermittedCAHost)
	}
	_ = tlsConn.Close()
	select {
	case err := <-handshakeDone:
		_ = err
	case <-time.After(2 * time.Second):
	}
}

func TestProxyMessagesWithQueryMatchesRecordedRoute(t *testing.T) {
	gotCh := make(chan *recordedProxyRequest, 1)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotCh <- &recordedProxyRequest{
			method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery,
			host: r.Host, header: r.Header.Clone(), body: body,
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "hub")
	})
	var directHits atomic.Int32
	direct := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		writeError(w, http.StatusBadGateway, "wrong route")
	})
	_, relaySrv, ca := newProxyRelay(t, hub.URL, direct.URL, io.Discard, nil)
	client := proxyHTTPClient(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	select {
	case got := <-gotCh:
		if got.path != "/anthropic/v1/messages" || got.rawQuery != "beta=true" {
			t.Errorf("hub got path=%q query=%q, want /anthropic/v1/messages?beta=true", got.path, got.rawQuery)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not receive POST /v1/messages?beta=true")
	}
	if directHits.Load() != 0 {
		t.Errorf("direct upstream hit %d times for POST /v1/messages?beta=true", directHits.Load())
	}
}

func TestProxyLoopRefusalHasShortReason(t *testing.T) {
	_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", relayAddr)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "CONNECT 127.0.0.1:8803 HTTP/1.1\r\nHost: 127.0.0.1:8803\r\n\r\n"); err != nil {
		t.Fatalf("send CONNECT: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
	if reason := strings.TrimSpace(string(body)); !strings.Contains(strings.ToLower(reason), "loop") || len(reason) > 120 {
		t.Errorf("refusal body = %q, want a short reason mentioning the proxy loop", reason)
	}
}

func TestProbeCONNECTWithCertFile(t *testing.T) {
	caDir := filepathJoin(t.TempDir(), "ca")
	ca := mustCA(t, caDir)
	otherDir := filepathJoin(t.TempDir(), "other-ca")
	other := mustCA(t, otherDir)
	s, _ := newTestRelayServer(t, io.Discard, "http://127.0.0.1:1", "", nil)
	// newTestRelayServer created its own CA; use ca instead for the relay.
	s.ca = ca
	ln, _, _ := startTestRelay(t, s)
	if err := ProbeCONNECTWithCertFile(context.Background(), ln.Addr().String(), ca.CertPath()); err != nil {
		t.Fatalf("ProbeCONNECTWithCertFile with the relay's exact CA file: %v", err)
	}
	if err := ProbeCONNECTWithCertFile(context.Background(), ln.Addr().String(), other.CertPath()); err == nil {
		t.Error("ProbeCONNECTWithCertFile accepted a leaf signed by a different CA file")
	}
}
