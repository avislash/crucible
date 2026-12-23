package localsvc

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/relay"
)

// TestRunStartsRelay checks that the service wiring starts the relay when the
// client settings configure it.
func TestRunStartsRelay(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		case "/anthropic/api/hello":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(hub.Close)

	// Reserve a loopback port for the relay.
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close reserved listener: %v", err)
	}

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			RuntimeDir:     filepath.Join(dir, "run"),
			OutboxPath:     filepath.Join(dir, "outbox.db"),
			HubAddress:     hub.URL,
			InsecureNoAuth: true,
			Relay: RelayConfig{
				Port:   port,
				HubURL: hub.URL,
			},
			Log: io.Discard,
		})
	}()

	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/anthropic/api/hello"
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodHead, url, nil)
		if reqErr == nil {
			resp, doErr := client.Do(req)
			if doErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					break
				}
			}
			reqErr = doErr
		}
		if time.Now().After(deadline) {
			cancel()
			runErr := <-done
			t.Fatalf("relay did not answer %s: %v (service: %v)", url, reqErr, runErr)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("Run: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

// TestRunDrainsRelayStreamOnShutdown checks the shared service wiring: when the
// service context is cancelled (what the service command does on SIGTERM or
// SIGINT), the relay stops accepting new connections and lets an in-flight SSE
// stream finish before Run returns.
func TestRunDrainsRelayStreamOnShutdown(t *testing.T) {
	const first = "event: message_start\ndata: {}\n\n"
	const last = "event: message_stop\ndata: {}\n\n"
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(release) }) }

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			startedOnce.Do(func() { close(started) })
			<-release
			_, _ = io.WriteString(w, last)
			if flusher != nil {
				flusher.Flush()
			}
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(func() {
		releaseStream()
		hub.Close()
	})

	// Reserve a loopback port for the relay.
	var lc net.ListenConfig
	reserved, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := reserved.Addr().(*net.TCPAddr).Port
	if err := reserved.Close(); err != nil {
		t.Fatalf("close reserved listener: %v", err)
	}

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			RuntimeDir:     filepath.Join(dir, "run"),
			OutboxPath:     filepath.Join(dir, "outbox.db"),
			HubAddress:     hub.URL,
			InsecureNoAuth: true,
			Relay: RelayConfig{
				Port:   port,
				HubURL: hub.URL,
			},
			Log: io.Discard,
		})
	}()

	base := "http://127.0.0.1:" + strconv.Itoa(port)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableCompression: true}}

	// Wait for the relay to be serving.
	readyDeadline := time.Now().Add(5 * time.Second)
	for {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodHead, base+"/anthropic/api/hello", nil)
		if reqErr == nil {
			resp, doErr := client.Do(req)
			if doErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					break
				}
			}
			reqErr = doErr
		}
		if time.Now().After(readyDeadline) {
			cancel()
			t.Fatalf("relay did not answer %s/api/hello: %v", base, reqErr)
		}
		time.Sleep(5 * time.Millisecond)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		base+"/anthropic/v1/messages?beta=true", strings.NewReader("{}"))
	if err != nil {
		cancel()
		t.Fatalf("build stream request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("stream request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("upstream did not start the stream")
	}
	gotFirst := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, gotFirst); err != nil {
		cancel()
		t.Fatalf("read first chunk: %v", err)
	}
	if string(gotFirst) != first {
		cancel()
		t.Fatalf("first chunk = %q, want %q", gotFirst, first)
	}

	// Cancelling the service context is the shutdown path SIGTERM/SIGINT take.
	cancel()
	dialDeadline := time.Now().Add(2 * time.Second)
	dialer := net.Dialer{Timeout: 50 * time.Millisecond}
	for {
		conn, dialErr := dialer.DialContext(context.Background(), "tcp", "127.0.0.1:"+strconv.Itoa(port))
		if dialErr != nil {
			break
		}
		_ = conn.Close()
		if time.Now().After(dialDeadline) {
			releaseStream()
			t.Fatal("relay kept accepting new connections after shutdown started")
		}
		time.Sleep(5 * time.Millisecond)
	}

	releaseStream()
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
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after the stream completed")
	}
}

func TestRejectingListenerClosesConnections(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	startRejectingListener(ctx, &bg, ln)

	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		cancel()
		bg.Wait()
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	buf := make([]byte, 1)
	if _, readErr := conn.Read(buf); readErr == nil {
		t.Fatal("connection stayed open; want it closed immediately")
	}

	cancel()
	bg.Wait()
}

// stubListener is a net.Listener with a chosen address, for loopback checks
// without binding a non-loopback interface.
type stubListener struct{ addr net.Addr }

func (l stubListener) Accept() (net.Conn, error) { return nil, errors.New("unused") }
func (l stubListener) Close() error              { return nil }
func (l stubListener) Addr() net.Addr            { return l.addr }

func TestIsLoopbackListener(t *testing.T) {
	var lc net.ListenConfig
	loop, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer func() { _ = loop.Close() }()
	if !isLoopbackListener(loop) {
		t.Error("a 127.0.0.1 listener was not recognized as loopback")
	}

	nonLoopback := stubListener{addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 8803}}
	if isLoopbackListener(nonLoopback) {
		t.Error("a non-loopback TCP listener was accepted")
	}
	nonTCP := stubListener{addr: &net.UnixAddr{Name: "/tmp/relay.sock", Net: "unix"}}
	if isLoopbackListener(nonTCP) {
		t.Error("a non-TCP listener was accepted")
	}
}

// TestRunRelaySendsCurrentMachineToken checks that the service's relay adds
// X-Crucible-Machine-Token from the service's token source and reads it again
// on every request, so a re-pair takes effect without restarting the service.
func TestRunRelaySendsCurrentMachineToken(t *testing.T) {
	headers := make(chan string, 8)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/anthropic/api/hello":
			headers <- r.Header.Get(relay.MachineTokenHeader)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(hub.Close)

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close reserved listener: %v", err)
	}

	var token atomic.Value
	token.Store("relay-test-token-one")
	dir := t.TempDir()
	stop, _ := runService(t, Config{
		RuntimeDir:  filepath.Join(dir, "run"),
		OutboxPath:  filepath.Join(dir, "outbox.db"),
		TokenSource: func() (string, error) { return token.Load().(string), nil },
		Relay: RelayConfig{
			Port:   port,
			HubURL: hub.URL,
		},
		Log: io.Discard,
	})
	defer stop()

	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/anthropic/api/hello"
	send := func() string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		var lastErr error
		for {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			resp, err := client.Do(req)
			switch {
			case err != nil:
				lastErr = err
			case resp.StatusCode != http.StatusOK:
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				lastErr = errors.New("relay returned an unexpected status")
			default:
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				select {
				case got := <-headers:
					return got
				case <-time.After(time.Second):
					t.Fatal("hub did not record the relay request header")
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("relay did not answer %s: %v", url, lastErr)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	if got := send(); got != "relay-test-token-one" {
		t.Fatalf("hub %s = %q, want the current service token", relay.MachineTokenHeader, got)
	}
	token.Store("relay-test-token-two")
	if got := send(); got != "relay-test-token-two" {
		t.Fatalf("hub %s after token change = %q, want the new token without a restart", relay.MachineTokenHeader, got)
	}
}
