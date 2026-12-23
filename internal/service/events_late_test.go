package service

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/adapter/claude"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
)

// sendLate writes one late note frame. The service does not ack it, so the
// connection is closed without reading a reply.
func sendLate(t *testing.T, runtimeDir string, note hook.LateNote) {
	t.Helper()
	payload, err := hook.EncodeLateNote(note)
	if err != nil {
		t.Fatalf("EncodeLateNote: %v", err)
	}
	sendRawLate(t, runtimeDir, payload)
}

func sendRawLate(t *testing.T, runtimeDir string, payload []byte) {
	t.Helper()
	conn := dialEvents(t, runtimeDir)
	if err := hook.WriteFrame(conn, hook.FrameLate, payload); err != nil {
		t.Fatalf("write late frame: %v", err)
	}
}

func assertGap(t *testing.T, ev event.Event, reason string, dropped int) {
	t.Helper()
	if ev.Kind != event.KindGap {
		t.Fatalf("kind = %q, want gap", ev.Kind)
	}
	if got := ev.Data["reason"]; got != reason {
		t.Errorf("gap reason = %v, want %q", got, reason)
	}
	if got := ev.Data["dropped"]; got != dropped {
		t.Errorf("gap dropped = %v, want %d", got, dropped)
	}
	if ev.Machine != "laptop" {
		t.Errorf("gap machine = %q, want laptop", ev.Machine)
	}
	if ev.Harness != "crucible" || ev.Source != "crucible" {
		t.Errorf("gap harness/source = %q/%q, want crucible/crucible", ev.Harness, ev.Source)
	}
}

func TestLateFrameRecordsLateGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	noteTime := time.Now().Add(-time.Minute)
	sendLate(t, runtimeDir, hook.LateNote{
		Time:              noteTime.UTC().Format(time.RFC3339Nano),
		CrucibleSessionID: testSessionID,
		Stage:             hook.LateStageStdin,
	})

	gap := sink.waitFor(t, 1)[0]
	assertGap(t, gap, "late", 1)
	if gap.Session != event.CrucibleSession(testSessionID) {
		t.Errorf("gap session = %q, want %q", gap.Session, event.CrucibleSession(testSessionID))
	}
	want := event.NewTimestamp(noteTime)
	if from, ok := gap.Data["from"].(event.Timestamp); !ok || !from.Equal(want.Time) {
		t.Errorf("gap from = %v, want the note time %v", gap.Data["from"], want)
	}
	if to, ok := gap.Data["to"].(event.Timestamp); !ok || !to.Equal(want.Time) {
		t.Errorf("gap to = %v, want the note time %v", gap.Data["to"], want)
	}
}

func TestLateFrameStaleTimeFallsBackToNow(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	old := time.Now().Add(-time.Hour)
	before := time.Now()
	sendLate(t, runtimeDir, hook.LateNote{
		Time:  old.UTC().Format(time.RFC3339Nano),
		Stage: hook.LateStageAncestry,
	})

	gap := sink.waitFor(t, 1)[0]
	after := time.Now()
	assertGap(t, gap, "late", 1)
	if gap.Session != "" {
		t.Errorf("gap session = %q, want empty for a note without a session", gap.Session)
	}
	from, ok := gap.Data["from"].(event.Timestamp)
	if !ok {
		t.Errorf("gap from = %v, want the service clock, not the stale note time", gap.Data["from"])
	} else {
		if from.Before(old.Add(time.Minute)) {
			t.Errorf("gap from = %v, want the service clock, not the stale note time", gap.Data["from"])
		}
		if from.Before(before.Add(-time.Second)) || from.After(after.Add(time.Second)) {
			t.Errorf("gap from = %v, want a service clock time between %v and %v", from.Time, before, after)
		}
	}
}

// TestLateGapsFromDifferentSessionsAreMachineLevel checks that late notes from
// two different sessions merge into one machine-level gap rather than being
// attributed to whichever session arrived first.
func TestLateGapsFromDifferentSessionsAreMachineLevel(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 0, 0)
	now := time.Now()
	q.addLate(now, "laptop", event.CrucibleSession(testSessionID))
	q.addLate(now.Add(time.Second), "laptop", event.CrucibleSession("fedcba9876543210"))
	q.flush(context.Background())

	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("sink received %d events, want one merged late gap", len(events))
	}
	assertGap(t, events[0], "late", 2)
	if events[0].Session != "" {
		t.Errorf("gap session = %q, want empty for notes from different sessions", events[0].Session)
	}
}

// TestLateGapsFromSameSessionKeepSession checks that a merged record keeps its
// session when every late note names the same one.
func TestLateGapsFromSameSessionKeepSession(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 0, 0)
	now := time.Now()
	session := event.CrucibleSession(testSessionID)
	q.addLate(now, "laptop", session)
	q.addLate(now.Add(time.Second), "laptop", session)
	q.flush(context.Background())

	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("sink received %d events, want one merged late gap", len(events))
	}
	assertGap(t, events[0], "late", 2)
	if events[0].Session != session {
		t.Errorf("gap session = %q, want %q", events[0].Session, session)
	}
}

// TestLateGapKeepsMinAndMaxTimes checks that out-of-order late notes (their
// time comes from the hook) leave first at the earliest time and last at the
// latest, never first after last.
func TestLateGapKeepsMinAndMaxTimes(t *testing.T) {
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 0, 0)
	later := time.Now()
	earlier := later.Add(-2 * time.Minute)
	// The later note arrives first; the earlier one follows out of order.
	q.addLate(later, "laptop", "")
	q.addLate(earlier, "laptop", "")
	q.flush(context.Background())

	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("sink received %d events, want one merged late gap", len(events))
	}
	assertGap(t, events[0], "late", 2)

	from, ok := events[0].Data["from"].(event.Timestamp)
	if !ok {
		t.Fatalf("gap from = %T, want event.Timestamp", events[0].Data["from"])
	}
	to, ok := events[0].Data["to"].(event.Timestamp)
	if !ok {
		t.Fatalf("gap to = %T, want event.Timestamp", events[0].Data["to"])
	}
	wantFrom := event.NewTimestamp(earlier)
	wantTo := event.NewTimestamp(later)
	if !from.Equal(wantFrom.Time) || !to.Equal(wantTo.Time) {
		t.Errorf("gap range = [%v, %v], want [%v, %v]", from.Time, to.Time, wantFrom.Time, wantTo.Time)
	}
	if from.After(to.Time) {
		t.Errorf("gap from %v is after gap to %v", from.Time, to.Time)
	}
}

func TestLateFrameOversizeIsRefused(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
	})

	secret := "sk-" + "ant-" + "api03-" + strings.Repeat("A", 600)
	payload := []byte(secret)
	if len(payload) <= hook.MaxLatePayload {
		t.Fatalf("test payload is %d bytes, want over %d", len(payload), hook.MaxLatePayload)
	}
	sendRawLate(t, runtimeDir, payload)

	waitForLog(t, log, "late note too large")
	if events := sink.all(); len(events) != 0 {
		t.Fatalf("oversize late note produced %d events", len(events))
	}
	if strings.Contains(log.String(), secret) {
		t.Errorf("log contains late note contents:\n%s", log.String())
	}
}

// TestLateFrameOversizeRefusedFromHeader checks that a late note whose header
// claims a large payload is refused as soon as the header is read. The old code
// read up to the hook frame limit (16 MiB) before refusing it over 512 bytes.
func TestLateFrameOversizeRefusedFromHeader(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
		// Keep the request read timeout far longer than the test deadline: a
		// service that tried to read the body would leave the connection open
		// until this timeout instead of closing it.
		cfg.RequestReadTimeout = time.Hour
	})

	conn := dialEvents(t, runtimeDir)
	header := make([]byte, 5)
	header[0] = hook.FrameLate
	binary.BigEndian.PutUint32(header[1:], 8<<20)
	if _, err := conn.Write(header); err != nil {
		t.Fatalf("write late header: %v", err)
	}
	// Send no body. The cap must be applied from the header alone, so the
	// service must close the connection rather than wait for the body or the
	// request read timeout.
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	var buf [1]byte
	if _, err := conn.Read(buf[:]); err == nil {
		t.Fatal("service answered the late note instead of closing the connection")
	} else {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatal("service waited for the late note body instead of refusing from the header")
		}
	}
	waitForLog(t, log, "late note too large")

	if events := sink.all(); len(events) != 0 {
		t.Fatalf("oversize late note produced %d events", len(events))
	}
}

func TestLateFrameMalformedIsRefused(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
	})

	sendRawLate(t, runtimeDir, []byte(`{"stage":"other","secret":"`+strings.Repeat("B", 32)+`"}`))

	waitForLog(t, log, "malformed late note")
	if events := sink.all(); len(events) != 0 {
		t.Fatalf("malformed late note produced %d events", len(events))
	}
	if strings.Contains(log.String(), strings.Repeat("B", 32)) {
		t.Errorf("log contains late note contents:\n%s", log.String())
	}
}

func waitForLog(t *testing.T, log *recordingLog, want string) {
	t.Helper()
	waitForLogWithin(t, log, want, testTimeout)
}

func waitForLogWithin(t *testing.T, log *recordingLog, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !strings.Contains(log.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("log does not contain %q within %v:\n%s", want, timeout, log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRejectedMalformedHookPayloadRecordsGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Sink = sink })

	conn := dialEvents(t, runtimeDir)
	// A metadata length past the end of the payload cannot be decoded.
	if err := hook.WriteFrame(conn, hook.FrameHook, []byte{0, 0, 0, 100}); err != nil {
		t.Fatalf("write hook frame: %v", err)
	}
	_ = conn.Close()

	gap := sink.waitFor(t, 1)[0]
	assertGap(t, gap, "rejected", 1)
}

func TestRejectedPanicRecordsGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	log := &recordingLog{}

	original := convertHook
	convertHook = func([]byte, claude.Context) (claude.Result, error) {
		panic("test panic")
	}
	t.Cleanup(func() { convertHook = original })

	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Sink = sink
		cfg.Log = log
	})

	sendHook(t, runtimeDir, hook.Payload{}, loadHookFixture(t, "session_start.json"))

	gap := sink.waitFor(t, 1)[0]
	assertGap(t, gap, "rejected", 1)
	waitForLog(t, log, "hook processing panicked")
}

// unixSocketPair returns the server and client ends of a connected Unix socket.
func unixSocketPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pair.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ul, ok := ln.(*net.UnixListener)
	if !ok {
		t.Fatalf("listener is %T, want *net.UnixListener", ln)
	}
	t.Cleanup(func() { _ = ul.Close() })

	var d net.Dialer
	client, err := d.DialContext(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	server, err := ul.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	return server.(*net.UnixConn), client.(*net.UnixConn)
}

// TestShutdownWithFreeRoomQueuesAndAcks drives the connection handler with a
// cancelled context and an empty hook-frame channel. The ordered worker keeps
// draining after cancellation, so the frame must be queued and acked rather
// than counted as a shutdown loss. Looping catches the old select, which chose
// between the ready send and the done context at random.
func TestShutdownWithFreeRoomQueuesAndAcks(t *testing.T) {
	const iterations = 100
	for i := 0; i < iterations; i++ {
		runtimeDir := filepath.Join(t.TempDir(), "runtime")
		sink := &recordingSink{}
		q := newEventQueue(io.Discard, sink, 0, 0)
		svc := New(Config{
			RuntimeDir: runtimeDir,
			Log:        io.Discard,
			Machine:    "laptop",
			Sink:       sink,
		})

		server, client := unixSocketPair(t)
		fixture := loadHookFixture(t, "session_start.json")
		go func() {
			payload, err := hook.EncodeHookPayload(hook.Payload{}, fixture)
			if err == nil {
				_ = hook.WriteFrame(client, hook.FrameHook, payload)
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		svc.handleEventsConn(ctx, server, q)

		if got := len(svc.hookFrames); got != 1 {
			t.Fatalf("iteration %d: queued frames = %d, want 1", i, got)
		}
		var ack [1]byte
		if err := client.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
			t.Fatalf("iteration %d: set read deadline: %v", i, err)
		}
		if _, err := io.ReadFull(client, ack[:]); err != nil {
			t.Fatalf("iteration %d: read ack: %v", i, err)
		}
		if ack[0] != hook.Ack {
			t.Fatalf("iteration %d: ack = %d, want %d", i, ack[0], hook.Ack)
		}
		q.flush(context.Background())
		if events := sink.all(); len(events) != 0 {
			t.Fatalf("iteration %d: frame was recorded as a gap: %+v", i, events)
		}
		_ = client.Close()
		_ = server.Close()
	}
}

// TestShutdownDropRecordsShutdownGap drives the connection handler with a
// cancelled context and a full hook-frame channel, which is the shutdown drop.
func TestShutdownDropRecordsShutdownGap(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	sink := &recordingSink{}
	q := newEventQueue(io.Discard, sink, 0, 0)
	svc := New(Config{
		RuntimeDir: runtimeDir,
		Log:        io.Discard,
		Machine:    "laptop",
		Sink:       sink,
	})

	// The ordered worker's channel is full, so the handler cannot hand the
	// frame off and must take the shutdown branch.
	for i := 0; i < cap(svc.hookFrames); i++ {
		svc.hookFrames <- hookFrame{}
	}

	server, client := unixSocketPair(t)
	fixture := loadHookFixture(t, "session_start.json")
	go func() {
		payload, err := hook.EncodeHookPayload(hook.Payload{}, fixture)
		if err == nil {
			_ = hook.WriteFrame(client, hook.FrameHook, payload)
		}
		_ = client.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.handleEventsConn(ctx, server, q)
	q.flush(context.Background())

	events := sink.all()
	if len(events) != 1 {
		t.Fatalf("sink received %d events, want one shutdown gap", len(events))
	}
	assertGap(t, events[0], "shutdown", 1)
}
