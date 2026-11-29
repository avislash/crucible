package session

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// startHupHarness starts a shell harness that leaves a detached sleep holding
// the PTY slave open after the harness exits. The sleep's PID is written to a
// file so cleanup can kill it by PID.
func startHupHarness(t *testing.T, script string) (*hostRun, string) {
	t.Helper()

	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "sleep.pid")
	spec := Spec{
		ID:            id,
		Name:          "hup",
		Argv:          []string{"sh", "-c", script},
		Dir:           t.TempDir(),
		Env:           append(os.Environ(), "CRUCIBLE_TEST_SLEEP_PID_FILE="+pidFile),
		Size:          Size{Cols: 80, Rows: 24},
		ReplayBytes:   64 << 10,
		StartOnAttach: true,
	}
	h := startHostIn(t, shortRuntimeDir(t), spec)
	t.Cleanup(func() { killPIDFromFile(pidFile) })
	return h, pidFile
}

// sleepPID returns the PID in pidFile once the harness has written it.
func sleepPID(t *testing.T, pidFile string) int {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		data, err := os.ReadFile(pidFile) // #nosec G304 -- test fixture path
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the sleep PID file %s", pidFile)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// sleepHoldsSlave reports whether pid is alive. The test uses it to make sure
// the detached sleep is holding the PTY slave when the harness exits.
func sleepHoldsSlave(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) == nil
}

// killPIDFromFile kills the process whose PID is in path, retrying briefly so
// cleanup also works if it runs just before the harness writes the file.
func killPIDFromFile(path string) {
	deadline := time.Now().Add(time.Second)
	for {
		data, err := os.ReadFile(path) // #nosec G304 -- test fixture path
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				return
			}
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestDrainDeadlineUnblocksReader reproduces the blocking-master bug: the
// harness leaves a detached sleep holding the PTY slave, so the reader cannot
// see EOF. Closing the non-blocking master at drainTimeout must interrupt the
// read, and the exit code must arrive shortly after drainTimeout.
func TestDrainDeadlineUnblocksReader(t *testing.T) {
	// The readiness marker makes sure the subshell has installed the HUP trap
	// before the parent exits. Without it, the parent can exit first and the
	// sleep dies from SIGHUP, so the drain deadline is not exercised.
	script := `(trap '' HUP; : > "$CRUCIBLE_TEST_SLEEP_PID_FILE.ready"; exec sleep 30) &` +
		` echo $! > "$CRUCIBLE_TEST_SLEEP_PID_FILE";` +
		` while [ ! -e "$CRUCIBLE_TEST_SLEEP_PID_FILE.ready" ]; do sleep 0.01; done;` +
		` echo hi; exit 3`
	h, pidFile := startHupHarness(t, script)

	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	v.out.waitFor(t, "hi", testTimeout)
	pid := sleepPID(t, pidFile)
	if !sleepHoldsSlave(pid) {
		t.Fatalf("the detached sleep %d is not holding the PTY slave; the drain deadline would not be exercised", pid)
	}
	hiAt := time.Now()

	res := v.wait(t, drainTimeout+2*time.Second)
	elapsed := time.Since(hiAt)
	if res.err != nil {
		t.Fatalf("Attach error: %v", res.err)
	}
	if res.code != 3 {
		t.Fatalf("Attach exit code = %d, want 3", res.code)
	}
	if elapsed > drainTimeout+2*time.Second {
		t.Errorf("Attach returned %v after hi, want at most %v", elapsed, drainTimeout+2*time.Second)
	}
	if !sleepHoldsSlave(pid) {
		t.Errorf("the detached sleep %d died during the drain; the drain deadline was not exercised", pid)
	}
	t.Logf("Attach returned %v after hi (drainTimeout=%v)", elapsed, drainTimeout)

	hostRes := h.wait(t, testTimeout)
	if hostRes.err != nil {
		t.Fatalf("Host error: %v", hostRes.err)
	}
	if hostRes.code != 3 {
		t.Errorf("Host exit code = %d, want 3", hostRes.code)
	}
}

// TestDrainDeadlineWithResize exercises the PTY resize path (SyscallConn +
// TIOCSWINSZ) before the exit while a detached sleep holds the slave, so the
// drain deadline still bounds the return.
func TestDrainDeadlineWithResize(t *testing.T) {
	script := `(trap '' HUP; : > "$CRUCIBLE_TEST_SLEEP_PID_FILE.ready"; exec sleep 30) &` +
		` echo $! > "$CRUCIBLE_TEST_SLEEP_PID_FILE";` +
		` while [ ! -e "$CRUCIBLE_TEST_SLEEP_PID_FILE.ready" ]; do sleep 0.01; done;` +
		` trap 'stty size' 28; echo hi; sleep 1; exit 3`
	h, pidFile := startHupHarness(t, script)

	resize := make(chan Size, 1)
	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, resize)
	v.out.waitFor(t, "hi", testTimeout)
	pid := sleepPID(t, pidFile)
	if !sleepHoldsSlave(pid) {
		t.Fatalf("the detached sleep %d is not holding the PTY slave; the drain deadline would not be exercised", pid)
	}

	resize <- Size{Cols: 60, Rows: 20}
	v.out.waitFor(t, "20 60", testTimeout)
	resizeAt := time.Now()

	res := v.wait(t, time.Second+drainTimeout+2*time.Second)
	elapsed := time.Since(resizeAt)
	if res.err != nil {
		t.Fatalf("Attach error: %v", res.err)
	}
	if res.code != 3 {
		t.Fatalf("Attach exit code = %d, want 3", res.code)
	}
	if elapsed > drainTimeout+2*time.Second {
		t.Errorf("Attach returned %v after the resize report, want at most %v", elapsed, drainTimeout+2*time.Second)
	}
	if !sleepHoldsSlave(pid) {
		t.Errorf("the detached sleep %d died during the drain; the drain deadline was not exercised", pid)
	}
	t.Logf("Attach returned %v after the resize report (drainTimeout=%v)", elapsed, drainTimeout)

	hostRes := h.wait(t, testTimeout)
	if hostRes.err != nil {
		t.Fatalf("Host error: %v", hostRes.err)
	}
	if hostRes.code != 3 {
		t.Errorf("Host exit code = %d, want 3", hostRes.code)
	}
}

// TestNonblockingPTYCloseUnblocksRead checks the mechanism directly: after the
// master is converted, Close interrupts a Read blocked on the poller with
// os.ErrClosed.
func TestNonblockingPTYCloseUnblocksRead(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	t.Cleanup(func() { _ = tty.Close() })

	nb := nonblockingPTY(ptmx)
	t.Cleanup(func() { _ = nb.Close() })
	if !pollerBacked(nb) {
		t.Skip("PTY master is not poller-backed on this platform; Close cannot interrupt Read")
	}

	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		_, err := nb.Read(buf)
		readErr <- err
	}()

	time.Sleep(50 * time.Millisecond) // let the read block
	if err := nb.Close(); err != nil {
		t.Fatalf("close non-blocking master: %v", err)
	}

	select {
	case err := <-readErr:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close = %v, want os.ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock the pending Read")
	}
}

// TestPollerBacked checks the poller-detection helper with descriptors that
// are and are not backed by the runtime poller.
func TestPollerBacked(t *testing.T) {
	regular, err := os.CreateTemp(t.TempDir(), "regular")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	t.Cleanup(func() { _ = regular.Close() })
	if pollerBacked(regular) {
		t.Error("regular file reported as poller-backed")
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})
	if !pollerBacked(pr) {
		t.Error("pipe reported as not poller-backed")
	}
}

// TestNonblockingPTYFallsBackForUnpollable checks that an unpollable descriptor
// keeps the original file instead of failing or returning an unusable
// duplicate.
func TestNonblockingPTYFallsBackForUnpollable(t *testing.T) {
	regular, err := os.CreateTemp(t.TempDir(), "regular")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	t.Cleanup(func() { _ = regular.Close() })

	got := nonblockingPTY(regular)
	if got != regular {
		t.Errorf("nonblockingPTY returned a different file for an unpollable descriptor")
	}
	flags, err := unix.FcntlInt(regular.Fd(), unix.F_GETFL, 0)
	if err != nil {
		t.Fatalf("read file flags: %v", err)
	}
	if flags&unix.O_NONBLOCK != 0 {
		t.Error("the original descriptor was left non-blocking after the fallback")
	}
}

type eagainWriter struct {
	calls int
}

func (w *eagainWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == 1 {
		return 0, syscall.EAGAIN
	}
	return len(p), nil
}

// TestWriteAllRetryEAGAIN checks that the PTY write helper retries a
// non-blocking descriptor that reports EAGAIN instead of dropping the input.
func TestWriteAllRetryEAGAIN(t *testing.T) {
	w := &eagainWriter{}
	if err := writeAllRetry(w, []byte("hello")); err != nil {
		t.Fatalf("writeAllRetry: %v", err)
	}
	if w.calls != 2 {
		t.Errorf("Write calls = %d, want 2 (EAGAIN then success)", w.calls)
	}
}
