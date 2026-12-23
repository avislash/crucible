package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/ancestry"
)

// lateTestSetup creates a private runtime folder with an events socket and
// returns the listener. The caller reads the late note from it.
func lateTestSetup(t *testing.T) net.Listener {
	t.Helper()
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod base: %v", err)
	}
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)

	runtimeDir, err := RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}
	return listenEvents(t, runtimeDir)
}

// setBlockingStdin replaces os.Stdin with the read end of a pipe whose write
// end stays open, so reading stdin blocks until the deadline.
func setBlockingStdin(t *testing.T) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	original := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = original
		_ = r.Close()
		_ = w.Close()
	})
}

// setFastStdin replaces os.Stdin with a file holding one complete hook input.
func setFastStdin(t *testing.T) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatalf("create stdin file: %v", err)
	}
	if _, err := file.WriteString(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"SessionStart"}`); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek stdin: %v", err)
	}
	original := os.Stdin
	os.Stdin = file
	t.Cleanup(func() {
		os.Stdin = original
		_ = file.Close()
	})
}

type lateRead struct {
	payload []byte
	extra   bool
	err     error
}

// readOneLateFrame accepts one connection and reads exactly one late frame. It
// reports extra when a second frame follows.
func readOneLateFrame(t *testing.T, ln net.Listener) <-chan lateRead {
	t.Helper()
	out := make(chan lateRead, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			out <- lateRead{err: err}
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		op, payload, err := ReadFrame(conn, MaxHookPayload)
		if err != nil {
			out <- lateRead{err: err}
			return
		}
		if op != FrameLate {
			out <- lateRead{err: fmt.Errorf("frame op = %d, want %d", op, FrameLate)}
			return
		}
		_, _, extraErr := ReadFrame(conn, MaxHookPayload)
		out <- lateRead{payload: payload, extra: extraErr == nil}
	}()
	return out
}

func assertLateNote(t *testing.T, res lateRead, wantStage, wantSession string) {
	t.Helper()
	if res.err != nil {
		t.Fatalf("late note read: %v", res.err)
	}
	if res.extra {
		t.Fatal("hook sent more than one late frame")
	}
	note, err := DecodeLateNote(res.payload)
	if err != nil {
		t.Fatalf("DecodeLateNote: %v", err)
	}
	if note.Stage != wantStage {
		t.Errorf("stage = %q, want %q", note.Stage, wantStage)
	}
	if note.CrucibleSessionID != wantSession {
		t.Errorf("crucible_session_id = %q, want %q", note.CrucibleSessionID, wantSession)
	}
	if _, err := time.Parse(time.RFC3339Nano, note.Time); err != nil {
		t.Errorf("time = %q, want RFC3339Nano: %v", note.Time, err)
	}

	// The payload must carry only the three late-note fields: no hook input.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(res.payload, &fields); err != nil {
		t.Fatalf("decode late note fields: %v", err)
	}
	for key := range fields {
		switch key {
		case "time", "crucible_session_id", "stage":
		default:
			t.Errorf("late note carries unexpected field %q", key)
		}
	}
}

// widenLateGrace gives a test room to observe a late note on a busy machine.
// The grace check itself is tested separately with an injected clock.
func widenLateGrace(t *testing.T) {
	t.Helper()
	original := lateGrace
	lateGrace = 2 * time.Second
	t.Cleanup(func() { lateGrace = original })
}

func TestMainSendsLateNoteOnSlowStdin(t *testing.T) {
	widenLateGrace(t)
	ln := lateTestSetup(t)
	t.Setenv("CRUCIBLE_SESSION_ID", "0123456789abcdef")
	setBlockingStdin(t)
	results := readOneLateFrame(t, ln)

	// The blocking stdin would hang forever without the deadline. Waiting for
	// Main to return is the condition that proves the deadline fired; no wall
	// time is asserted, so a busy -race machine cannot flake.
	done := make(chan struct{})
	go func() {
		Main()
		close(done)
	}()

	select {
	case res := <-results:
		assertLateNote(t, res, LateStageStdin, "0123456789abcdef")
	case <-time.After(2 * time.Second):
		t.Fatal("slow stdin produced no late note")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("slow-stdin hook did not return")
	}
}

func TestMainSendsLateNoteOnSlowAncestry(t *testing.T) {
	widenLateGrace(t)
	ln := lateTestSetup(t)
	t.Setenv("CRUCIBLE_SESSION_ID", "")
	setFastStdin(t)

	block := make(chan struct{})
	original := collectAncestors
	collectAncestors = func() []ancestry.Ancestor {
		<-block
		return nil
	}
	t.Cleanup(func() {
		close(block)
		collectAncestors = original
	})
	results := readOneLateFrame(t, ln)

	done := make(chan struct{})
	go func() {
		Main()
		close(done)
	}()

	select {
	case res := <-results:
		assertLateNote(t, res, LateStageAncestry, "")
	case <-time.After(2 * time.Second):
		t.Fatal("slow ancestry produced no late note")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("slow-ancestry hook did not return")
	}
}

// TestMainDoesNotSendLateAfterFrameStarted checks that a frame cut off after it
// wrote bytes is left to the service's incomplete gap, not reported as late.
func TestMainDoesNotSendLateAfterFrameStarted(t *testing.T) {
	ln := lateTestSetup(t)
	t.Setenv("CRUCIBLE_SESSION_ID", "")
	setFastStdin(t)

	original := writeHookFrame
	writeHookFrame = func(io.Writer, Payload, []byte) (bool, error) {
		return true, errors.New("write cut off")
	}
	t.Cleanup(func() { writeHookFrame = original })

	// Count dials rather than sleeping: the hook dials synchronously, so when
	// Main returns the count is final. A late note would be a second dial.
	var dials atomic.Int32
	originalDial := dialEvents
	dialEvents = func(ctx context.Context, path string) (net.Conn, error) {
		dials.Add(1)
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", path)
	}
	t.Cleanup(func() { dialEvents = originalDial })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	Main()

	if got := dials.Load(); got != 1 {
		t.Fatalf("hook dialed %d times after a frame had started, want 1", got)
	}
}

// TestMainDoesNotSendLateToInsecureFolder checks that the late path applies the
// same runtime-folder rules as the normal path.
func TestMainDoesNotSendLateToInsecureFolder(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod base: %v", err)
	}
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	t.Setenv("CRUCIBLE_SESSION_ID", "")

	runtimeDir, err := RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := os.Mkdir(runtimeDir, 0o777); err != nil { // #nosec G301 -- deliberately insecure for the test
		t.Fatalf("create runtime folder: %v", err)
	}
	if err := os.Chmod(runtimeDir, 0o777); err != nil { // #nosec G302 -- deliberately insecure for the test
		t.Fatalf("chmod: %v", err)
	}
	listenEvents(t, runtimeDir)
	setBlockingStdin(t)

	var dials atomic.Int32
	originalDial := dialEvents
	dialEvents = func(ctx context.Context, path string) (net.Conn, error) {
		dials.Add(1)
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", path)
	}
	t.Cleanup(func() { dialEvents = originalDial })

	Main()
	if got := dials.Load(); got != 0 {
		t.Fatalf("hook dialed %d times into an insecure folder, want 0", got)
	}
}

// readLateFrameSkippingPrimary accepts connections until it reads one late
// frame. A write that fails at the deadline leaves a primary connection that
// wrote nothing, so its read ends with EOF and the helper moves on to the late
// note.
func readLateFrameSkippingPrimary(t *testing.T, ln net.Listener) <-chan lateRead {
	t.Helper()
	out := make(chan lateRead, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				out <- lateRead{err: err}
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			op, payload, err := ReadFrame(conn, MaxHookPayload)
			_ = conn.Close()
			if err != nil {
				// The primary connection wrote no frame; keep looking.
				continue
			}
			if op != FrameLate {
				out <- lateRead{err: fmt.Errorf("frame op = %d, want %d", op, FrameLate)}
				return
			}
			out <- lateRead{payload: payload}
			return
		}
	}()
	return out
}

// TestMainDoesNotSendLateOnEarlyDialError checks that a service that is simply
// down produces one dial, not the two the old code made (primary plus late).
func TestMainDoesNotSendLateOnEarlyDialError(t *testing.T) {
	lateTestSetup(t)
	setFastStdin(t)

	var dials atomic.Int32
	original := dialEvents
	dialEvents = func(context.Context, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("service is down")
	}
	t.Cleanup(func() { dialEvents = original })

	Main()
	if got := dials.Load(); got != 1 {
		t.Fatalf("hook dialed %d times with the service down, want 1", got)
	}
}

// TestMainDoesNotSendLateOnEarlyWriteError checks that a write that fails
// immediately (a closed socket) leaves no trace and does not dial again.
func TestMainDoesNotSendLateOnEarlyWriteError(t *testing.T) {
	ln := lateTestSetup(t)
	setFastStdin(t)

	original := writeHookFrame
	writeHookFrame = func(io.Writer, Payload, []byte) (bool, error) {
		return false, errors.New("broken pipe")
	}
	t.Cleanup(func() { writeHookFrame = original })

	var dials atomic.Int32
	originalDial := dialEvents
	dialEvents = func(ctx context.Context, path string) (net.Conn, error) {
		dials.Add(1)
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", path)
	}
	t.Cleanup(func() { dialEvents = originalDial })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	Main()
	if got := dials.Load(); got != 1 {
		t.Fatalf("hook dialed %d times after an early write error, want 1", got)
	}
}

// TestMainSendsLateNoteOnDialDeadline checks the late note's dial stage when the
// primary dial runs out the deadline.
func TestMainSendsLateNoteOnDialDeadline(t *testing.T) {
	widenLateGrace(t)
	ln := lateTestSetup(t)
	setFastStdin(t)

	var calls atomic.Int32
	original := dialEvents
	dialEvents = func(ctx context.Context, path string) (net.Conn, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", path)
	}
	t.Cleanup(func() { dialEvents = original })

	results := readOneLateFrame(t, ln)
	done := make(chan struct{})
	go func() {
		Main()
		close(done)
	}()

	select {
	case res := <-results:
		assertLateNote(t, res, LateStageDial, "")
	case <-time.After(2 * time.Second):
		t.Fatal("dial deadline produced no late note")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("hook did not return after the dial deadline")
	}
}

// TestMainSendsLateNoteOnWriteDeadline checks the late note's write stage when
// the frame write fails at the hook's deadline without writing a byte.
func TestMainSendsLateNoteOnWriteDeadline(t *testing.T) {
	widenLateGrace(t)
	ln := lateTestSetup(t)
	setFastStdin(t)

	original := writeHookFrame
	writeHookFrame = func(io.Writer, Payload, []byte) (bool, error) {
		return false, os.ErrDeadlineExceeded
	}
	t.Cleanup(func() { writeHookFrame = original })

	results := readLateFrameSkippingPrimary(t, ln)
	done := make(chan struct{})
	go func() {
		Main()
		close(done)
	}()

	select {
	case res := <-results:
		assertLateNote(t, res, LateStageWrite, "")
	case <-time.After(2 * time.Second):
		t.Fatal("write deadline produced no late note")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("hook did not return after the write deadline")
	}
}

// TestSendLateDoesNotDialAfterGrace checks the late path's grace check: once the
// grace budget has passed, the hook must not open a connection.
func TestSendLateDoesNotDialAfterGrace(t *testing.T) {
	lateTestSetup(t)

	originalGrace := lateGrace
	lateGrace = time.Second
	t.Cleanup(func() { lateGrace = originalGrace })

	base := time.Now()
	originalNow := now
	now = func() time.Time { return base }
	t.Cleanup(func() { now = originalNow })

	var dials atomic.Int32
	originalDial := dialEvents
	dialEvents = func(context.Context, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	}
	t.Cleanup(func() { dialEvents = originalDial })

	start := base.Add(-(Deadline + lateGrace))
	sendLate(start, LateStageDial)
	if got := dials.Load(); got != 0 {
		t.Fatalf("sendLate dialed %d times after the grace budget, want 0", got)
	}
}

// TestSendLateUsesGraceDeadline checks that the late path's dial and writes are
// bounded by Deadline+LateGrace, without measuring wall time.
func TestSendLateUsesGraceDeadline(t *testing.T) {
	lateTestSetup(t)

	originalGrace := lateGrace
	lateGrace = time.Second
	t.Cleanup(func() { lateGrace = originalGrace })

	var got time.Time
	var ok bool
	original := dialEvents
	dialEvents = func(ctx context.Context, _ string) (net.Conn, error) {
		got, ok = ctx.Deadline()
		return nil, errors.New("stop after recording the deadline")
	}
	t.Cleanup(func() { dialEvents = original })

	start := time.Now()
	sendLate(start, LateStageDial)
	if !ok {
		t.Fatal("sendLate did not set a dial deadline")
	}
	want := start.Add(Deadline + lateGrace)
	if !got.Equal(want) {
		t.Errorf("late dial deadline = %v, want %v", got, want)
	}
}

// TestCheckRuntimeDirBeforeGivesUpAtDeadline checks that a stalled folder check
// cannot hold the hook past its deadline.
func TestCheckRuntimeDirBeforeGivesUpAtDeadline(t *testing.T) {
	block := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(block) }) })

	original := checkRuntimeDir
	checkRuntimeDir = func(string) error {
		<-block
		return nil
	}
	t.Cleanup(func() { checkRuntimeDir = original })

	done := make(chan error, 1)
	go func() {
		done <- checkRuntimeDirBefore("/nonexistent", time.Now().Add(10*time.Millisecond))
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errHookDeadline) {
			t.Errorf("checkRuntimeDirBefore error = %v, want errHookDeadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("checkRuntimeDirBefore waited for a stalled filesystem")
	}
}

// TestCheckPeerBeforeGivesUpAtDeadline checks that a stalled peer check cannot
// hold the hook past its deadline.
func TestCheckPeerBeforeGivesUpAtDeadline(t *testing.T) {
	base := t.TempDir()
	path := base + "/peer.sock"
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var dialer net.Dialer
	client, err := dialer.DialContext(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	server, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	uc, ok := server.(*net.UnixConn)
	if !ok {
		t.Fatalf("accepted conn is %T, want *net.UnixConn", server)
	}

	block := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(block) }) })

	original := checkPeer
	checkPeer = func(*net.UnixConn) error {
		<-block
		return nil
	}
	t.Cleanup(func() { checkPeer = original })

	done := make(chan error, 1)
	go func() {
		done <- checkPeerBefore(uc, time.Now().Add(10*time.Millisecond))
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errHookDeadline) {
			t.Errorf("checkPeerBefore error = %v, want errHookDeadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("checkPeerBefore waited for a stalled peer check")
	}
}

// TestMainDoesNotSendLateWithoutRuntimeDir checks that a missing runtime folder
// exits silently within the deadline plus grace.
func TestMainDoesNotSendLateWithoutRuntimeDir(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	t.Setenv("CRUCIBLE_SESSION_ID", "")
	setBlockingStdin(t)

	// The blocking stdin proves the deadline fired; no wall time is asserted.
	done := make(chan struct{})
	go func() {
		Main()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("missing-runtime-folder hook did not return")
	}
}
