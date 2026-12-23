package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/outbox"
)

// lockedBuffer is a writer safe to read while the service goroutine writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// serviceTestHub records Authorization headers and acks the last event.
type serviceTestHub struct {
	server *httptest.Server

	mu    sync.Mutex
	auths []string
	acked int
}

func newServiceTestHub(t *testing.T) *serviceTestHub {
	t.Helper()
	h := &serviceTestHub{}
	h.server = httptest.NewServer(http.HandlerFunc(h.handle))
	t.Cleanup(h.server.Close)
	return h
}

func (h *serviceTestHub) handle(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var batch struct {
		Events []event.Event `json:"events"`
	}
	if err := json.Unmarshal(body, &batch); err != nil || len(batch.Events) == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	last := batch.Events[len(batch.Events)-1].ID

	h.mu.Lock()
	h.auths = append(h.auths, auth)
	h.acked++
	h.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"acked": last})
}

func (h *serviceTestHub) authsSeen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.auths...)
}

func (h *serviceTestHub) ackCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acked
}

// storeServiceTestEvent writes one valid event to the outbox at path.
func storeServiceTestEvent(t *testing.T, path string) {
	t.Helper()
	ev := event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(time.Now()),
		Machine: "laptop",
		Session: "cs_0123456789abcdef",
		Harness: "claude-code",
		Kind:    event.KindPrompt,
		Source:  "claude",
		Target:  "shell",
		Data:    map[string]any{"prompt": "hello"},
	}
	ob, err := outbox.Open(outbox.Config{Path: path})
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
		t.Fatalf("store event: %v", err)
	}
	if err := ob.Close(); err != nil {
		t.Fatalf("close outbox: %v", err)
	}
}

func outboxEventCount(t *testing.T, path string) int64 {
	t.Helper()
	ob, err := outbox.OpenReadOnly(path)
	if err != nil {
		t.Fatalf("open outbox read-only: %v", err)
	}
	defer func() { _ = ob.Close() }()
	n, err := ob.Count()
	if err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

func TestIsLoopbackHub(t *testing.T) {
	cases := []struct {
		address string
		want    bool
	}{
		{"http://localhost:8800", true},
		{"https://LOCALHOST:8443", true},
		{"http://127.0.0.1:8800", true},
		{"https://127.4.3.2:8443", true},
		{"http://[::1]:8800", true},
		{"https://hub.example", false},
		{"http://192.168.1.5:8800", false},
		{"", false},
		{"not a url", false},
	}
	for _, tc := range cases {
		if got := isLoopbackHub(tc.address); got != tc.want {
			t.Errorf("isLoopbackHub(%q) = %v, want %v", tc.address, got, tc.want)
		}
	}
}

func TestServiceRunInsecureNoAuthFlagIsHidden(t *testing.T) {
	var log lockedBuffer
	cmd := newServiceRunCommand(&log)
	flag := cmd.Flags().Lookup("insecure-no-auth")
	if flag == nil {
		t.Fatal("service run has no --insecure-no-auth flag")
	}
	if !flag.Hidden {
		t.Error("--insecure-no-auth is visible in help")
	}
}

func TestServiceRunInsecureNoAuthRejectsNonLoopbackHub(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CRUCIBLE_HUB", "")

	var log lockedBuffer
	cmd := newServiceRunCommand(&log)
	cmd.SetArgs([]string{"--hub", "https://hub.example", "--insecure-no-auth"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("service run = %v, want a loopback error", err)
	}
	if strings.Contains(log.String(), "listening on") || strings.Contains(log.String(), "forwarding without authentication") {
		t.Errorf("the service started despite a non-loopback hub:\n%s", log.String())
	}
}

func TestServiceRunCorruptClientConfigKeepsRunning(t *testing.T) {
	configHome := t.TempDir()
	stateHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("CRUCIBLE_HUB", "")

	dir, err := clientcfg.Dir()
	if err != nil {
		t.Fatalf("clientcfg.Dir: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte("{"), 0o600); err != nil { // #nosec G306 -- test fixture is private.
		t.Fatalf("write corrupt client.json: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var log lockedBuffer
	cmd := newServiceRunCommand(&log)
	cmd.SetContext(ctx)
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("service run returned %v, want nil", err)
	}
	if !strings.Contains(log.String(), "client settings unavailable") {
		t.Errorf("log = %q, want the corrupt-config line", log.String())
	}
	if !strings.Contains(log.String(), "running without relay and forwarding") {
		t.Errorf("log = %q, want the fail-open notice", log.String())
	}
}

// TestServiceRunInsecureNoAuthForwardsWithoutAuthorization runs the shipped
// command with the test-only flag against a loopback hub and checks that the
// event is forwarded without any Authorization header.
func TestServiceRunInsecureNoAuthForwardsWithoutAuthorization(t *testing.T) {
	configHome := t.TempDir()
	stateHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("CRUCIBLE_HUB", "")

	outboxPath, err := outbox.DefaultPath()
	if err != nil {
		t.Fatalf("DefaultPath: %v", err)
	}
	storeServiceTestEvent(t, outboxPath)

	hub := newServiceTestHub(t)

	var log lockedBuffer
	cmd := newServiceRunCommand(&log)
	cmd.SetArgs([]string{"--hub", hub.server.URL, "--insecure-no-auth"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	if !waitForCond(t, 5*time.Second, func() bool { return hub.ackCount() > 0 }) {
		cancel()
		select {
		case err := <-done:
			_ = err
		case <-time.After(10 * time.Second):
		}
		t.Fatalf("the hub did not receive the event; log:\n%s", log.String())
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

	for _, auth := range hub.authsSeen() {
		if auth != "" {
			t.Error("the hub received an Authorization header in insecure test mode")
		}
	}
	if got := outboxEventCount(t, outboxPath); got != 0 {
		t.Errorf("outbox count = %d after forwarding, want 0", got)
	}
	want := "forwarding without authentication (test mode, loopback hub)"
	if !strings.Contains(log.String(), want) {
		t.Errorf("missing test-mode line:\n%s", log.String())
	}
}
