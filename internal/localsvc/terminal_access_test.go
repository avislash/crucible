package localsvc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/service"
)

// TestRunAppliesTerminalAccessWithoutRestart checks the service wiring: while
// TerminalAccess is off the service does not dial /v1/relay; a service socket
// reload-terminal notification applies a change to on and to off without a
// restart.
func TestRunAppliesTerminalAccessWithoutRestart(t *testing.T) {
	var relayHits atomic.Int64
	var active atomic.Int64
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/relay" {
			http.NotFound(w, r)
			return
		}
		relayHits.Add(1)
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

	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "runtime")
	var allowed atomic.Bool
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:     runtimeDir,
		OutboxPath:     filepath.Join(dir, "outbox.db"),
		HubAddress:     hub.URL,
		TokenSource:    func() (string, error) { return "synthetic-token", nil },
		TerminalAccess: func() bool { return allowed.Load() },
		Log:            &log,
	})
	defer stop()

	notify := func() bool {
		return waitFor(t, 3*time.Second, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			return service.NotifyTerminalChanged(ctx, runtimeDir) == nil
		})
	}
	if !notify() {
		t.Fatalf("could not notify the service; log:\n%s", log.String())
	}
	if !waitFor(t, 5*time.Second, func() bool {
		return strings.Contains(log.String(), "browser terminal access is off; waiting")
	}) {
		t.Fatalf("terminal relay did not wait for access; log:\n%s", log.String())
	}
	time.Sleep(100 * time.Millisecond)
	if got := relayHits.Load(); got != 0 {
		t.Fatalf("service dialed /v1/relay %d time(s) while terminal access was off", got)
	}

	allowed.Store(true)
	if !notify() {
		t.Fatalf("could not notify terminal access change; log:\n%s", log.String())
	}
	if !waitFor(t, 5*time.Second, func() bool { return relayHits.Load() >= 1 && active.Load() == 1 }) {
		t.Fatalf("service did not connect after terminal access turned on; hits=%d active=%d log:\n%s",
			relayHits.Load(), active.Load(), log.String())
	}

	allowed.Store(false)
	if !notify() {
		t.Fatalf("could not notify terminal access off; log:\n%s", log.String())
	}
	if !waitFor(t, 5*time.Second, func() bool { return active.Load() == 0 }) {
		t.Fatalf("service kept the relay link after terminal access turned off; active=%d log:\n%s",
			active.Load(), log.String())
	}

	allowed.Store(true)
	if !notify() {
		t.Fatalf("could not notify terminal access back on; log:\n%s", log.String())
	}
	if !waitFor(t, 5*time.Second, func() bool { return relayHits.Load() >= 2 && active.Load() == 1 }) {
		t.Fatalf("service did not reconnect after terminal access returned; hits=%d active=%d log:\n%s",
			relayHits.Load(), active.Load(), log.String())
	}
}
