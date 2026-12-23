package localsvc

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/outbox"
	"github.com/avislash/crucible/internal/service"
)

// syncBuffer is a writer safe to read while the service goroutine writes.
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

func testEvent() event.Event {
	return event.Event{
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
}

// prepareOutbox stores one event and closes the database so Run can open it.
func prepareOutbox(t *testing.T, path string) event.Event {
	t.Helper()
	ev := testEvent()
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
	return ev
}

func outboxCount(t *testing.T, path string) int64 {
	t.Helper()
	n, err := outboxCountErr(path)
	if err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

// outboxCountErr reports the event count without failing, so callers can poll
// it while the service still holds the database open.
func outboxCountErr(path string) (int64, error) {
	ob, err := outbox.OpenReadOnly(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = ob.Close() }()
	return ob.Count()
}

// waitForOutboxCount waits until the outbox holds exactly want events. The hub
// can acknowledge a batch before the forwarder has deleted it, so a count of
// zero is the reliable "delivery finished" signal; stopping the service as soon
// as the hub acks would sometimes cancel the delete mid-flight.
func waitForOutboxCount(t *testing.T, path string, want int64) {
	t.Helper()
	if !waitFor(t, 5*time.Second, func() bool {
		n, err := outboxCountErr(path)
		return err == nil && n == want
	}) {
		t.Fatalf("outbox count = %d, want %d", outboxCount(t, path), want)
	}
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return condition()
}

// recordingHub records Authorization headers and acks the last event. When
// rejectAuth is non-empty it answers 401 unless the header equals acceptAuth.
type recordingHub struct {
	server *httptest.Server

	mu         sync.Mutex
	auths      []string
	rejectAuth string
	acceptAuth string
	acked      []string
}

func newRecordingHub(t *testing.T, rejectAuth, acceptAuth string) *recordingHub {
	t.Helper()
	h := &recordingHub{rejectAuth: rejectAuth, acceptAuth: acceptAuth}
	h.server = httptest.NewServer(http.HandlerFunc(h.handle))
	t.Cleanup(h.server.Close)
	return h
}

func (h *recordingHub) handle(w http.ResponseWriter, r *http.Request) {
	// These tests are about the event forwarder. The local service also opens
	// the terminal relay's /v1/relay link; it is not an event request and must
	// not be recorded as one (or satisfy a wait for the forwarder's first try).
	if r.URL.Path != "/v1/events" {
		http.NotFound(w, r)
		return
	}

	auth := r.Header.Get("Authorization")

	h.mu.Lock()
	h.auths = append(h.auths, auth)
	reject, accept := h.rejectAuth, h.acceptAuth
	h.mu.Unlock()

	if reject != "" && auth != "Bearer "+accept {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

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
	h.acked = append(h.acked, last)
	h.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"acked": last})
}

func (h *recordingHub) authsSeen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.auths...)
}

func (h *recordingHub) ackCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.acked)
}

// runService starts Run and returns a stop function and a channel for its
// result.
func runService(t *testing.T, cfg Config) (stop func(), done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- Run(ctx, cfg) }()

	var once sync.Once
	stop = func() {
		once.Do(cancel)
		select {
		case err := <-result:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not stop within 10s")
		}
	}
	return stop, result
}

func TestRunForwardsWithToken(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)

	hub := newRecordingHub(t, "", "")
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:              filepath.Join(dir, "runtime"),
		OutboxPath:              outboxPath,
		HubAddress:              hub.server.URL,
		TokenSource:             func() (string, error) { return "cru_mt_tok", nil },
		TokenRetryInterval:      10 * time.Millisecond,
		ForwarderInitialBackoff: 10 * time.Millisecond,
		ForwarderMaxBackoff:     10 * time.Millisecond,
		Log:                     &log,
	})

	if !waitFor(t, 5*time.Second, func() bool { return hub.ackCount() > 0 }) {
		t.Fatalf("the hub did not receive the event; log:\n%s", log.String())
	}
	waitForOutboxCount(t, outboxPath, 0)
	stop()

	auths := hub.authsSeen()
	if len(auths) == 0 || auths[0] != "Bearer cru_mt_tok" {
		t.Error("the hub did not receive the expected Authorization header")
	}
	if got := outboxCount(t, outboxPath); got != 0 {
		t.Errorf("outbox count = %d after forwarding, want 0", got)
	}
	if strings.Contains(log.String(), "cru_mt_tok") {
		t.Error("log contains the machine token")
	}
}

// TestRunNoTokenSendsNothingToPermissiveHub covers a hub that answers 2xx to
// everything (the case the old probe got wrong): with no token the service must
// send nothing at all, not even an empty batch.
func TestRunNoTokenSendsNothingToPermissiveHub(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)

	hub := newRecordingHub(t, "", "")
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:         filepath.Join(dir, "runtime"),
		OutboxPath:         outboxPath,
		HubAddress:         hub.server.URL,
		TokenSource:        func() (string, error) { return "", nil },
		TokenRetryInterval: 10 * time.Millisecond,
		Log:                &log,
	})

	// Wait for the forwarder to report the unpaired state (it logs once and
	// then waits for a token) rather than guessing at a fixed delay. Only then
	// can we be sure it has had a chance to try, and that it sent nothing.
	unpaired := "not paired with the hub: run crucible pair"
	if !waitFor(t, 5*time.Second, func() bool { return strings.Contains(log.String(), unpaired) }) {
		t.Fatalf("the forwarder did not report the unpaired state; log:\n%s", log.String())
	}
	if got := len(hub.authsSeen()); got != 0 {
		t.Errorf("hub received %d request(s) without a token, want 0", got)
	}
	stop()

	if got := outboxCount(t, outboxPath); got != 1 {
		t.Errorf("outbox count = %d, want the event kept", got)
	}
	if n := strings.Count(log.String(), unpaired); n != 1 {
		t.Errorf("unpaired line appears %d times, want once:\n%s", n, log.String())
	}
}

// TestRunWithoutTokenSourceForwardsNothing checks that a nil TokenSource is not
// an implicit unauthenticated opt-out: without InsecureNoAuth no forwarder
// starts and the events stay.
func TestRunWithoutTokenSourceForwardsNothing(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)

	hub := newRecordingHub(t, "", "")
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir: filepath.Join(dir, "runtime"),
		OutboxPath: outboxPath,
		HubAddress: hub.server.URL,
		Log:        &log,
	})

	time.Sleep(80 * time.Millisecond)
	if got := len(hub.authsSeen()); got != 0 {
		t.Errorf("hub received %d request(s) without a token source, want 0", got)
	}
	stop()

	if got := outboxCount(t, outboxPath); got != 1 {
		t.Errorf("outbox count = %d, want the event kept", got)
	}
}

// TestRunInsecureNoAuthForwardsWithoutAuthorization covers the explicit
// test-only opt-out used by the load tool's fake hub: the service forwards
// without a token and never sends an Authorization header, even when a token
// source is available.
func TestRunInsecureNoAuthForwardsWithoutAuthorization(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)

	hub := newRecordingHub(t, "", "")
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:              filepath.Join(dir, "runtime"),
		OutboxPath:              outboxPath,
		HubAddress:              hub.server.URL,
		TokenSource:             func() (string, error) { return "cru_mt_unused", nil },
		InsecureNoAuth:          true,
		TokenRetryInterval:      10 * time.Millisecond,
		ForwarderInitialBackoff: 10 * time.Millisecond,
		ForwarderMaxBackoff:     10 * time.Millisecond,
		Log:                     &log,
	})

	if !waitFor(t, 5*time.Second, func() bool { return hub.ackCount() > 0 }) {
		t.Fatalf("the hub did not receive the event; log:\n%s", log.String())
	}
	waitForOutboxCount(t, outboxPath, 0)
	stop()

	for _, auth := range hub.authsSeen() {
		if auth != "" {
			t.Error("the hub received an Authorization header in insecure test mode")
		}
	}
	if got := outboxCount(t, outboxPath); got != 0 {
		t.Errorf("outbox count = %d after forwarding, want 0", got)
	}
	want := "forwarding without authentication (test mode, loopback hub)"
	if n := strings.Count(log.String(), want); n != 1 {
		t.Errorf("test-mode line appears %d times, want once:\n%s", n, log.String())
	}
	if strings.Contains(log.String(), "cru_mt_unused") {
		t.Error("log contains the machine token")
	}
	if strings.Contains(log.String(), "not paired with the hub") {
		t.Errorf("insecure test mode was reported as unpaired:\n%s", log.String())
	}
}

// TestRunNoTokenSendsNothingToHubRequiringAuth covers a real-style hub: with no
// token, the service makes no request at all (no probe, no event batch) and the
// events stay in the outbox.
func TestRunNoTokenSendsNothingToHubRequiringAuth(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)

	hub := newRecordingHub(t, "secret-token", "secret-token")
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:              filepath.Join(dir, "runtime"),
		OutboxPath:              outboxPath,
		HubAddress:              hub.server.URL,
		TokenSource:             func() (string, error) { return "", nil },
		TokenRetryInterval:      10 * time.Millisecond,
		ForwarderInitialBackoff: 10 * time.Millisecond,
		ForwarderMaxBackoff:     10 * time.Millisecond,
		Log:                     &log,
	})

	// Wait for the forwarder to report the unpaired state; it must not contact
	// the hub at all while waiting for a token.
	unpaired := "not paired with the hub: run crucible pair"
	if !waitFor(t, 5*time.Second, func() bool { return strings.Contains(log.String(), unpaired) }) {
		t.Fatalf("the forwarder did not report the unpaired state; log:\n%s", log.String())
	}
	if got := hub.ackCount(); got != 0 {
		t.Errorf("hub acked %d batch(es) without a token, want 0", got)
	}
	if got := len(hub.authsSeen()); got != 0 {
		t.Errorf("hub received %d request(s) without a token, want 0", got)
	}
	stop()

	if got := outboxCount(t, outboxPath); got != 1 {
		t.Errorf("outbox count = %d, want the event kept", got)
	}
	if n := strings.Count(log.String(), unpaired); n != 1 {
		t.Errorf("unpaired line appears %d times, want once:\n%s", n, log.String())
	}
}

func TestRunReloadsTokenAfter401(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)

	hub := newRecordingHub(t, "cru_mt_old", "cru_mt_new")
	var token atomic.Value
	token.Store("cru_mt_old")

	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:              filepath.Join(dir, "runtime"),
		OutboxPath:              outboxPath,
		HubAddress:              hub.server.URL,
		TokenSource:             func() (string, error) { return token.Load().(string), nil },
		TokenRetryInterval:      10 * time.Millisecond,
		ForwarderInitialBackoff: 10 * time.Millisecond,
		ForwarderMaxBackoff:     10 * time.Millisecond,
		Log:                     &log,
	})

	if !waitFor(t, 5*time.Second, func() bool { return len(hub.authsSeen()) > 0 }) {
		t.Fatalf("the hub did not receive the first attempt; log:\n%s", log.String())
	}
	// Re-pair: the store now holds a new token.
	token.Store("cru_mt_new")

	if !waitFor(t, 5*time.Second, func() bool { return hub.ackCount() > 0 }) {
		t.Fatalf("delivery did not resume after the re-pair; log:\n%s", log.String())
	}
	waitForOutboxCount(t, outboxPath, 0)
	stop()

	auths := hub.authsSeen()
	foundNew := false
	for _, auth := range auths {
		if auth == "Bearer cru_mt_new" {
			foundNew = true
		}
	}
	if !foundNew {
		t.Error("the hub never saw the new token after the re-pair")
	}
	if got := outboxCount(t, outboxPath); got != 0 {
		t.Errorf("outbox count = %d after resumed delivery, want 0", got)
	}
	if n := strings.Count(log.String(), clientcfg.RevokedTokenMessage); n != 1 {
		t.Errorf("revoked line appears %d times, want once:\n%s", n, log.String())
	}
	if n := strings.Count(log.String(), "machine token reloaded; forwarding resumed"); n != 1 {
		t.Errorf("reloaded line appears %d times, want once:\n%s", n, log.String())
	}
	for _, secret := range []string{"cru_mt_old", "cru_mt_new"} {
		if strings.Contains(log.String(), secret) {
			t.Error("log contains a machine token")
		}
	}
}

// TestRunDoesNotLogTokenOnStartup checks that a successful startup with a
// token does not log it.
func TestRunDoesNotLogTokenOnStartup(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)

	hub := newRecordingHub(t, "", "")
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:              filepath.Join(dir, "runtime"),
		OutboxPath:              outboxPath,
		HubAddress:              hub.server.URL,
		TokenSource:             func() (string, error) { return "cru_mt_secret", nil },
		ForwarderInitialBackoff: 10 * time.Millisecond,
		ForwarderMaxBackoff:     10 * time.Millisecond,
		Log:                     &log,
	})
	if !waitFor(t, 5*time.Second, func() bool { return hub.ackCount() > 0 }) {
		t.Fatalf("event was not delivered; log:\n%s", log.String())
	}
	stop()
	if strings.Contains(log.String(), "cru_mt_secret") {
		t.Error("log contains the machine token")
	}
}

func TestRunReloadsTokenOnServiceNotification(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)
	runtimeDir := filepath.Join(dir, "runtime")

	hub := newRecordingHub(t, "cru_mt_old", "cru_mt_new")
	var token atomic.Value
	token.Store("cru_mt_old")
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:              runtimeDir,
		OutboxPath:              outboxPath,
		HubAddress:              hub.server.URL,
		TokenSource:             func() (string, error) { return token.Load().(string), nil },
		TokenRetryInterval:      time.Hour,
		TokenRefreshInterval:    time.Hour,
		ForwarderInitialBackoff: 10 * time.Millisecond,
		ForwarderMaxBackoff:     20 * time.Millisecond,
		Log:                     &log,
	})
	if !waitFor(t, 5*time.Second, func() bool { return len(hub.authsSeen()) > 0 }) {
		t.Fatalf("hub did not see the first attempt; log:\n%s", log.String())
	}
	token.Store("cru_mt_new")
	notified := waitFor(t, 3*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		return service.NotifyTokenChanged(ctx, runtimeDir) == nil
	})
	if !notified {
		t.Fatalf("could not notify the service; log:\n%s", log.String())
	}
	if !waitFor(t, 3*time.Second, func() bool { return hub.ackCount() > 0 }) {
		t.Fatalf("delivery did not resume after the notification; log:\n%s", log.String())
	}
	waitForOutboxCount(t, outboxPath, 0)
	stop()
	if n := strings.Count(log.String(), clientcfg.RevokedTokenMessage); n != 1 {
		t.Errorf("revoked line appears %d times, want once:\n%s", n, log.String())
	}
	if n := strings.Count(log.String(), "machine token reloaded; forwarding resumed"); n != 1 {
		t.Errorf("reloaded line appears %d times, want once:\n%s", n, log.String())
	}
}

func TestRunRefreshesChangedTokenWithoutNotification(t *testing.T) {
	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	prepareOutbox(t, outboxPath)

	hub := newRecordingHub(t, "cru_mt_old", "cru_mt_new")
	var token atomic.Value
	token.Store("cru_mt_old")
	var log syncBuffer
	stop, _ := runService(t, Config{
		RuntimeDir:              filepath.Join(dir, "runtime"),
		OutboxPath:              outboxPath,
		HubAddress:              hub.server.URL,
		TokenSource:             func() (string, error) { return token.Load().(string), nil },
		TokenRetryInterval:      time.Hour,
		TokenRefreshInterval:    20 * time.Millisecond,
		ForwarderInitialBackoff: 10 * time.Millisecond,
		ForwarderMaxBackoff:     20 * time.Millisecond,
		Log:                     &log,
	})
	if !waitFor(t, 5*time.Second, func() bool { return len(hub.authsSeen()) > 0 }) {
		t.Fatalf("hub did not see the first attempt; log:\n%s", log.String())
	}
	token.Store("cru_mt_new")
	if !waitFor(t, 3*time.Second, func() bool { return hub.ackCount() > 0 }) {
		t.Fatalf("changed token was not picked up by refresh; log:\n%s", log.String())
	}
	waitForOutboxCount(t, outboxPath, 0)
	stop()
}
