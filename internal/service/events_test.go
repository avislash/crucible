package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/adapter/claude"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
	"github.com/avislash/crucible/internal/session"
)

const testSessionID = "0123456789abcdef"

func loadHookFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", "hooks", "claude", name)
	data, err := os.ReadFile(path) // #nosec G304 -- fixed testdata fixture path
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return data
}

func dialEvents(t *testing.T, runtimeDir string) *net.UnixConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", hook.EventsSocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("dial events socket: %v", err)
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		t.Fatalf("events connection is %T, want *net.UnixConn", conn)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return uc
}

func writeSessionMeta(t *testing.T, runtimeDir, id string, harnessPID int) {
	t.Helper()
	dir := filepath.Join(runtimeDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil { // #nosec G301 -- private test runtime folder
		t.Fatalf("create sessions folder: %v", err)
	}
	meta := session.Meta{
		ID:         id,
		Name:       "claude",
		Argv:       []string{"claude"},
		Dir:        "/home/user/project",
		Started:    time.Now(),
		HolderPID:  os.Getpid(),
		HarnessPID: harnessPID,
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal session metadata: %v", err)
	}
	path := filepath.Join(dir, id+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil { // #nosec G306 -- metadata is private
		t.Fatalf("write session metadata: %v", err)
	}
}

// sendHook sends one hook frame and waits for its ack.
func sendHook(t *testing.T, runtimeDir string, meta hook.Payload, raw []byte) {
	t.Helper()
	conn := dialEvents(t, runtimeDir)
	payload, err := hook.EncodeHookPayload(meta, raw)
	if err != nil {
		t.Fatalf("EncodeHookPayload: %v", err)
	}
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if err := hook.WriteFrame(conn, hook.FrameHook, payload); err != nil {
		t.Fatalf("write hook frame: %v", err)
	}
	ack := make([]byte, 1)
	if _, err := io.ReadFull(conn, ack); err != nil {
		t.Fatalf("read ack: %v", err)
	}
	if ack[0] != hook.Ack {
		t.Fatalf("ack = %d, want %d", ack[0], hook.Ack)
	}
}

// sendHookResult sends one hook frame and returns any error instead of failing
// the test, so it can be used from goroutines.
func sendHookResult(runtimeDir string, meta hook.Payload, raw []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", hook.EventsSocketPath(runtimeDir))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		return err
	}
	payload, err := hook.EncodeHookPayload(meta, raw)
	if err != nil {
		return err
	}
	if err := hook.WriteFrame(conn, hook.FrameHook, payload); err != nil {
		return err
	}
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		return err
	}
	if ack[0] != hook.Ack {
		return fmt.Errorf("ack = %d, want %d", ack[0], hook.Ack)
	}
	return nil
}

func readEvent(t *testing.T, conn net.Conn) event.Event {
	t.Helper()
	ev, ok := tryReadEvent(conn, testTimeout)
	if !ok {
		t.Fatalf("read event frame failed or timed out; output may be missing")
	}
	return ev
}

// tryReadEvent reads one event frame or reports a timeout without failing the
// test, so a caller can retry a hook that raced follower registration.
func tryReadEvent(conn net.Conn, timeout time.Duration) (event.Event, bool) {
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return event.Event{}, false
	}
	op, payload, err := hook.ReadFrame(conn, hook.MaxHookPayload)
	if err != nil {
		return event.Event{}, false
	}
	if op != hook.FrameEvent {
		return event.Event{}, false
	}
	var ev event.Event
	if err := json.Unmarshal(payload, &ev); err != nil {
		return event.Event{}, false
	}
	return ev, true
}

// sendHookUntilFollowed sends one hook and returns the event the follower
// received. The service registers a follower in its own goroutine, so the first
// hook can be published before that goroutine runs; a fixed sleep is not enough
// on a loaded machine. If the event was missed, the send is repeated. The read
// timeout is generous, so a retry means the event was really missed rather than
// merely slow.
func sendHookUntilFollowed(t *testing.T, runtimeDir string, meta hook.Payload, raw []byte, follow net.Conn) event.Event {
	t.Helper()
	for attempt := 0; attempt < 3; attempt++ {
		sendHook(t, runtimeDir, meta, raw)
		if ev, ok := tryReadEvent(follow, testTimeout); ok {
			return ev
		}
	}
	t.Fatal("the follower did not receive the hook event")
	return event.Event{}
}

// recordingSink records batches for tests.
type recordingSink struct {
	mu     sync.Mutex
	events []event.Event
}

func (s *recordingSink) Store(_ context.Context, batch []event.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, batch...)
	return nil
}

func (s *recordingSink) all() []event.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]event.Event(nil), s.events...)
}

func (s *recordingSink) waitFor(t *testing.T, want int) []event.Event {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		events := s.all()
		if len(events) >= want {
			return events
		}
		if time.Now().After(deadline) {
			t.Fatalf("sink received %d events, want at least %d", len(events), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitForSinkID waits until the sink has stored the event with the given ID.
// When a follower misses the first hook (registration raced the publish) and
// the send is retried, the sink can hold more than one event; the delivered
// event is not necessarily the first one.
func waitForSinkID(t *testing.T, sink *recordingSink, id string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		for _, ev := range sink.all() {
			if ev.ID == id {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("sink did not store event %q", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEventsSocketIsPrivate(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)

	fi, err := os.Stat(hook.EventsSocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("stat events socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("events socket mode = %04o, want 0600", perm)
	}
}

func TestEventsSocketReplacesStaleSocket(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	if err := session.EnsureRuntimeDir(runtimeDir); err != nil {
		t.Fatalf("EnsureRuntimeDir: %v", err)
	}

	path := hook.EventsSocketPath(runtimeDir)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("close stale listener: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stale socket file is gone: %v", err)
	}

	startTestService(t, runtimeDir, nil)
	waitForSocket(t, hook.EventsSocketPath(runtimeDir))
}

func TestEventsPeerCheckRefusesConnection(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.CheckPeer = func(*net.UnixConn) error {
			return errors.New("peer uid does not match")
		}
	})

	conn := dialEvents(t, runtimeDir)
	payload, err := hook.EncodeHookPayload(hook.Payload{}, loadHookFixture(t, "session_start.json"))
	if err != nil {
		t.Fatalf("EncodeHookPayload: %v", err)
	}
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	// The service may close before the frame is written; either way there must
	// be no ack. A hook frame makes the test require EOF rather than accepting
	// a timeout as proof of refusal.
	_ = hook.WriteFrame(conn, hook.FrameHook, payload)
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err == nil {
		t.Fatal("service acked a connection whose peer check failed")
	} else if !errors.Is(err, io.EOF) {
		t.Fatalf("read error = %v, want EOF with no ack", err)
	}
}

func TestEventsAttributesHostedSession(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })
	writeSessionMeta(t, runtimeDir, testSessionID, os.Getpid())

	follow := dialEvents(t, runtimeDir)
	if err := hook.WriteFrame(follow, hook.FrameFollow, nil); err != nil {
		t.Fatalf("write follow frame: %v", err)
	}

	ev := sendHookUntilFollowed(t, runtimeDir, hook.Payload{
		CrucibleSessionID: testSessionID,
		Ancestors:         []claude.Ancestor{{PID: os.Getpid(), Command: "claude"}},
		Time:              time.Now().UTC().Format(time.RFC3339Nano),
	}, loadHookFixture(t, "session_start.json"), follow)
	if ev.Session != event.CrucibleSession(testSessionID) {
		t.Errorf("session = %q, want %q", ev.Session, event.CrucibleSession(testSessionID))
	}
	if ev.ParentSession != nil {
		t.Errorf("parent_session = %q, want nil", *ev.ParentSession)
	}
	if ev.Kind != event.KindSessionStart {
		t.Errorf("kind = %q, want %q", ev.Kind, event.KindSessionStart)
	}
	if ev.V != event.Version {
		t.Errorf("v = %d, want %d", ev.V, event.Version)
	}
	if ev.Machine != "laptop" {
		t.Errorf("machine = %q, want laptop", ev.Machine)
	}
	if len(ev.ID) == 0 || ev.ID[:len("evt_")] != "evt_" {
		t.Errorf("id = %q, want an evt_ ULID", ev.ID)
	}
	if ev.TS.IsZero() {
		t.Error("ts is zero")
	}
	if ev.Data["cwd"] != "/home/user/project" {
		t.Errorf("cwd = %v", ev.Data["cwd"])
	}

	waitForSinkID(t, sink, ev.ID)
}

func TestEventsAttributesChildAndStandaloneSessions(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)

	const childSessionID = "fedcba9876543210"
	// A harness PID that is not the hook's owner makes this a child session.
	writeSessionMeta(t, runtimeDir, childSessionID, os.Getpid()+1)

	follow := dialEvents(t, runtimeDir)
	if err := hook.WriteFrame(follow, hook.FrameFollow, nil); err != nil {
		t.Fatalf("write follow frame: %v", err)
	}

	child := sendHookUntilFollowed(t, runtimeDir, hook.Payload{
		CrucibleSessionID: childSessionID,
		Ancestors:         []claude.Ancestor{{PID: os.Getpid(), Command: "claude"}},
	}, loadHookFixture(t, "session_start.json"), follow)
	wantParent := event.CrucibleSession(childSessionID)
	if child.Session != event.ClaudeSession("00000000-0000-4000-8000-000000000000") {
		t.Errorf("child session = %q", child.Session)
	}
	if child.ParentSession == nil || *child.ParentSession != wantParent {
		t.Errorf("child parent_session = %v, want %q", child.ParentSession, wantParent)
	}

	sendHook(t, runtimeDir, hook.Payload{
		Ancestors: []claude.Ancestor{{PID: os.Getpid(), Command: "claude"}},
	}, loadHookFixture(t, "session_start.json"))

	standalone := readEvent(t, follow)
	if standalone.Session != event.ClaudeSession("00000000-0000-4000-8000-000000000000") {
		t.Errorf("standalone session = %q", standalone.Session)
	}
	if standalone.ParentSession != nil {
		t.Errorf("standalone parent_session = %q, want nil", *standalone.ParentSession)
	}
}

func TestEventsIgnoredHookProducesNoGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
	})

	// A hook type crucible deliberately does not record is not a loss.
	unknown := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"Notification"}`)
	sendHook(t, runtimeDir, hook.Payload{}, unknown)

	// Wait for the conversion to finish rather than sleeping: the ignored log
	// line proves the worker processed the frame.
	waitForLog(t, log, "ignored")
	if events := sink.all(); len(events) != 0 {
		t.Fatalf("an ignored hook produced %d events", len(events))
	}
}

func TestEventsRejectedHooksRecordGaps(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	// Malformed hook JSON: the conversion fails.
	sendHook(t, runtimeDir, hook.Payload{}, []byte(`{`))
	gap := sink.waitFor(t, 1)[0]
	if gap.Kind != event.KindGap || gap.Data["reason"] != "rejected" || gap.Data["dropped"] != 1 {
		t.Fatalf("conversion failure produced %+v, want one rejected gap", gap)
	}

	// A truncated payload with no readable session ID or hook name is dropped.
	sendHook(t, runtimeDir, hook.Payload{Truncated: true}, []byte("not json"))
	events := sink.waitFor(t, 2)
	last := events[len(events)-1]
	if last.Kind != event.KindGap || last.Data["reason"] != "rejected" || last.Data["dropped"] != 1 {
		t.Fatalf("unreadable truncated hook produced %+v, want one rejected gap", last)
	}
}

func TestEventsTruncatedHookQueuesMinimalEvent(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	sendHook(t, runtimeDir, hook.Payload{Truncated: true}, loadHookFixture(t, "session_start.json"))

	events := sink.waitFor(t, 1)
	ev := events[0]
	if ev.Kind != event.KindSessionStart {
		t.Errorf("kind = %q, want %q", ev.Kind, event.KindSessionStart)
	}
	if ev.Session != event.ClaudeSession("00000000-0000-4000-8000-000000000000") {
		t.Errorf("session = %q", ev.Session)
	}
	if got := ev.Data["truncated"]; got != true {
		t.Errorf("data.truncated = %v, want true", got)
	}
	if ev.ID == "" || ev.TS.IsZero() {
		t.Errorf("truncated event is missing an id or timestamp")
	}
}

func TestEventsRedactsBeforePublishing(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)

	follow := dialEvents(t, runtimeDir)
	if err := hook.WriteFrame(follow, hook.FrameFollow, nil); err != nil {
		t.Fatalf("write follow frame: %v", err)
	}

	fakeKey := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 40)
	raw := []byte(`{
		"session_id": "00000000-0000-4000-8000-000000000000",
		"hook_event_name": "UserPromptSubmit",
		"prompt": "key ` + fakeKey + ` end"
	}`)

	ev := sendHookUntilFollowed(t, runtimeDir, hook.Payload{}, raw, follow)
	if got := ev.Data["prompt"]; got != "key [redacted:anthropic] end" {
		t.Errorf("prompt = %v, want the secret redacted", got)
	}
}

func TestEventsLogsDoNotContainPayload(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	log := &recordingLog{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Log = log })

	fakeKey := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 40)
	missingSession := []byte(`{
		"hook_event_name": "SessionStart",
		"prompt": "` + fakeKey + `"
	}`)
	sendHook(t, runtimeDir, hook.Payload{}, missingSession)

	// A hostile hook event name with an escape byte and a long tail must be
	// sanitized and capped in the log. json.Marshal escapes the control byte,
	// so the hook payload itself stays valid JSON.
	hostileName := "\x1b[31m" + strings.Repeat("X", 500)
	unknown, err := json.Marshal(map[string]string{
		"session_id":      "00000000-0000-4000-8000-000000000000",
		"hook_event_name": hostileName,
	})
	if err != nil {
		t.Fatalf("marshal hostile hook: %v", err)
	}
	sendHook(t, runtimeDir, hook.Payload{}, unknown)

	// Both frames have been processed once their log lines appear, so the
	// log contents can be checked without sleeping.
	waitForLog(t, log, "conversion failed")
	waitForLog(t, log, "ignored")
	out := log.String()
	if strings.Contains(out, fakeKey) {
		t.Errorf("service log contains a hook payload secret:\n%s", out)
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("service log contains an escape byte:\n%q", out)
	}
	if strings.Contains(out, strings.Repeat("X", hookNameLogLimit+1)) {
		t.Errorf("service log contains an uncapped hook event name:\n%s", out)
	}
}

func TestEventsFollowReceivesEventsInOrder(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)
	writeSessionMeta(t, runtimeDir, testSessionID, os.Getpid())

	follow := dialEvents(t, runtimeDir)
	if err := hook.WriteFrame(follow, hook.FrameFollow, nil); err != nil {
		t.Fatalf("write follow frame: %v", err)
	}

	meta := hook.Payload{
		CrucibleSessionID: testSessionID,
		Ancestors:         []claude.Ancestor{{PID: os.Getpid(), Command: "claude"}},
	}
	fixtures := []string{"session_start.json", "user_prompt_submit.json", "pre_tool_use.json"}
	// The first event doubles as the registration probe: if the follower
	// registered after it was published, it is sent again and the first
	// delivered event is still the session start.
	events := []event.Event{sendHookUntilFollowed(t, runtimeDir, meta, loadHookFixture(t, fixtures[0]), follow)}
	for _, fixture := range fixtures[1:] {
		sendHook(t, runtimeDir, meta, loadHookFixture(t, fixture))
		events = append(events, readEvent(t, follow))
	}

	want := []event.Kind{event.KindSessionStart, event.KindPrompt, event.KindToolStart}
	for i, kind := range want {
		if events[i].Kind != kind {
			t.Fatalf("event %d kind = %q, want %q", i, events[i].Kind, kind)
		}
	}
}

func TestEventsConcurrentHooks(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })
	fixture := loadHookFixture(t, "session_start.json")

	const hooks = 200
	errs := make(chan error, hooks)
	var wg sync.WaitGroup
	for i := 0; i < hooks; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- sendHookResult(runtimeDir, hook.Payload{}, fixture)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent hook: %v", err)
		}
	}

	sink.waitFor(t, hooks)
}

func TestEventsSlowFollowerDoesNotBlockHooks(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)
	fixture := loadHookFixture(t, "session_start.json")

	// A follower that never reads: its connection fills and is dropped, but
	// hooks must keep being acked.
	follow := dialEvents(t, runtimeDir)
	if err := hook.WriteFrame(follow, hook.FrameFollow, nil); err != nil {
		t.Fatalf("write follow frame: %v", err)
	}
	// Confirm the follower is registered with one probe event, then stop
	// reading: the rest of the test must not depend on a fixed sleep.
	sendHookUntilFollowed(t, runtimeDir, hook.Payload{}, fixture, follow)

	const hooks = 1000
	start := time.Now()
	for i := 0; i < hooks; i++ {
		sendHook(t, runtimeDir, hook.Payload{}, fixture)
	}
	if latencyChecksEnabled() {
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Errorf("%d hooks with a non-reading follower took %v", hooks, elapsed)
		}
	}
}

// blockingConn blocks its first Write until a deadline is set, so a follower's
// writer gets stuck exactly like a client that does not read.
type blockingConn struct {
	mu           sync.Mutex
	buf          bytes.Buffer
	block        bool
	writeStarted chan struct{}
	unblocked    chan struct{}
	closeOnce    sync.Once
	closed       chan struct{}
}

func newBlockingConn() *blockingConn {
	return &blockingConn{
		block:        true,
		writeStarted: make(chan struct{}, 1),
		unblocked:    make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (c *blockingConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	block := c.block
	c.mu.Unlock()
	if block {
		select {
		case c.writeStarted <- struct{}{}:
		default:
		}
		select {
		case <-c.unblocked:
		case <-c.closed:
			return 0, errors.New("connection closed")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *blockingConn) SetWriteDeadline(time.Time) error {
	c.mu.Lock()
	c.block = false
	c.mu.Unlock()
	select {
	case <-c.unblocked:
	default:
		close(c.unblocked)
	}
	return nil
}

func (c *blockingConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *blockingConn) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

func TestQueueDropsStuckFollowerWithNotice(t *testing.T) {
	q := newEventQueue(io.Discard, discardSink{}, 0, 0)
	conn := newBlockingConn()
	f := newFollower(conn, 0)
	q.addFollower(f)
	go f.run()

	ev := event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(time.Now()),
		Machine: "laptop",
		Session: event.CrucibleSession(testSessionID),
		Harness: "claude-code",
		Kind:    event.KindSessionStart,
		Source:  "claude",
		Data:    map[string]any{"cwd": "/home/user/project"},
	}
	data, err := encodeEvent(ev)
	if err != nil {
		t.Fatalf("encodeEvent: %v", err)
	}
	queued := queuedEvent{event: ev, data: data}

	// The first publish blocks the writer goroutine.
	q.publish([]queuedEvent{queued})
	select {
	case <-conn.writeStarted:
	case <-time.After(testTimeout):
		t.Fatal("follower writer did not start")
	}

	// A batch whose bytes exceed the follower's budget must not block the
	// publisher. Twenty 1 MiB frames are more than the 16 MiB default.
	big := queuedEvent{event: ev, data: make([]byte, 1<<20)}
	batch := make([]queuedEvent, 20)
	for i := range batch {
		batch[i] = big
	}
	published := make(chan struct{})
	go func() {
		q.publish(batch)
		close(published)
	}()
	select {
	case <-published:
	case <-time.After(testTimeout):
		t.Fatal("publish blocked on a stuck follower")
	}

	select {
	case <-f.done:
	case <-time.After(testTimeout):
		t.Fatal("stuck follower was not dropped")
	}

	// The final notice is written after the writer is unblocked.
	deadline := time.Now().Add(testTimeout)
	for {
		notice := false
		reader := bytes.NewReader(conn.bytes())
		for {
			op, payload, err := hook.ReadFrame(reader, hook.MaxHookPayload)
			if err != nil {
				break
			}
			if op == hook.FrameNotice && bytes.Contains(payload, []byte("dropped")) {
				notice = true
			}
		}
		if notice {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("dropped follower never received a final notice")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A follower that reads normally must survive a single publish batch. Before
// the buffer was sized from eventBatchSize, a 500-event batch overflowed the
// 256-frame buffer and dropped every follower, however fast it read.
func TestFollowerSurvivesOnePublishBatch(t *testing.T) {
	q := newEventQueue(io.Discard, discardSink{}, 0, 0)

	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	f := newFollower(server, 0)
	q.addFollower(f)
	go f.run()
	t.Cleanup(f.stop)

	batch := make([]queuedEvent, 0, eventBatchSize)
	for i := 0; i < eventBatchSize; i++ {
		ev := testEvent(map[string]any{"seq": i})
		ev.ID = fmt.Sprintf("event-%04d", i)
		data, err := encodeEvent(ev)
		if err != nil {
			t.Fatalf("encodeEvent(%d): %v", i, err)
		}
		batch = append(batch, queuedEvent{event: ev, data: data})
	}

	// publish queues the whole batch without the follower draining; the
	// buffer must accept all of it.
	q.publish(batch)

	q.mu.Lock()
	remaining := len(q.followers)
	q.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("followers after one batch = %d, want 1", remaining)
	}
	if f.dropped.Load() {
		t.Fatal("follower was dropped by one publish batch")
	}

	for i := 0; i < eventBatchSize; i++ {
		op, payload := readFollowerFrame(t, client)
		if op != hook.FrameEvent {
			t.Fatalf("frame %d op = %d, want event", i, op)
		}
		var ev event.Event
		if err := json.Unmarshal(payload, &ev); err != nil {
			t.Fatalf("decode event %d: %v", i, err)
		}
		if want := fmt.Sprintf("event-%04d", i); ev.ID != want {
			t.Fatalf("event %d id = %q, want %q", i, ev.ID, want)
		}
	}
}

// A follower that never reads is still dropped once its byte budget
// overflows, and the queue must go on storing events for everyone else.
func TestNonReadingFollowerDroppedQueueKeepsStoring(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 0, 0)

	conn := newBlockingConn()
	f := newFollower(conn, 0)
	q.addFollower(f)
	go f.run()
	t.Cleanup(f.stop)

	// Large events fill the follower's byte budget while its writer is
	// blocked, so the byte limit (not a frame count) is what drops it.
	const total = 300
	prompt := strings.Repeat("a", 64<<10)
	for i := 0; i < total; i++ {
		if err := q.enqueue(testEvent(map[string]any{"prompt": prompt})); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	q.flush(context.Background())

	select {
	case <-f.done:
	case <-time.After(testTimeout):
		t.Fatal("non-reading follower was not dropped")
	}
	if !f.dropped.Load() {
		t.Error("follower was removed without being marked dropped")
	}
	if !bytes.Contains(conn.bytes(), []byte("dropped: follower is too slow")) {
		t.Error("dropped follower never received the slow-follower notice")
	}

	// The queue stores before publishing, so every event reaches the sink
	// even though the follower was dropped part-way through the drain.
	if stored := sink.all(); len(stored) != total {
		t.Fatalf("sink stored %d events, want %d", len(stored), total)
	}
}

func TestPartialHookFrameRecordsIncompleteGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	conn := dialEvents(t, runtimeDir)
	// A header for a 1024-byte payload, then only a few payload bytes. The
	// hook's deadline can cut a write short like this.
	header := []byte{hook.FrameHook, 0, 0, 4, 0}
	if _, err := conn.Write(header); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := conn.Write([]byte("partial")); err != nil {
		t.Fatalf("write partial payload: %v", err)
	}
	_ = conn.Close()

	events := sink.waitFor(t, 1)
	var gap *event.Event
	for i := range events {
		if events[i].Kind == event.KindGap {
			gap = &events[i]
			break
		}
	}
	if gap == nil {
		t.Fatalf("cut-off hook frame produced no gap: %+v", events)
	}
	if reason, _ := gap.Data["reason"].(string); reason != "incomplete" {
		t.Errorf("gap reason = %q, want incomplete", reason)
	}
	if dropped, ok := gap.Data["dropped"].(int); !ok || dropped != 1 {
		t.Errorf("gap dropped = %v (%T), want 1", gap.Data["dropped"], gap.Data["dropped"])
	}
}

func TestZeroByteConnectionDoesNotRecordGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
	})

	conn := dialEvents(t, runtimeDir)
	_ = conn.Close()

	// The handler's log line proves it saw the clean EOF; a zero-byte
	// connection must not be recorded as a loss.
	waitForLog(t, log, "read frame")
	if got := sink.all(); len(got) != 0 {
		t.Fatalf("zero-byte connection recorded %d events: %+v", len(got), got)
	}
}
