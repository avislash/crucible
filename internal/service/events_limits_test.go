package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/adapter/claude"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
)

type recordingLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *recordingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *recordingLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func testEvent(data map[string]any) event.Event {
	return event.Event{
		V:       event.Version,
		TS:      event.NewTimestamp(time.Now()),
		Machine: "laptop",
		Session: event.CrucibleSession(testSessionID),
		Harness: "claude-code",
		Kind:    event.KindPrompt,
		Source:  "claude",
		Data:    data,
	}
}

func readFollowerFrame(t *testing.T, conn net.Conn) (byte, []byte) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	op, payload, err := hook.ReadFrame(conn, hook.MaxHookPayload)
	if err != nil {
		t.Fatalf("read follower frame: %v", err)
	}
	return op, payload
}

func TestQueueDoesNotHTMLEscapeEvents(t *testing.T) {
	var log recordingLog
	q := newEventQueue(&log, discardSink{}, 0, 0)

	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	f := newFollower(server, 0)
	q.addFollower(f)
	go f.run()
	t.Cleanup(f.stop)

	prompt := strings.Repeat("<", 12<<20)
	if err := q.enqueue(testEvent(map[string]any{"prompt": prompt})); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	q.flush(context.Background())

	op, payload := readFollowerFrame(t, client)
	if op != hook.FrameEvent {
		t.Fatalf("frame op = %d, want event", op)
	}
	var ev event.Event
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if _, omitted := ev.Data["omitted"]; omitted {
		t.Fatal("12 MiB < prompt was replaced by a placeholder")
	}
	if got, _ := ev.Data["prompt"].(string); got != prompt {
		t.Errorf("prompt length = %d, want %d", len(got), len(prompt))
	}
	if ev.ID == "" {
		t.Error("event has no id")
	}
	if f.dropped.Load() {
		t.Error("follower was dropped for a 12 MiB event")
	}
	if strings.Contains(log.String(), "too large") {
		t.Errorf("log says the event was too large:\n%s", log.String())
	}
}

func TestQueueOversizedEventSendsPlaceholder(t *testing.T) {
	var log recordingLog
	sink := &recordingSink{}
	q := newEventQueue(&log, sink, 0, 0)

	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	f := newFollower(server, 0)
	q.addFollower(f)
	go f.run()
	t.Cleanup(f.stop)

	prompt := strings.Repeat("<", 17<<20)
	if err := q.enqueue(testEvent(map[string]any{"prompt": prompt})); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	q.flush(context.Background())

	op, payload := readFollowerFrame(t, client)
	if op != hook.FrameEvent {
		t.Fatalf("frame op = %d, want event", op)
	}
	var ev event.Event
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatalf("decode placeholder: %v", err)
	}
	if ev.ID == "" {
		t.Error("placeholder has no id")
	}
	if ev.Kind != event.KindPrompt || ev.Session != event.CrucibleSession(testSessionID) {
		t.Errorf("placeholder id/kind/session = %q/%q/%q", ev.ID, ev.Kind, ev.Session)
	}
	if got := ev.Data["omitted"]; got != "too large" {
		t.Errorf("data.omitted = %v, want \"too large\"", got)
	}
	bytesValue, ok := ev.Data["bytes"].(float64)
	if !ok || bytesValue <= float64(hook.MaxHookPayload) {
		t.Errorf("data.bytes = %v, want more than %d", ev.Data["bytes"], hook.MaxHookPayload)
	}
	if f.dropped.Load() {
		t.Error("follower was dropped instead of receiving a placeholder")
	}
	if !strings.Contains(log.String(), "too large") {
		t.Errorf("log does not mention the oversized event:\n%s", log.String())
	}

	// The sink gets the full event; only followers get the placeholder.
	full := sink.all()
	if len(full) != 1 {
		t.Fatalf("sink received %d events, want the full event", len(full))
	}
	if _, omitted := full[0].Data["omitted"]; omitted {
		t.Fatal("sink received the placeholder instead of the full event")
	}
	if got, _ := full[0].Data["prompt"].(string); got != prompt {
		t.Errorf("sink prompt length = %d, want %d", len(got), len(prompt))
	}
}

func TestQueuePendingEventLimitRecordsGap(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 2, 1<<20)

	ev1 := testEvent(map[string]any{"prompt": "one"})
	ev2 := testEvent(map[string]any{"prompt": "two"})
	ev3 := testEvent(map[string]any{"prompt": "three"})
	for _, ev := range []event.Event{ev1, ev2, ev3} {
		if err := q.enqueue(ev); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	q.flush(context.Background())

	events := sink.all()
	if len(events) != 3 {
		t.Fatalf("sink received %d events, want 3", len(events))
	}
	if events[0].Kind != event.KindGap {
		t.Fatalf("first event kind = %q, want gap", events[0].Kind)
	}
	if events[1].Kind == event.KindGap || events[2].Kind == event.KindGap {
		t.Errorf("extra gap in batch: %q, %q, %q", events[0].Kind, events[1].Kind, events[2].Kind)
	}
	gap := events[0]
	if got := gap.Data["dropped"]; got != 1 {
		t.Errorf("gap dropped = %v, want 1", got)
	}
	if got := gap.Data["reason"]; got != "queue" {
		t.Errorf("gap reason = %v, want queue", got)
	}
	if gap.Session != ev1.Session {
		t.Errorf("gap session = %q, want %q", gap.Session, ev1.Session)
	}
	from, ok := gap.Data["from"].(event.Timestamp)
	if !ok || !from.Equal(ev1.TS.Time) {
		t.Errorf("gap from = %v, want %v", gap.Data["from"], ev1.TS)
	}
	to, ok := gap.Data["to"].(event.Timestamp)
	if !ok || !to.Equal(ev1.TS.Time) {
		t.Errorf("gap to = %v, want %v", gap.Data["to"], ev1.TS)
	}
}

func TestQueuePendingByteLimitRecordsGap(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 100, 512)

	ev := testEvent(map[string]any{"prompt": strings.Repeat("a", 1024)})
	if err := q.enqueue(ev); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	q.flush(context.Background())

	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("sink received %d events, want the gap only", len(events))
	}
	gap := events[0]
	if gap.Kind != event.KindGap {
		t.Fatalf("kind = %q, want gap", gap.Kind)
	}
	if got := gap.Data["dropped"]; got != 1 {
		t.Errorf("gap dropped = %v, want 1", got)
	}
	if gap.Session != ev.Session {
		t.Errorf("gap session = %q, want %q", gap.Session, ev.Session)
	}
}

func TestRequestByteLimitClosesConnection(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, func(cfg *Config) {
		// A frame above the 1 MiB exemption is reserved in 64 KiB chunks. The
		// second chunk must be refused.
		cfg.RequestByteLimit = 64 << 10
	})

	conn := dialEvents(t, runtimeDir)
	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"UserPromptSubmit","prompt":"` +
		strings.Repeat("a", 1<<20) + `"}`)
	payload, err := hook.EncodeHookPayload(hook.Payload{}, raw)
	if err != nil {
		t.Fatalf("EncodeHookPayload: %v", err)
	}
	if len(payload) <= 1<<20 {
		t.Fatalf("test payload is %d bytes, want more than the 1 MiB exemption", len(payload))
	}

	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- hook.WriteFrame(conn, hook.FrameHook, payload)
	}()
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err == nil {
		t.Fatal("service acked a request over the in-flight byte limit")
	} else if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		// The service closes without reading the whole body; the kernel may
		// report a reset rather than EOF because data was left unread.
		t.Fatalf("read error = %v, want EOF or connection reset with no ack", err)
	}
	if writeErr := <-writeDone; writeErr != nil {
		// The service may close before the whole frame is written.
		t.Logf("hook frame write ended: %v", writeErr)
	}
}

func TestRequestReadTimeoutClosesConnection(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.RequestReadTimeout = 100 * time.Millisecond
	})

	conn := dialEvents(t, runtimeDir)
	// A header for a 1024-byte payload, but no payload follows.
	header := []byte{hook.FrameHook, 0, 0, 4, 0}
	if _, err := conn.Write(header); err != nil {
		t.Fatalf("write partial frame: %v", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err == nil {
		t.Fatal("service acked a partial frame")
	} else if !errors.Is(err, io.EOF) {
		t.Fatalf("read error = %v, want EOF after the request read timeout", err)
	}
}

func TestFollowerByteLimitDeliversSmallEvent(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, func(cfg *Config) {
		// A limit below one maximum frame is raised, so a small event must be
		// delivered rather than dropping the follower.
		cfg.FollowerByteLimit = 1
	})

	follow := dialEvents(t, runtimeDir)
	if err := hook.WriteFrame(follow, hook.FrameFollow, nil); err != nil {
		t.Fatalf("write follow frame: %v", err)
	}

	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"UserPromptSubmit","prompt":"` +
		strings.Repeat("a", 2048) + `"}`)
	ev := sendHookUntilFollowed(t, runtimeDir, hook.Payload{}, raw, follow)
	if got, _ := ev.Data["prompt"].(string); got != strings.Repeat("a", 2048) {
		t.Errorf("prompt length = %d, want 2048", len(got))
	}
}

func TestFollowerByteLimitAllowsOneMaxFrame(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	f := newFollower(server, 1)
	t.Cleanup(f.stop)

	if !f.trySend(hook.FrameEvent, make([]byte, hook.MaxHookPayload)) {
		t.Fatal("one maximum frame was rejected by the follower byte limit")
	}
}

func TestFollowerByteLimitDropsSecondMaxFrame(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	f := newFollower(server, 0)
	t.Cleanup(f.stop)

	payload := make([]byte, hook.MaxHookPayload)
	if !f.trySend(hook.FrameEvent, payload) {
		t.Fatal("first maximum frame was rejected")
	}
	if f.trySend(hook.FrameEvent, payload) {
		t.Fatal("second maximum frame was accepted past the follower byte limit")
	}
}

// latencyChecksEnabled gates wall-clock bounds that are only meaningful on an
// unloaded machine. Set CRUCIBLE_LATENCY_TESTS=1 to run them.
func latencyChecksEnabled() bool {
	return os.Getenv("CRUCIBLE_LATENCY_TESTS") == "1"
}

func sendHookDuration(t *testing.T, runtimeDir string, meta hook.Payload, raw []byte) time.Duration {
	t.Helper()
	conn := dialEvents(t, runtimeDir)
	payload, err := hook.EncodeHookPayload(meta, raw)
	if err != nil {
		t.Fatalf("EncodeHookPayload: %v", err)
	}
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}

	start := time.Now()
	if err := hook.WriteFrame(conn, hook.FrameHook, payload); err != nil {
		t.Fatalf("write hook frame: %v", err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		t.Fatalf("read ack: %v", err)
	}
	elapsed := time.Since(start)
	if ack[0] != hook.Ack {
		t.Fatalf("ack = %d, want %d", ack[0], hook.Ack)
	}
	return elapsed
}

func TestHookAckDoesNotWaitForConversion(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}

	release := make(chan struct{})
	var releaseOnce sync.Once
	started := make(chan struct{}, 1)
	original := convertHook
	convertHook = func(raw []byte, ctx claude.Context) (claude.Result, error) {
		started <- struct{}{}
		<-release
		return original(raw, ctx)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		convertHook = original
	})
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"UserPromptSubmit","prompt":"` +
		strings.Repeat("a", 4<<20) + `"}`)
	acked := make(chan error, 1)
	go func() {
		acked <- sendHookResult(runtimeDir, hook.Payload{}, raw)
	}()

	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("conversion did not start")
	}

	// The hook must be acked while conversion is still blocked. The release
	// is held until after the ack is observed, so an implementation that waits
	// for conversion fails by timing out rather than by exceeding a tight
	// wall-clock bound.
	select {
	case err := <-acked:
		if err != nil {
			t.Fatalf("hook ack while conversion was blocked: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("hook was not acked while conversion was blocked")
	}
	releaseOnce.Do(func() { close(release) })

	events := sink.waitFor(t, 1)
	if events[0].Kind != event.KindPrompt {
		t.Errorf("kind = %q, want prompt", events[0].Kind)
	}
}

func TestLargeEventOrderAndIDs(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)

	follow := dialEvents(t, runtimeDir)
	if err := hook.WriteFrame(follow, hook.FrameFollow, nil); err != nil {
		t.Fatalf("write follow frame: %v", err)
	}
	// Confirm the follower is registered before measuring the large event's
	// ack. The probe event is discarded; the real sequence follows.
	sendHookUntilFollowed(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "session_start.json"), follow)

	bigPrompt := strings.Repeat("a", 4<<20)
	bigRaw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"UserPromptSubmit","prompt":"` +
		bigPrompt + `"}`)
	// The latency bound is opt-in: on a loaded machine the ack time depends on
	// scheduling, while the ordering and ID checks below are the real contract.
	if elapsed := sendHookDuration(t, runtimeDir, hook.Payload{}, bigRaw); latencyChecksEnabled() && elapsed > 200*time.Millisecond {
		t.Errorf("large hook ack took %v", elapsed)
	}
	sendHook(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "session_start.json"))
	sendHook(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "stop.json"))

	first := readEvent(t, follow)
	second := readEvent(t, follow)
	third := readEvent(t, follow)

	if first.Kind != event.KindPrompt || second.Kind != event.KindSessionStart || third.Kind != event.KindTurnEnd {
		t.Fatalf("kinds = %q, %q, %q, want prompt, session.start, turn.end", first.Kind, second.Kind, third.Kind)
	}
	if got, _ := first.Data["prompt"].(string); got != bigPrompt {
		t.Errorf("first prompt length = %d, want %d", len(got), len(bigPrompt))
	}
	if first.ID >= second.ID || second.ID >= third.ID {
		t.Errorf("ids are not increasing: %q, %q, %q", first.ID, second.ID, third.ID)
	}
}

func TestServiceValidatesEvents(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}

	original := convertHook
	convertHook = func([]byte, claude.Context) (claude.Result, error) {
		return claude.Result{
			HookEventName: "SessionStart",
			Event: &event.Event{
				V:       event.Version,
				TS:      event.NewTimestamp(time.Now()),
				Machine: "laptop",
				Session: "", // invalid on purpose
				Harness: "claude-code",
				Kind:    event.KindSessionStart,
				Source:  "claude",
				Data:    map[string]any{"cwd": "/home/user/project"},
			},
		}, nil
	}
	t.Cleanup(func() { convertHook = original })
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
	})

	sendHook(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "session_start.json"))

	// The invalid event itself is not enqueued; the drop is recorded as one
	// rejected gap.
	events := sink.waitFor(t, 1)
	gap := events[0]
	if gap.Kind != event.KindGap || gap.Data["reason"] != "rejected" || gap.Data["dropped"] != 1 {
		t.Fatalf("invalid event produced %+v, want one rejected gap", gap)
	}
	if !strings.Contains(log.String(), "invalid") {
		t.Errorf("log does not report the invalid event:\n%s", log.String())
	}
}

func TestServiceLogsMalformedJSONWithoutPayload(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	log := &recordingLog{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Log = log })

	fakeKey := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 40)
	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"UserPromptSubmit","prompt":"` + fakeKey)
	sendHook(t, runtimeDir, hook.Payload{}, raw)

	deadline := time.Now().Add(testTimeout)
	for !strings.Contains(log.String(), "not valid JSON") {
		if time.Now().After(deadline) {
			t.Fatalf("log does not report malformed JSON:\n%s", log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if strings.Contains(log.String(), fakeKey) {
		t.Errorf("log contains payload bytes:\n%s", log.String())
	}
}

func TestServiceCapsAndRedactsTarget(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	fakeKey := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 40)
	toolName := fakeKey + strings.Repeat("x", 200)
	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"PreToolUse","tool_name":"` +
		toolName + `","tool_input":{"command":"ls"}}`)
	sendHook(t, runtimeDir, hook.Payload{}, raw)

	ev := sink.waitFor(t, 1)[0]
	if len(ev.Target) > targetLimit {
		t.Errorf("target length = %d, want at most %d", len(ev.Target), targetLimit)
	}
	if strings.Contains(ev.Target, fakeKey) {
		t.Errorf("target contains the secret: %q", ev.Target)
	}
	if !strings.HasPrefix(ev.Target, "[redacted:anthropic]") {
		t.Errorf("target = %q, want it redacted", ev.Target)
	}
}

func TestServiceClampsHookTime(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	old := time.Now().Add(-time.Hour)
	oldMeta := hook.Payload{Time: old.UTC().Format(time.RFC3339Nano)}
	before := time.Now()
	sendHook(t, runtimeDir, oldMeta, loadHookFixture(t, "session_start.json"))
	clamped := sink.waitFor(t, 1)[0]
	after := time.Now()
	if clamped.TS.Before(before.Add(-time.Second)) || clamped.TS.After(after.Add(time.Second)) {
		t.Errorf("clamped ts = %v, want the service clock between %v and %v", clamped.TS.Time, before, after)
	}
	if got := clamped.Data["hook_time"]; got != oldMeta.Time {
		t.Errorf("hook_time = %v, want the original %q", got, oldMeta.Time)
	}

	recent := time.Now().Add(-time.Minute)
	recentMeta := hook.Payload{Time: recent.UTC().Format(time.RFC3339Nano)}
	sendHook(t, runtimeDir, recentMeta, loadHookFixture(t, "session_start.json"))
	kept := sink.waitFor(t, 2)[1]
	if want := event.NewTimestamp(recent); !kept.TS.Equal(want.Time) {
		t.Errorf("ts = %v, want the supplied %v", kept.TS.Time, want.Time)
	}
	if _, ok := kept.Data["hook_time"]; ok {
		t.Errorf("hook_time was stored for a time within the skew: %v", kept.Data["hook_time"])
	}
}

func TestHarnessPIDZeroIsNotCached(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	writeSessionMeta(t, runtimeDir, testSessionID, 0)
	meta := hook.Payload{
		CrucibleSessionID: testSessionID,
		Ancestors:         []claude.Ancestor{{PID: os.Getpid(), Command: "claude"}},
	}
	sendHook(t, runtimeDir, meta, loadHookFixture(t, "session_start.json"))
	first := sink.waitFor(t, 1)[0]
	parent := event.CrucibleSession(testSessionID)
	if first.Session != event.ClaudeSession("00000000-0000-4000-8000-000000000000") {
		t.Errorf("first session = %q, want a cc_ child", first.Session)
	}
	if first.ParentSession == nil || *first.ParentSession != parent {
		t.Errorf("first parent = %v, want %q", first.ParentSession, parent)
	}

	writeSessionMeta(t, runtimeDir, testSessionID, os.Getpid())
	sendHook(t, runtimeDir, meta, loadHookFixture(t, "session_start.json"))
	second := sink.waitFor(t, 2)[1]
	if second.Session != event.CrucibleSession(testSessionID) {
		t.Errorf("second session = %q, want %q (zero harness PID was cached?)", second.Session, event.CrucibleSession(testSessionID))
	}
	if second.ParentSession != nil {
		t.Errorf("second parent = %q, want nil", *second.ParentSession)
	}
}

func TestTruncatedHookUsesOnlyTopLevelFields(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	// The nested tool_input has a different session and an unknown hook name.
	// A regex scan would pick those first; the streaming decoder must skip the
	// nested value and use only the top-level fields.
	raw := []byte(`{"tool_input":{"session_id":"11111111-1111-4111-8111-111111111111","hook_event_name":"Notification"},"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"SessionStart","prompt":"` +
		strings.Repeat("x", 16))
	sendHook(t, runtimeDir, hook.Payload{Truncated: true}, raw)

	ev := sink.waitFor(t, 1)[0]
	if got := ev.Data["claude_session_id"]; got != "00000000-0000-4000-8000-000000000000" {
		t.Errorf("claude_session_id = %v, want the top-level value", got)
	}
	if ev.Session != event.ClaudeSession("00000000-0000-4000-8000-000000000000") {
		t.Errorf("session = %q, want the top-level session", ev.Session)
	}
	if ev.Kind != event.KindSessionStart {
		t.Errorf("kind = %q, want session.start", ev.Kind)
	}
	if ev.Data["truncated"] != true {
		t.Errorf("truncated = %v, want true", ev.Data["truncated"])
	}
}

func TestQueueGapMergesAndCountsAllLosses(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 5, 1<<30)

	items := make([]event.Event, 100)
	for i := range items {
		items[i] = testEvent(map[string]any{"prompt": fmt.Sprintf("p%d", i)})
	}
	for i := range items {
		if err := q.enqueue(items[i]); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	q.mu.Lock()
	oldIDs := make([]string, len(q.pending))
	for i := range q.pending {
		oldIDs[i] = q.pending[i].event.ID
	}
	q.mu.Unlock()
	q.flush(context.Background())

	got := sink.all()
	if len(got) != 6 {
		t.Fatalf("sink received %d events, want one gap plus five survivors", len(got))
	}
	gap := got[0]
	if gap.Kind != event.KindGap {
		t.Fatalf("first event kind = %q, want gap", gap.Kind)
	}
	if gotDropped := gap.Data["dropped"]; gotDropped != 95 {
		t.Errorf("gap dropped = %v, want 95", gotDropped)
	}
	if gotReason := gap.Data["reason"]; gotReason != "queue" {
		t.Errorf("gap reason = %v, want queue", gotReason)
	}
	if gap.Session != items[0].Session {
		t.Errorf("gap session = %q, want %q", gap.Session, items[0].Session)
	}
	from, ok := gap.Data["from"].(event.Timestamp)
	if !ok || !from.Equal(items[0].TS.Time) {
		t.Errorf("gap from = %v, want %v", gap.Data["from"], items[0].TS)
	}
	to, ok := gap.Data["to"].(event.Timestamp)
	if !ok || !to.Equal(items[94].TS.Time) {
		t.Errorf("gap to = %v, want %v", gap.Data["to"], items[94].TS)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Kind == event.KindGap {
			t.Errorf("event %d is another gap", i)
		}
		if want := fmt.Sprintf("p%d", 94+i); got[i].Data["prompt"] != want {
			t.Errorf("survivor %d prompt = %v, want %s", i, got[i].Data["prompt"], want)
		}
	}
}

func TestTinyHookIsExemptFromInFlightLimit(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	svc := startTestService(t, runtimeDir, func(cfg *Config) {
		// The two stalled frames below hold this entire budget: each sends
		// one 64 KiB chunk and stalls while the server reserves the next one,
		// so each holds 128 KiB and together they hold 256 KiB.
		cfg.RequestByteLimit = 256 << 10
		cfg.Sink = sink
	})

	var stalled []net.Conn
	for i := 0; i < 2; i++ {
		conn := dialEvents(t, runtimeDir)
		frame := make([]byte, 5+64<<10)
		frame[0] = hook.FrameHook
		binary.BigEndian.PutUint32(frame[1:], 16<<20)
		if _, err := conn.Write(frame); err != nil {
			t.Fatalf("write stalled frame: %v", err)
		}
		stalled = append(stalled, conn)
	}

	// Wait for both handlers to reserve their two chunks rather than sleeping.
	deadline := time.Now().Add(testTimeout)
	for {
		svc.requestBytes.mu.Lock()
		used := svc.requestBytes.used
		svc.requestBytes.mu.Unlock()
		if used == 256<<10 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("in-flight bytes = %d, want %d", used, 256<<10)
		}
		time.Sleep(time.Millisecond)
	}

	// The budget is full, but this hook is below requestLimitThreshold and
	// must bypass the limiter. With the threshold changed to 0 it would be
	// refused.
	sendHook(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "session_start.json"))
	events := sink.waitFor(t, 1)
	if events[0].Kind != event.KindSessionStart {
		t.Errorf("tiny hook kind = %q, want session.start", events[0].Kind)
	}
	for _, conn := range stalled {
		_ = conn.Close()
	}
}

func TestLimitRefusalRecordsGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.RequestByteLimit = 64 << 10
		cfg.Sink = sink
		cfg.Log = log
	})

	conn := dialEvents(t, runtimeDir)
	header := make([]byte, 5)
	header[0] = hook.FrameHook
	binary.BigEndian.PutUint32(header[1:], hook.MaxHookPayload)
	if _, err := conn.Write(header); err != nil {
		t.Fatalf("write header: %v", err)
	}
	chunk := make([]byte, 64<<10)
	if _, err := conn.Write(chunk); err != nil {
		t.Fatalf("write first chunk: %v", err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(testTimeout))
	_, _ = conn.Write(chunk)

	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err == nil {
		t.Fatal("service acked a hook refused by the in-flight limit")
	}

	events := sink.waitFor(t, 1)
	gap := events[0]
	if gap.Kind != event.KindGap {
		t.Fatalf("kind = %q, want gap", gap.Kind)
	}
	if got := gap.Data["reason"]; got != "limit" {
		t.Errorf("gap reason = %v, want limit", got)
	}
	if got := gap.Data["dropped"]; got != 1 {
		t.Errorf("gap dropped = %v, want 1", got)
	}
	if gap.Session != "" {
		t.Errorf("gap session = %q, want empty (a refused hook was never read)", gap.Session)
	}
	if gap.Machine != "laptop" {
		t.Errorf("gap machine = %q, want laptop", gap.Machine)
	}
	if !strings.Contains(log.String(), "refused hook") {
		t.Errorf("log does not report the refused hook:\n%s", log.String())
	}
}

func TestShutdownDrainsAckedHooks(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}

	release := make(chan struct{})
	var releaseOnce sync.Once
	var first sync.Once
	original := convertHook
	convertHook = func(raw []byte, ctx claude.Context) (claude.Result, error) {
		first.Do(func() { <-release })
		return original(raw, ctx)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		convertHook = original
	})

	svc := New(Config{
		RuntimeDir: runtimeDir,
		Log:        io.Discard,
		Machine:    "laptop",
		Sink:       sink,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		done <- svc.Run(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		releaseOnce.Do(func() { close(release) })
		select {
		case <-stopped:
		case <-time.After(testTimeout):
		}
		cleanupSessions(t, runtimeDir)
	})
	waitForSocket(t, hook.EventsSocketPath(runtimeDir))

	const burst = 20
	for i := 0; i < burst; i++ {
		sendHook(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "session_start.json"))
	}
	cancel()
	releaseOnce.Do(func() { close(release) })

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("service Run: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("service did not stop")
	}
	events := sink.all()
	if len(events) != burst {
		t.Fatalf("sink received %d acked events, want %d", len(events), burst)
	}
}

func TestQueueDoesNotEncodeUnderLock(t *testing.T) {
	q := newEventQueue(io.Discard, discardSink{}, 0, 0)

	blocked := make(chan struct{})
	release := make(chan struct{})
	var blockedOnce, releaseOnce sync.Once
	original := encodeQueuedEvent
	encodeQueuedEvent = func(e event.Event) ([]byte, error) {
		blockedOnce.Do(func() { close(blocked) })
		<-release
		return original(e)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		encodeQueuedEvent = original
	})

	go func() {
		_ = q.enqueue(testEvent(map[string]any{"prompt": "x"}))
	}()
	select {
	case <-blocked:
	case <-time.After(testTimeout):
		t.Fatal("event encoding did not start")
	}

	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	f := newFollower(server, 0)
	t.Cleanup(f.stop)
	added := make(chan struct{})
	go func() {
		q.addFollower(f)
		close(added)
	}()
	select {
	case <-added:
	case <-time.After(testTimeout):
		t.Fatal("queue lock was held while JSON-encoding an event")
	}
	releaseOnce.Do(func() { close(release) })
}

func TestAckWaitsForWorkerHandoff(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	release := make(chan struct{})
	var releaseOnce sync.Once
	original := convertHook
	convertHook = func(raw []byte, ctx claude.Context) (claude.Result, error) {
		<-release
		return original(raw, ctx)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		convertHook = original
	})
	startTestService(t, runtimeDir, nil)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	// The worker takes one frame and blocks in conversion; the channel holds
	// hookFrameBuffer more; the next hook's handler must block before acking.
	for i := 0; i < hookFrameBuffer+1; i++ {
		sendHook(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "session_start.json"))
	}

	conn := dialEvents(t, runtimeDir)
	payload, err := hook.EncodeHookPayload(hook.Payload{}, loadHookFixture(t, "session_start.json"))
	if err != nil {
		t.Fatalf("EncodeHookPayload: %v", err)
	}
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- hook.WriteFrame(conn, hook.FrameHook, payload)
	}()

	var ack [1]byte
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	if _, err := io.ReadFull(conn, ack[:]); err == nil {
		t.Fatal("hook was acked before its frame entered the worker channel")
	}

	releaseOnce.Do(func() { close(release) })
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		t.Fatalf("hook was not acked after the worker accepted its frame: %v", err)
	}
	if writeErr := <-writeDone; writeErr != nil {
		// The service may close before the whole frame is written.
		t.Logf("hook frame write ended: %v", writeErr)
	}
}

func TestQueueGapIDMatchesPlacement(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 2, 1<<30)

	items := make([]event.Event, 5)
	for i := range items {
		items[i] = testEvent(map[string]any{"prompt": fmt.Sprintf("p%d", i)})
	}
	for i := range items {
		if err := q.enqueue(items[i]); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	q.mu.Lock()
	oldIDs := make([]string, len(q.pending))
	for i := range q.pending {
		oldIDs[i] = q.pending[i].event.ID
	}
	q.mu.Unlock()
	q.flush(context.Background())

	got := sink.all()
	if len(got) != 3 {
		t.Fatalf("sink received %d events, want a gap and two survivors", len(got))
	}
	gap := got[0]
	if gap.Kind != event.KindGap {
		t.Fatalf("first event kind = %q, want gap", gap.Kind)
	}
	if gap.ID >= got[1].ID || got[1].ID >= got[2].ID {
		t.Errorf("IDs do not match store order: gap %q, survivors %q, %q", gap.ID, got[1].ID, got[2].ID)
	}
	for _, id := range oldIDs {
		if gap.ID <= id {
			t.Errorf("gap ID %q is not after the enqueue-time IDs (dropped IDs may be reused)", gap.ID)
		}
	}
	for _, ev := range got[1:] {
		if ev.ID == gap.ID {
			t.Errorf("gap reused a survivor's ID %q", gap.ID)
		}
	}
}

// TestInvalidGapEventIsRepairedNotDropped checks that a gap record whose
// metadata fails validation is repaired and stored, not silently discarded.
func TestInvalidGapEventIsRepairedNotDropped(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 0, 0)
	now := time.Now()
	q.mu.Lock()
	q.queueGap = gapRecord{
		reason:  "bogus",
		count:   7,
		first:   now.Add(-time.Minute),
		last:    now,
		session: "not-a-session",
		machine: "",
		harness: "",
		source:  "",
	}
	q.mu.Unlock()

	q.flush(context.Background())

	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("sink received %d events, want one repaired gap", len(events))
	}
	gap := events[0]
	if gap.Kind != event.KindGap {
		t.Fatalf("kind = %q, want gap", gap.Kind)
	}
	if got := gap.Data["dropped"]; got != 7 {
		t.Errorf("gap dropped = %v, want 7 (the loss must survive repair)", got)
	}
	reason, _ := gap.Data["reason"].(string)
	if !event.ValidGapReason(reason) {
		t.Errorf("gap reason = %q, want a valid reason", reason)
	}
	if gap.Machine != "unknown" {
		t.Errorf("gap machine = %q, want unknown", gap.Machine)
	}
	if gap.Session != "" {
		t.Errorf("gap session = %q, want empty after an invalid session", gap.Session)
	}
	if gap.Harness != "crucible" || gap.Source != "crucible" {
		t.Errorf("gap harness/source = %q/%q, want crucible/crucible", gap.Harness, gap.Source)
	}
	wantFrom := event.NewTimestamp(now.Add(-time.Minute))
	from, ok := gap.Data["from"].(event.Timestamp)
	if !ok || !from.Equal(wantFrom.Time) {
		t.Errorf("gap from = %v, want the original first time %v", gap.Data["from"], wantFrom)
	}
}

// gatedConn blocks its first write until gate is closed, so a follower's writer
// can be held while several publish batches queue behind it.
type gatedConn struct {
	net.Conn
	gate chan struct{}
	once sync.Once
}

func (c *gatedConn) Write(p []byte) (int, error) {
	c.once.Do(func() { <-c.gate })
	return c.Conn.Write(p)
}

// TestFollowerSurvivesBackToBackBatches checks that several full batches
// published back to back cannot drop a follower that is keeping up. The old
// fixed frame buffer of 1,000 frames dropped it on the third batch.
func TestFollowerSurvivesBackToBackBatches(t *testing.T) {
	q := newEventQueue(io.Discard, discardSink{}, 0, 0)

	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	gate := make(chan struct{})
	f := newFollower(&gatedConn{Conn: server, gate: gate}, 0)
	q.addFollower(f)
	go f.run()
	t.Cleanup(f.stop)

	batch := make([]queuedEvent, eventBatchSize)
	for i := range batch {
		ev := testEvent(map[string]any{"seq": i})
		ev.ID = fmt.Sprintf("event-%04d", i)
		data, err := encodeEvent(ev)
		if err != nil {
			t.Fatalf("encodeEvent(%d): %v", i, err)
		}
		batch[i] = queuedEvent{event: ev, data: data}
	}

	// Three batches, 1,500 events, queued while the follower's writer is held.
	for i := 0; i < 3; i++ {
		q.publish(batch)
	}

	q.mu.Lock()
	remaining := len(q.followers)
	q.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("followers after back-to-back batches = %d, want 1", remaining)
	}
	if f.dropped.Load() {
		t.Fatal("a healthy follower was dropped by back-to-back batches")
	}

	close(gate)
	for i := 0; i < 3*eventBatchSize; i++ {
		op, payload := readFollowerFrame(t, client)
		if op != hook.FrameEvent {
			t.Fatalf("frame %d op = %d, want event", i, op)
		}
		var ev event.Event
		if err := json.Unmarshal(payload, &ev); err != nil {
			t.Fatalf("decode event %d: %v", i, err)
		}
		if want := fmt.Sprintf("event-%04d", i%eventBatchSize); ev.ID != want {
			t.Fatalf("event %d id = %q, want %q", i, ev.ID, want)
		}
	}
}

// TestEnqueuePanicReleasesQueueLock checks that a panic inside enqueue's locked
// region releases the queue lock, so the recover handler's addRejected call
// cannot deadlock.
func TestEnqueuePanicReleasesQueueLock(t *testing.T) {
	q := newEventQueue(io.Discard, discardSink{}, 0, 0)

	original := testEnqueuePanic
	testEnqueuePanic = func() { panic("test enqueue panic") }
	t.Cleanup(func() { testEnqueuePanic = original })

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("enqueue did not panic")
			}
		}()
		_ = q.enqueue(testEvent(map[string]any{"prompt": "x"}))
	}()

	done := make(chan struct{})
	go func() {
		q.addRejected("laptop", time.Now())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("queue lock remained held after a panic in enqueue")
	}
}

// TestFinalFlushStoresShutdownGap checks that the queue's shutdown flush stores
// a shutdown gap recorded while the service was stopping.
func TestFinalFlushStoresShutdownGap(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 0, 0)
	q.addShutdown("laptop", time.Now())
	// run waits for the worker before its final flush; no worker runs here.
	close(q.workerDone)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		q.run(ctx)
		close(done)
	}()
	cancel()

	select {
	case <-q.flushDone:
	case <-time.After(testTimeout):
		t.Fatal("queue did not perform its final flush")
	}
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("queue run did not return")
	}

	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("sink received %d events, want one shutdown gap", len(events))
	}
	assertGap(t, events[0], "shutdown", 1)
}

// TestTruncatedConversionFailureRecordsGap checks the rejected path when the
// truncated conversion itself fails.
func TestTruncatedConversionFailureRecordsGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}

	original := convertTruncatedHook
	convertTruncatedHook = func([]byte, string, string, claude.Context) (claude.Result, error) {
		return claude.Result{HookEventName: "SessionStart"}, errors.New("bad truncated input")
	}
	t.Cleanup(func() { convertTruncatedHook = original })

	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
	})

	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"SessionStart"`)
	sendHook(t, runtimeDir, hook.Payload{Truncated: true}, raw)

	gap := sink.waitFor(t, 1)[0]
	assertGap(t, gap, "rejected", 1)
	waitForLog(t, log, "truncated")
}

// TestTruncatedInvalidEventRecordsGap checks the rejected path when the
// truncated conversion returns an event that fails validation.
func TestTruncatedInvalidEventRecordsGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}

	original := convertTruncatedHook
	convertTruncatedHook = func([]byte, string, string, claude.Context) (claude.Result, error) {
		return claude.Result{
			HookEventName: "SessionStart",
			Event: &event.Event{
				V:       event.Version,
				TS:      event.NewTimestamp(time.Now()),
				Machine: "laptop",
				Session: "", // invalid on purpose
				Harness: "claude-code",
				Kind:    event.KindSessionStart,
				Source:  "claude",
				Data:    map[string]any{"cwd": "/home/user/project"},
			},
		}, nil
	}
	t.Cleanup(func() { convertTruncatedHook = original })

	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
	})

	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"SessionStart"`)
	sendHook(t, runtimeDir, hook.Payload{Truncated: true}, raw)

	gap := sink.waitFor(t, 1)[0]
	assertGap(t, gap, "rejected", 1)
	waitForLog(t, log, "invalid truncated")
}

func TestServiceCapsLongPlainTarget(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	toolName := strings.Repeat("x", 300)
	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"PreToolUse","tool_name":"` +
		toolName + `","tool_input":{"command":"ls"}}`)
	sendHook(t, runtimeDir, hook.Payload{}, raw)

	ev := sink.waitFor(t, 1)[0]
	if len(ev.Target) > targetLimit {
		t.Errorf("target length = %d, want at most %d after redaction", len(ev.Target), targetLimit)
	}
	if strings.Contains(ev.Target, toolName) {
		t.Errorf("target kept the full %d-byte name", len(toolName))
	}
}
