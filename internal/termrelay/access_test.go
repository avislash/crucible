package termrelay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func waitUntil(t *testing.T, timeout time.Duration, condition func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return condition()
}

// TestClientAccessGate checks that an off access setting prevents dialing,
// turning it on connects without a restart, and turning it off drops the link.
func TestClientAccessGate(t *testing.T) {
	var hits atomic.Int64
	var active atomic.Int64
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/relay" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		active.Add(1)
		defer active.Add(-1)
		defer func() { _ = conn.CloseNow() }()
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				return
			}
		}
	}))
	t.Cleanup(hub.Close)

	var allowed atomic.Bool
	client, err := New(Config{
		HubURL:         hub.URL,
		RuntimeDir:     t.TempDir(),
		TokenSource:    func() (string, error) { return "synthetic-token", nil },
		Access:         func() bool { return allowed.Load() },
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		PollInterval:   time.Hour,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		client.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("client.Run did not stop")
		}
	})

	time.Sleep(150 * time.Millisecond)
	if got := hits.Load(); got != 0 {
		t.Fatalf("client dialed /v1/relay %d time(s) while access was off", got)
	}

	allowed.Store(true)
	client.NotifyAccessChanged()
	if !waitUntil(t, 5*time.Second, func() bool { return hits.Load() >= 1 && active.Load() == 1 }) {
		t.Fatalf("client did not connect after access turned on; hits=%d active=%d", hits.Load(), active.Load())
	}

	allowed.Store(false)
	client.NotifyAccessChanged()
	if !waitUntil(t, 5*time.Second, func() bool { return active.Load() == 0 }) {
		t.Fatalf("live link was not closed after access turned off; active=%d", active.Load())
	}

	allowed.Store(true)
	client.NotifyAccessChanged()
	if !waitUntil(t, 5*time.Second, func() bool { return hits.Load() >= 2 && active.Load() == 1 }) {
		t.Fatalf("client did not reconnect after access turned back on; hits=%d active=%d", hits.Load(), active.Load())
	}
}

// TestHandleOpenDeniedWhenAccessOff checks the protocol's denied result on an
// existing link when access is off, and that turning access on returns to the
// normal open path.
func TestHandleOpenDeniedWhenAccessOff(t *testing.T) {
	runtimeDir := t.TempDir()
	l, frames := newManualLink(t, runtimeDir, []SessionInfo{{ID: "sess"}})
	l.client.access = func() bool { return false }

	l.handleOpen(Frame{Type: TypeOpen, Stream: 1, Payload: mustJSON(Open{Session: "sess"})})
	fr := waitFrame(t, frames, TypeOpenFailed)
	if string(fr.Payload) != `{"error":"denied"}` {
		t.Fatalf("open with access off = %s, want denied", fr.Payload)
	}

	l.client.access = func() bool { return true }
	l.handleOpen(Frame{Type: TypeOpen, Stream: 2, Payload: mustJSON(Open{Session: "sess"})})
	fr = waitFrame(t, frames, TypeOpenFailed)
	if string(fr.Payload) == `{"error":"denied"}` {
		t.Fatalf("open with access on was denied: %s", fr.Payload)
	}
	if string(fr.Payload) != `{"error":"not_found"}` {
		t.Fatalf("open with access on missing socket = %s, want not_found", fr.Payload)
	}
}
