package relay

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newDrainRelay builds a relay test server whose direct fallback is a local
// fake, so a failed hub can never reach Anthropic.
func newDrainRelay(t *testing.T, hubURL string, logOut io.Writer, drain time.Duration) *Server {
	t.Helper()
	if logOut == nil {
		logOut = io.Discard
	}
	s, err := New(Config{
		Port:          8803,
		HubURL:        hubURL,
		Log:           logOut,
		ProbeInterval: time.Hour,
		DrainTimeout:  drain,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	direct := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusBadGateway, "test direct upstream")
	})
	directURL, err := url.Parse(direct.URL)
	if err != nil {
		t.Fatalf("parse direct URL: %v", err)
	}
	s.directURL = directURL
	if err := guardTestDirectUpstream(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// closeNotifyListener signals closed when Close is called, so a test can tell
// that shutdown has closed the listener before doing anything else.
type closeNotifyListener struct {
	net.Listener
	once   sync.Once
	closed chan struct{}
}

func newCloseNotifyListener(ln net.Listener) *closeNotifyListener {
	return &closeNotifyListener{Listener: ln, closed: make(chan struct{})}
}

func (l *closeNotifyListener) Close() error {
	err := l.Listener.Close()
	l.once.Do(func() { close(l.closed) })
	return err
}

// newSlowSSEHub starts a fake hub that sends first, signals started, waits for
// release, then sends last. The release function is idempotent and is also
// registered as a cleanup so a failed test cannot leave the handler blocked.
func newSlowSSEHub(t *testing.T, first, last string) (hub *httptest.Server, started <-chan struct{}, release func()) {
	t.Helper()
	startedCh := make(chan struct{})
	var startOnce sync.Once
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(releaseCh) }) }

	hub = newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/anthropic/v1/messages":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, first)
			if flusher != nil {
				flusher.Flush()
			}
			startOnce.Do(func() { close(startedCh) })
			<-releaseCh
			_, _ = io.WriteString(w, last)
			if flusher != nil {
				flusher.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	})
	t.Cleanup(release)
	return hub, startedCh, release
}

func TestDrainTimeoutConstants(t *testing.T) {
	if DefaultDrainTimeout != 60*time.Second {
		t.Errorf("DefaultDrainTimeout = %v, want 60s", DefaultDrainTimeout)
	}
}

func TestDrainTimeoutConfigAndEnv(t *testing.T) {
	hub := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	t.Setenv(DrainTimeoutEnv, "")
	s, err := New(Config{Port: 8803, HubURL: hub.URL})
	if err != nil {
		t.Fatalf("New (default): %v", err)
	}
	if s.drainTimeout != DefaultDrainTimeout {
		t.Errorf("default drainTimeout = %v, want %v", s.drainTimeout, DefaultDrainTimeout)
	}

	t.Setenv(DrainTimeoutEnv, "2m")
	s, err = New(Config{Port: 8803, HubURL: hub.URL})
	if err != nil {
		t.Fatalf("New (env): %v", err)
	}
	if s.drainTimeout != 2*time.Minute {
		t.Errorf("env drainTimeout = %v, want 2m", s.drainTimeout)
	}

	for _, raw := range []string{"not-a-duration", "0s", "-5s"} {
		t.Setenv(DrainTimeoutEnv, raw)
		s, err = New(Config{Port: 8803, HubURL: hub.URL})
		if err != nil {
			t.Fatalf("New (invalid env %q): %v", raw, err)
		}
		if s.drainTimeout != DefaultDrainTimeout {
			t.Errorf("invalid env %q drainTimeout = %v, want %v", raw, s.drainTimeout, DefaultDrainTimeout)
		}
	}

	t.Setenv(DrainTimeoutEnv, "2m")
	s, err = New(Config{Port: 8803, HubURL: hub.URL, DrainTimeout: 250 * time.Millisecond})
	if err != nil {
		t.Fatalf("New (config): %v", err)
	}
	if s.drainTimeout != 250*time.Millisecond {
		t.Errorf("config drainTimeout = %v, want 250ms", s.drainTimeout)
	}
}

// TestServeDrainsInFlightStream checks that a streaming request in flight when
// shutdown starts completes intact and that Serve waits for it.
func TestServeDrainsInFlightStream(t *testing.T) {
	const first = "event: message_start\ndata: {\"n\":1}\n\n"
	const last = "event: message_stop\ndata: {}\n\n"
	hub, started, release := newSlowSSEHub(t, first, last)
	s := newDrainRelay(t, hub.URL, io.Discard, 5*time.Second)

	var lc net.ListenConfig
	rawLn, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln := newCloseNotifyListener(rawLn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableCompression: true}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+rawLn.Addr().String()+"/anthropic/v1/messages?beta=true", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relay status = %d, want 200", resp.StatusCode)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not start the stream")
	}
	gotFirst := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, gotFirst); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}
	if string(gotFirst) != first {
		t.Fatalf("first chunk = %q, want %q", gotFirst, first)
	}

	// Register the closure of ctx: shutdown must close the listener promptly.
	cancel()
	select {
	case <-ln.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not close the listener when shutdown started")
	}

	// Serve must not return while the stream is still in flight.
	select {
	case err := <-done:
		t.Fatalf("Serve returned before the in-flight stream finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	release()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("stream did not complete intact: %v", err)
	}
	if string(rest) != last {
		t.Fatalf("rest of stream = %q, want %q", rest, last)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after the stream finished")
	}
}

// TestServeShutdownDoesNotAcceptNewConnections simulates systemd socket
// activation: two listeners share one listening socket. During the drain the
// relay's copy is closed, the socket stays open in the "systemd" copy, and a
// new connection waits there unaccepted until the next process accepts it.
func TestServeShutdownDoesNotAcceptNewConnections(t *testing.T) {
	const first = "event: message_start\ndata: {}\n\n"
	const last = "event: message_stop\ndata: {}\n\n"
	hub, started, release := newSlowSSEHub(t, first, last)
	s := newDrainRelay(t, hub.URL, io.Discard, 5*time.Second)

	var lc net.ListenConfig
	rawLn, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := rawLn.Addr().String()
	tcpLn, ok := rawLn.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener is %T, want *net.TCPListener", rawLn)
	}

	// systemd holds one file descriptor for the listening socket; the service
	// receives an independent duplicate. Closing the service's duplicate does
	// not close the listening socket.
	dup1, err := tcpLn.File()
	if err != nil {
		t.Fatalf("duplicate listener 1: %v", err)
	}
	systemdLn, err := net.FileListener(dup1)
	_ = dup1.Close()
	if err != nil {
		t.Fatalf("systemd listener: %v", err)
	}
	defer func() { _ = systemdLn.Close() }()
	dup2, err := tcpLn.File()
	if err != nil {
		t.Fatalf("duplicate listener 2: %v", err)
	}
	relayBaseLn, err := net.FileListener(dup2)
	_ = dup2.Close()
	if err != nil {
		t.Fatalf("relay listener: %v", err)
	}
	_ = rawLn.Close()

	ln := newCloseNotifyListener(relayBaseLn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableCompression: true}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+addr+"/anthropic/v1/messages", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request through relay: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not start the stream")
	}
	firstBuf := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, firstBuf); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}

	cancel()
	select {
	case <-ln.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not close the listener when shutdown started")
	}

	// A connection made after shutdown started must not be accepted by the
	// draining process. The systemd copy still holds the listening socket, so
	// the TCP connect succeeds and the request sits queued; no response comes
	// back from the draining relay.
	var dialer net.Dialer
	queuedConn, err := dialer.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial during drain: %v", err)
	}
	defer func() { _ = queuedConn.Close() }()
	if _, err := io.WriteString(queuedConn,
		"GET /anthropic/api/hello HTTP/1.1\r\nHost: relay.test\r\n\r\n"); err != nil {
		t.Fatalf("write queued request: %v", err)
	}
	if err := queuedConn.SetReadDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 1)
	if n, readErr := queuedConn.Read(buf); readErr == nil || n != 0 {
		t.Fatalf("draining relay answered a new connection (n=%d, err=%v)", n, readErr)
	} else {
		var netErr net.Error
		if !errors.As(readErr, &netErr) || !netErr.Timeout() {
			t.Fatalf("read from queued connection = %v, want a timeout", readErr)
		}
	}

	// Simulate the next service process accepting the queued connection.
	systemdTCP, ok := systemdLn.(*net.TCPListener)
	if !ok {
		t.Fatalf("systemd listener is %T, want *net.TCPListener", systemdLn)
	}
	if err := systemdTCP.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set accept deadline: %v", err)
	}
	nextConn, err := systemdLn.Accept()
	if err != nil {
		t.Fatalf("next process accept: %v", err)
	}
	defer func() { _ = nextConn.Close() }()

	queuedReader := bufio.NewReader(nextConn)
	requestLine, err := queuedReader.ReadString('\n')
	if err != nil {
		t.Fatalf("read queued request line: %v", err)
	}
	if !strings.HasPrefix(requestLine, "GET /anthropic/api/hello HTTP/1.1") {
		t.Fatalf("queued request line = %q", requestLine)
	}
	for {
		headerLine, headerErr := queuedReader.ReadString('\n')
		if headerErr != nil {
			t.Fatalf("read queued request headers: %v", headerErr)
		}
		if headerLine == "\r\n" {
			break
		}
	}
	if _, err := io.WriteString(nextConn,
		"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"); err != nil {
		t.Fatalf("write next-process response: %v", err)
	}
	_ = nextConn.Close()

	if err := queuedConn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("reset read deadline: %v", err)
	}
	nextResp, err := http.ReadResponse(bufio.NewReader(queuedConn), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read response from next process: %v", err)
	}
	nextBody, err := io.ReadAll(nextResp.Body)
	_ = nextResp.Body.Close()
	if err != nil || string(nextBody) != "ok" {
		t.Fatalf("next-process response = (%q, %v), want ok", nextBody, err)
	}

	// The in-flight stream still completes intact.
	release()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("in-flight stream did not complete intact: %v", err)
	}
	if string(rest) != last {
		t.Fatalf("rest of stream = %q, want %q", rest, last)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after the stream finished")
	}
}

// TestServeDrainTimeoutCutsStreamsAndLogsCount checks that the drain limit cuts
// never-ending streams and logs how many were cut.
func TestServeDrainTimeoutCutsStreamsAndLogsCount(t *testing.T) {
	const drain = 150 * time.Millisecond
	stopUpstream := make(chan struct{})
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(stopUpstream) }) }

	var startedCount atomic.Int32
	bothStarted := make(chan struct{})
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/anthropic/v1/messages":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if flusher != nil {
				flusher.Flush()
			}
			if startedCount.Add(1) == 2 {
				close(bothStarted)
			}
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-stopUpstream:
					return
				case <-ticker.C:
					if _, err := io.WriteString(w, "data: {}\n\n"); err != nil {
						return
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		default:
			http.NotFound(w, r)
		}
	})
	t.Cleanup(stop)

	var logBuf syncBuffer
	s := newDrainRelay(t, hub.URL, &logBuf, drain)

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableCompression: true}}
	readDone := make(chan error, 2)
	for i := 0; i < 2; i++ {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
			"http://"+addr+"/anthropic/v1/messages", strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("build request %d: %v", i, err)
		}
		resp, err := client.Do(req) //nolint:bodyclose // the body is closed by the reader goroutine below.
		if err != nil {
			t.Fatalf("request %d through relay: %v", i, err)
		}
		go func(body io.ReadCloser) {
			_, readErr := io.Copy(io.Discard, body)
			_ = body.Close()
			readDone <- readErr
		}(resp.Body)
	}

	select {
	case <-bothStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream streams did not start")
	}

	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not finish after the drain limit")
	}
	if elapsed := time.Since(start); elapsed < drain {
		t.Errorf("Serve returned after %v, want at least the drain limit %v", elapsed, drain)
	}

	// Both never-ending streams were cut, not ended cleanly.
	for i := 0; i < 2; i++ {
		select {
		case err := <-readDone:
			if err == nil {
				t.Errorf("stream %d ended cleanly, want it cut", i)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("stream %d reader did not return", i)
		}
	}

	logText := logBuf.String()
	if !strings.Contains(logText, "model calls cut 2") {
		t.Errorf("shutdown log does not report two cut model calls:\n%s", logText)
	}
}
