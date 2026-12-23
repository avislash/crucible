package hook

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestMainDoesNotSendWhenPeerIsWrong checks the client-side peer check: a
// listener that fails the UID check receives no bytes at all.
func TestMainDoesNotSendWhenPeerIsWrong(t *testing.T) {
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
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}

	sockPath := EventsSocketPath(runtimeDir)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	received := make(chan []byte, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			received <- nil
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, conn)
		received <- buf.Bytes()
	}()

	originalCheck := checkPeer
	checkPeer = func(*net.UnixConn) error { return errors.New("peer uid does not match") }
	t.Cleanup(func() { checkPeer = originalCheck })

	originalStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	if _, err := w.Write([]byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"SessionStart"}`)); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = w.Close()
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = originalStdin
		_ = r.Close()
	})

	Main()

	select {
	case got := <-received:
		if len(got) != 0 {
			t.Fatalf("hook sent %d bytes to a listener that failed the peer check", len(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("listener did not observe the hook connection")
	}
}

// TestMainDoesNotSendToInsecureFolder checks the folder checks: a 0777 runtime
// folder is refused before dialing.
func TestMainDoesNotSendToInsecureFolder(t *testing.T) {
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

	sockPath := EventsSocketPath(runtimeDir)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	originalStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	if _, err := w.Write([]byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"SessionStart"}`)); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = w.Close()
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = originalStdin
		_ = r.Close()
	})

	dials := withDialCounter(t)
	Main()
	if got := dials.Load(); got != 0 {
		t.Fatalf("hook dialed %d times into a 0777 runtime folder, want 0", got)
	}
}

func runMainWithPipe(t *testing.T) {
	t.Helper()
	originalStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	if _, err := w.Write([]byte(`{"session_id":"00000000-0000-4000-8000-000000000000","hook_event_name":"SessionStart"}`)); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = w.Close()
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = originalStdin
		_ = r.Close()
	})
	Main()
}

func listenEvents(t *testing.T, runtimeDir string) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", EventsSocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// withDialCounter installs a dial seam that counts calls, so a test can assert
// that a refused hook made no connection without sleeping.
func withDialCounter(t *testing.T) *atomic.Int32 {
	t.Helper()
	var dials atomic.Int32
	original := dialEvents
	dialEvents = func(ctx context.Context, path string) (net.Conn, error) {
		dials.Add(1)
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", path)
	}
	t.Cleanup(func() { dialEvents = original })
	return &dials
}

func TestMainDoesNotSendToOtherOwnedFolder(t *testing.T) {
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
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}
	listenEvents(t, runtimeDir)

	original := effectiveUID
	effectiveUID = func() int { return original() + 1 }
	t.Cleanup(func() { effectiveUID = original })

	dials := withDialCounter(t)
	runMainWithPipe(t)
	if got := dials.Load(); got != 0 {
		t.Fatalf("hook dialed %d times into another user's folder, want 0", got)
	}
}

func TestMainSendsWithInsecureParent(t *testing.T) {
	base := t.TempDir() // deliberately 0755, like a shared XDG_RUNTIME_DIR
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	t.Setenv("CRUCIBLE_SESSION_ID", "")

	runtimeDir, err := RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}
	ln := listenEvents(t, runtimeDir)

	received := make(chan byte, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			received <- 0
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		op, _, readErr := ReadFrame(conn, MaxHookPayload)
		if readErr != nil {
			received <- 0
			return
		}
		received <- op
	}()

	runMainWithPipe(t)
	select {
	case op := <-received:
		if op != FrameHook {
			t.Errorf("listener received op %d, want a hook frame", op)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hook did not connect under a 0755 parent")
	}
}

func TestMainDoesNotSendToSymlinkedFolder(t *testing.T) {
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
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("create real folder: %v", err)
	}
	if err := os.Symlink(realDir, runtimeDir); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	listenEvents(t, realDir)

	dials := withDialCounter(t)
	runMainWithPipe(t)
	if got := dials.Load(); got != 0 {
		t.Fatalf("hook dialed %d times through a symlinked folder, want 0", got)
	}
}
