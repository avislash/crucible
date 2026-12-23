package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/service"
	"github.com/avislash/crucible/internal/termrelay"
)

// TestTerminalCommandAppliesToRunningService runs the shipped service command
// with a client.json that has terminal off, then uses `crucible terminal on`
// and `off` and checks the running service applies both without a restart.
func TestTerminalCommandAppliesToRunningService(t *testing.T) {
	configHome := t.TempDir()
	stateHome := t.TempDir()
	runtimeBase := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_RUNTIME_DIR", runtimeBase)
	t.Setenv("CRUCIBLE_HUB", "")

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

	cfg := clientcfg.Config{
		Hub:        hub.URL,
		Name:       "laptop",
		TokenStore: clientcfg.StoreFile,
		Terminal:   clientcfg.TerminalOff,
	}
	if err := clientcfg.Save(cfg); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	if _, err := clientcfg.SaveToken(cfg.Hub, "synthetic-token", false); err != nil {
		t.Fatalf("save token: %v", err)
	}

	var log lockedBuffer
	cmd := newServiceRunCommand(&log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	runtimeDir := filepath.Join(runtimeBase, "crucible")
	if !waitForCond(t, 5*time.Second, func() bool {
		notifyCtx, cancelNotify := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancelNotify()
		return service.NotifyTerminalChanged(notifyCtx, runtimeDir) == nil
	}) {
		cancel()
		t.Fatalf("service did not start; log:\n%s", log.String())
	}
	if !waitForCond(t, 5*time.Second, func() bool {
		return strings.Contains(log.String(), "browser terminal access is off; waiting")
	}) {
		cancel()
		t.Fatalf("terminal relay did not wait for access; log:\n%s", log.String())
	}
	time.Sleep(100 * time.Millisecond)
	if got := relayHits.Load(); got != 0 {
		t.Fatalf("service dialed /v1/relay %d time(s) while terminal was off", got)
	}

	if code, stdout, stderr := runTerminalCommand(t, "on"); code != 0 {
		cancel()
		t.Fatalf("terminal on = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !waitForCond(t, 5*time.Second, func() bool { return relayHits.Load() >= 1 && active.Load() == 1 }) {
		cancel()
		t.Fatalf("service did not connect after terminal on; hits=%d active=%d log:\n%s",
			relayHits.Load(), active.Load(), log.String())
	}

	if code, stdout, stderr := runTerminalCommand(t, "off"); code != 0 {
		cancel()
		t.Fatalf("terminal off = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !waitForCond(t, 5*time.Second, func() bool { return active.Load() == 0 }) {
		cancel()
		t.Fatalf("service kept the relay link after terminal off; active=%d log:\n%s",
			active.Load(), log.String())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("service run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("service run did not stop after cancellation")
	}
}

// TestServiceMissingTerminalKeyMeansOn checks that a client.json without the
// terminal key keeps browser terminals working: the service dials /v1/relay
// and an Open frame is answered with the normal result, not "denied".
func TestServiceMissingTerminalKeyMeansOn(t *testing.T) {
	configHome := t.TempDir()
	stateHome := t.TempDir()
	runtimeBase := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_RUNTIME_DIR", runtimeBase)
	t.Setenv("CRUCIBLE_HUB", "")

	openResult := make(chan string, 1)
	var relayHits atomic.Int64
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
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(context.Background()); err != nil {
			return
		}
		payload, err := json.Marshal(termrelay.Open{Session: "missing-session", Cols: 80, Rows: 24})
		if err != nil {
			return
		}
		openData, err := termrelay.EncodeFrame(termrelay.Frame{Type: termrelay.TypeOpen, Stream: 7, Payload: payload})
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := conn.Write(ctx, websocket.MessageBinary, openData); err != nil {
			return
		}
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				return
			}
			fr, err := termrelay.DecodeFrame(data)
			if err != nil {
				return
			}
			if fr.Type == termrelay.TypeOpenFailed && fr.Stream == 7 {
				select {
				case openResult <- string(fr.Payload):
				default:
				}
				return
			}
		}
	}))
	t.Cleanup(hub.Close)

	cfg := clientcfg.Config{
		Hub:        hub.URL,
		Name:       "laptop",
		TokenStore: clientcfg.StoreFile,
	}
	if err := clientcfg.Save(cfg); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	if _, err := clientcfg.SaveToken(cfg.Hub, "synthetic-token", false); err != nil {
		t.Fatalf("save token: %v", err)
	}

	var log lockedBuffer
	cmd := newServiceRunCommand(&log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	select {
	case payload := <-openResult:
		if payload == `{"error":"denied"}` {
			t.Fatalf("Open was denied with a missing terminal key: %s", payload)
		}
		if payload != `{"error":"not_found"}` {
			t.Fatalf("Open response = %s, want not_found for the unknown session", payload)
		}
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("service did not allow an Open with a missing terminal key; hits=%d log:\n%s", relayHits.Load(), log.String())
	}
	if relayHits.Load() == 0 {
		t.Fatal("service did not dial /v1/relay with a missing terminal key")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("service run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("service run did not stop after cancellation")
	}
}
