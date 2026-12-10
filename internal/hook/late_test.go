package hook

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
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

func TestMainSendsLateNoteOnSlowStdin(t *testing.T) {
	ln := lateTestSetup(t)
	t.Setenv("CRUCIBLE_SESSION_ID", "0123456789abcdef")
	setBlockingStdin(t)
	results := readOneLateFrame(t, ln)

	start := time.Now()
	Main()
	elapsed := time.Since(start)

	select {
	case res := <-results:
		assertLateNote(t, res, LateStageStdin, "0123456789abcdef")
	case <-time.After(2 * time.Second):
		t.Fatal("slow stdin produced no late note")
	}
	if elapsed > Deadline+LateGrace+15*time.Millisecond {
		t.Errorf("slow-stdin hook took %v, want at most %v", elapsed, Deadline+LateGrace+15*time.Millisecond)
	}
}

func TestMainSendsLateNoteOnSlowAncestry(t *testing.T) {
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

	start := time.Now()
	Main()
	elapsed := time.Since(start)

	select {
	case res := <-results:
		assertLateNote(t, res, LateStageAncestry, "")
	case <-time.After(2 * time.Second):
		t.Fatal("slow ancestry produced no late note")
	}
	if elapsed > Deadline+LateGrace+15*time.Millisecond {
		t.Errorf("slow-ancestry hook took %v, want at most %v", elapsed, Deadline+LateGrace+15*time.Millisecond)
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

	accepted := make(chan struct{}, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			_ = conn.Close()
		}
	}()

	Main()

	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("hook did not make its primary connection")
	}
	select {
	case <-accepted:
		t.Fatal("hook sent a late note after a frame had already started")
	case <-time.After(100 * time.Millisecond):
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
	ln := listenEvents(t, runtimeDir)
	setBlockingStdin(t)

	Main()
	assertNoConnection(t, ln)
}

// TestMainDoesNotSendLateWithoutRuntimeDir checks that a missing runtime folder
// exits silently within the deadline plus grace.
func TestMainDoesNotSendLateWithoutRuntimeDir(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	t.Setenv("CRUCIBLE_SESSION_ID", "")
	setBlockingStdin(t)

	start := time.Now()
	Main()
	elapsed := time.Since(start)

	if elapsed > Deadline+LateGrace+15*time.Millisecond {
		t.Errorf("missing-runtime-folder hook took %v, want at most %v", elapsed, Deadline+LateGrace+15*time.Millisecond)
	}
}
