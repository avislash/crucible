package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestHostEchoAndInput(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)
	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)

	v.out.waitFor(t, "ID "+spec.ID, testTimeout)
	v.in.send(t, "hello world\n")
	v.out.waitFor(t, "GOT hello world", testTimeout)
}

func TestHarnessSeesSessionID(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)
	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)

	v.out.waitFor(t, "ID "+spec.ID, testTimeout)
}

func TestHostExitCodes(t *testing.T) {
	cases := []struct {
		name string
		mode string
		env  []string
		want int
	}{
		{name: "zero", mode: "exit", env: []string{"CRUCIBLE_TEST_EXIT=0"}, want: 0},
		{name: "three", mode: "exit", env: []string{"CRUCIBLE_TEST_EXIT=3"}, want: 3},
		{name: "signal", mode: "signal", env: []string{"CRUCIBLE_TEST_SIGNAL=15"}, want: 143},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := harnessSpec(t, tc.mode, Size{Cols: 80, Rows: 24}, tc.env...)
			h := startHost(t, spec)
			v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)

			v.out.waitFor(t, "READY", testTimeout)
			v.in.send(t, "\n")

			res := v.wait(t, 10*time.Second)
			if res.err != nil {
				t.Fatalf("Attach error: %v", res.err)
			}
			if res.code != tc.want {
				t.Errorf("Attach exit code = %d, want %d", res.code, tc.want)
			}
			if !strings.Contains(v.out.String(), "FINAL") {
				t.Errorf("Attach output does not contain FINAL:\n%s", v.out.String())
			}

			hostRes := h.wait(t, 10*time.Second)
			if hostRes.err != nil {
				t.Fatalf("Host error: %v", hostRes.err)
			}
			if hostRes.code != tc.want {
				t.Errorf("Host exit code = %d, want %d", hostRes.code, tc.want)
			}
		})
	}
}

func TestFinalOutputBeforeExit(t *testing.T) {
	spec := harnessSpec(t, "exit", Size{Cols: 80, Rows: 24}, "CRUCIBLE_TEST_EXIT=7")
	h := startHost(t, spec)
	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)

	v.out.waitFor(t, "READY", testTimeout)
	v.in.send(t, "\n")

	res := v.wait(t, 10*time.Second)
	if res.err != nil {
		t.Fatalf("Attach error: %v", res.err)
	}
	if res.code != 7 {
		t.Errorf("Attach exit code = %d, want 7", res.code)
	}
	if !strings.Contains(v.out.String(), "FINAL") {
		t.Errorf("final output written just before exit was lost:\n%s", v.out.String())
	}
}

func TestDetachKeepsHarnessAndReplaysOutput(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	first := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	first.out.waitFor(t, "ID "+spec.ID, testTimeout)
	first.in.send(t, "first line\n")
	first.out.waitFor(t, "GOT first line", testTimeout)

	first.cancel()
	if res := first.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching Attach returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	second := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	second.out.waitFor(t, "GOT first line", testTimeout)
	second.in.send(t, "second line\n")
	second.out.waitFor(t, "GOT second line", testTimeout)

	select {
	case res := <-h.done:
		t.Fatalf("harness exited after the view detached: (%d, %v)", res.code, res.err)
	default:
	}
}

// TestTwoViewsSizeIsMinimum checks that the PTY uses the smallest column and
// row count across all attached views, and that typing in either view does not
// change it.
func TestTwoViewsSizeIsMinimum(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	// Wait for each attach to be reflected before starting the next one:
	// whichever view attaches last becomes active, regardless of which
	// goroutine was started first.
	first := startAttach(t, h.sockPath, Size{Cols: 90, Rows: 30}, nil)
	first.out.waitFor(t, "SIZE 90 30", testTimeout)

	second := startAttach(t, h.sockPath, Size{Cols: 100, Rows: 30}, nil)

	// Typing in the second view is the round trip that proves it registered.
	// The harness reports the size before echoing, so this checks the effective
	// size after the attach rather than a replay line.
	second.in.send(t, "beta\n")
	second.out.waitFor(t, "GOT beta", testTimeout)
	second.out.waitForLastSize(t, 90, 30, testTimeout)

	first.in.send(t, "alpha\n")
	first.out.waitFor(t, "GOT alpha", testTimeout)
	first.out.waitForLastSize(t, 90, 30, testTimeout)

	first.out.waitFor(t, "GOT beta", testTimeout)
	second.out.waitFor(t, "GOT alpha", testTimeout)
}

func TestAttachTriggersRedraw(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)
	v := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)

	v.out.waitFor(t, "SIZE 120 40", testTimeout)
}

// TestHolderProcessDeliversExitFrame runs Host in a separate process that
// exits immediately after Host returns, as the real session-host does. The
// view must still receive the harness's final output and exit code.
func TestHolderProcessDeliversExitFrame(t *testing.T) {
	// Two race-instrumented processes start here (the holder and its harness),
	// so the fixed testTimeout is too tight when the machine is loaded.
	const startupTimeout = 15 * time.Second

	runtimeDir := shortRuntimeDir(t)
	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	holder := startHolderProcess(t, runtimeDir, id, "exit", t.TempDir(), "CRUCIBLE_TEST_EXIT=5")
	waitForPathWithin(t, metaPath(runtimeDir, id), startupTimeout)

	v := startAttach(t, SocketPath(runtimeDir, id), Size{Cols: 80, Rows: 24}, nil)
	v.out.waitFor(t, "READY", startupTimeout)
	v.in.send(t, "\n")

	res := v.wait(t, startupTimeout)
	if res.err != nil {
		t.Fatalf("Attach error: %v", res.err)
	}
	if res.code != 5 {
		t.Errorf("Attach exit code = %d, want 5", res.code)
	}
	if !strings.Contains(v.out.String(), "FINAL") {
		t.Errorf("final output was lost when the holder process exited:\n%s", v.out.String())
	}

	err = holder.wait(t, startupTimeout)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("holder exit error = %v, want exit status 5", err)
	}
	if exitErr.ExitCode() != 5 {
		t.Errorf("holder exit code = %d, want 5", exitErr.ExitCode())
	}
}

// TestMetadataImpliesBoundSocket checks the ordering invariant behind session
// discovery: a session that appears in the metadata listing must already have
// its socket bound. Otherwise a client that reads the metadata and dials races
// the listener and fails with "no such file or directory". Host used to publish
// the metadata before binding, which made TestHolderProcessDeliversExitFrame
// fail about once in 200 runs under the race detector.
func TestMetadataImpliesBoundSocket(t *testing.T) {
	for i := 0; i < 100; i++ {
		spec := harnessSpec(t, "exit", Size{Cols: 80, Rows: 24})
		// StartOnAttach keeps the socket and metadata in place until a view
		// connects, so the check below does not race the harness exiting.
		spec.StartOnAttach = true
		h := startHostIn(t, shortRuntimeDir(t), spec) // waits for the metadata

		conn, err := (&net.Dialer{}).DialContext(context.Background(), "unix", h.sockPath)
		if err != nil {
			t.Fatalf("iteration %d: metadata was published before the socket was bound: %v", i, err)
		}
		_ = conn.Close()
		h.cancel()
	}
}

// TestExitFrameReachesEveryViewWhenOneIsStuck attaches two views, one of which
// never reads and so blocks the holder's writer. The other view must still
// receive the exit frame. The attempts make it likely that the stuck view is
// visited first, which is the order the old implementation failed on.
func TestExitFrameReachesEveryViewWhenOneIsStuck(t *testing.T) {
	for attempt := 0; attempt < 5; attempt++ {
		t.Run(fmt.Sprintf("attempt-%d", attempt), func(t *testing.T) {
			spec := harnessSpec(t, "flood", Size{Cols: 80, Rows: 24}, "CRUCIBLE_TEST_EXIT=7")
			// Keep the runtime path short: the subtest name is long enough
			// to push a session socket path over the Unix limit.
			runtimeDir := shortRuntimeDir(t)
			h := startHostIn(t, runtimeDir, spec)

			stuck := dialRaw(t, h.sockPath)
			defer func() { _ = stuck.Close() }()
			if uc, ok := stuck.(*net.UnixConn); ok {
				// A small receive buffer makes the writer block quickly.
				_ = uc.SetReadBuffer(4096)
			}
			if err := writeFrame(stuck, frameHello, encodeSize(Size{Cols: 80, Rows: 24})); err != nil {
				t.Fatalf("write hello: %v", err)
			}
			// The stuck view never reads from here on.

			good := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
			good.out.waitFor(t, "READY", testTimeout)
			good.in.send(t, "\n")

			res := good.wait(t, 3*time.Second)
			if res.err != nil {
				t.Fatalf("Attach error: %v", res.err)
			}
			if res.code != 7 {
				t.Errorf("Attach exit code = %d, want 7", res.code)
			}
			// Unblock the holder's writer so Host can finish promptly.
			_ = stuck.Close()
		})
	}
}

func TestSocketAndMetadataPermissionsAndCleanup(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	paths := []string{
		h.sockPath,
		metaPath(h.runtimeDir, spec.ID),
	}
	for _, path := range paths {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s has mode %04o, want 0600", path, perm)
		}
	}

	h.cancel()
	if res := h.wait(t, 15*time.Second); res.err != nil {
		t.Fatalf("Host error: %v", res.err)
	}

	for _, path := range paths {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s still exists after the harness exited (stat error: %v)", path, err)
		}
	}
}

// TestFloodTinyWritesArrivesInOrder reproduces the review's flood: a harness
// that writes hundreds of thousands of tiny lines must deliver every byte, in
// order, to a slow-but-steady reader, and then its exit code.
func TestFloodTinyWritesArrivesInOrder(t *testing.T) {
	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	spec := Spec{
		ID:            id,
		Name:          "seq",
		Argv:          []string{"sh", "-c", "seq 1 300000; exit 3"},
		Dir:           t.TempDir(),
		Env:           os.Environ(),
		Size:          Size{Cols: 80, Rows: 24},
		ReplayBytes:   4 << 20,
		StartOnAttach: true,
	}
	h := startHostIn(t, shortRuntimeDir(t), spec)

	in := newInputPipe()
	out := &slowWriter{delay: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan attachResult, 1)
	go func() {
		code, err := Attach(ctx, h.sockPath, in, out, Size{Cols: 80, Rows: 24}, nil)
		done <- attachResult{code: code, err: err}
	}()

	var res attachResult
	select {
	case res = <-done:
	case <-time.After(60 * time.Second):
		t.Fatalf("Attach did not finish; got %d bytes", len(out.String()))
	}
	in.close()

	if res.err != nil {
		t.Fatalf("Attach error: %v", res.err)
	}
	if res.code != 3 {
		t.Errorf("Attach exit code = %d, want 3", res.code)
	}

	var want bytes.Buffer
	for i := 1; i <= 300000; i++ {
		fmt.Fprintf(&want, "%d\r\n", i)
	}
	got := out.String()
	if got != want.String() {
		t.Errorf("output length = %d, want %d", len(got), want.Len())
		for i := 0; i < len(got) && i < want.Len(); i++ {
			if got[i] != want.String()[i] {
				t.Errorf("first difference at byte %d: got %q, want %q", i, got[i], want.String()[i])
				break
			}
		}
	}

	if hostRes := h.wait(t, 30*time.Second); hostRes.code != 3 {
		t.Errorf("Host exit code = %d, want 3", hostRes.code)
	}
}

// TestActiveStalledViewIsDisconnected checks that an active view which stops
// reading is dropped after the stall timeout and the harness keeps running.
func TestActiveStalledViewIsDisconnected(t *testing.T) {
	oldTimeout, oldPoll := activeStallTimeout, activeStallPoll
	activeStallTimeout = 300 * time.Millisecond
	activeStallPoll = 20 * time.Millisecond
	t.Cleanup(func() {
		activeStallTimeout = oldTimeout
		activeStallPoll = oldPoll
	})

	spec := harnessSpec(t, "forever", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHostIn(t, shortRuntimeDir(t), spec)

	stuck := dialRaw(t, h.sockPath)
	defer func() { _ = stuck.Close() }()
	if uc, ok := stuck.(*net.UnixConn); ok {
		_ = uc.SetReadBuffer(4096)
	}
	if err := writeFrame(stuck, frameHello, encodeSize(Size{Cols: 80, Rows: 24})); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	// Never read from the stuck view. It is active, so the holder must pause
	// reading, notice no progress, and disconnect it.

	time.Sleep(time.Second)
	expectClosed(t, stuck)

	// The harness is still running; a fresh view gets the replay and live
	// output.
	good := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	good.out.waitFor(t, "x", testTimeout)

	select {
	case res := <-h.done:
		t.Fatalf("harness exited after the stalled view was dropped: (%d, %v)", res.code, res.err)
	default:
	}
}

// TestNonActiveStalledViewDoesNotSlowActive checks that a stalled non-active
// view is disconnected at the behind threshold and never pauses the reader or
// the active view.
func TestNonActiveStalledViewDoesNotSlowActive(t *testing.T) {
	spec := harnessSpec(t, "flood8", Size{Cols: 80, Rows: 24}, "CRUCIBLE_TEST_EXIT=7")
	spec.StartOnAttach = true
	h := startHostIn(t, shortRuntimeDir(t), spec)

	good := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	good.out.waitFor(t, "READY", testTimeout)
	good.in.send(t, "\n")

	// A second view that never reads must not slow the first one down.
	stuck := dialRaw(t, h.sockPath)
	defer func() { _ = stuck.Close() }()
	if uc, ok := stuck.(*net.UnixConn); ok {
		_ = uc.SetReadBuffer(4096)
	}
	if err := writeFrame(stuck, frameHello, encodeSize(Size{Cols: 80, Rows: 24})); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	res := good.wait(t, 30*time.Second)
	if res.err != nil {
		t.Fatalf("Attach error: %v", res.err)
	}
	if res.code != 7 {
		t.Errorf("Attach exit code = %d, want 7", res.code)
	}
	if !strings.Contains(good.out.String(), "FINAL") {
		t.Errorf("active view did not receive the final output")
	}

	expectClosed(t, stuck)

	if hostRes := h.wait(t, 30*time.Second); hostRes.code != 7 {
		t.Errorf("Host exit code = %d, want 7", hostRes.code)
	}
}

// TestSlowViewReceivesFullOutputAndExit is the slow-terminal reproduction: a
// view reading at about 200 KB/s must receive every byte of a large output, in
// order, and the exit code, even though the harness exits while the view is
// still behind. It runs three times and also exercises the stall clock while
// the reader is steady.
func TestSlowViewReceivesFullOutputAndExit(t *testing.T) {
	oldHigh, oldLow := activeHighWater, activeLowWater
	oldStall, oldPoll := activeStallTimeout, activeStallPoll
	oldCoalesce := outputCoalesceDelay
	activeHighWater = 128 << 10
	activeLowWater = 32 << 10
	activeStallTimeout = 5 * time.Second
	activeStallPoll = 20 * time.Millisecond
	outputCoalesceDelay = 0
	t.Cleanup(func() {
		activeHighWater = oldHigh
		activeLowWater = oldLow
		activeStallTimeout = oldStall
		activeStallPoll = oldPoll
		outputCoalesceDelay = oldCoalesce
	})

	for run := 0; run < 3; run++ {
		id, err := NewID()
		if err != nil {
			t.Fatalf("run %d: NewID: %v", run, err)
		}
		spec := Spec{
			ID:            id,
			Name:          "seq",
			Argv:          []string{"sh", "-c", "seq 1 100000; exit 3"},
			Dir:           t.TempDir(),
			Env:           os.Environ(),
			Size:          Size{Cols: 80, Rows: 24},
			ReplayBytes:   4 << 20,
			StartOnAttach: true,
		}
		h := startHostIn(t, shortRuntimeDir(t), spec)

		in := newInputPipe()
		out := newRateWriter(200 * 1024)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan attachResult, 1)
		go func() {
			code, err := Attach(ctx, h.sockPath, in, out, Size{Cols: 80, Rows: 24}, nil)
			done <- attachResult{code: code, err: err}
		}()

		var res attachResult
		select {
		case res = <-done:
		case <-time.After(30 * time.Second):
			t.Fatalf("run %d: Attach did not finish; got %d bytes", run, len(out.String()))
		}
		in.close()
		cancel()

		if res.err != nil {
			t.Fatalf("run %d: Attach error: %v", run, res.err)
		}
		if res.code != 3 {
			t.Fatalf("run %d: Attach exit code = %d, want 3", run, res.code)
		}

		var want bytes.Buffer
		for i := 1; i <= 100000; i++ {
			fmt.Fprintf(&want, "%d\r\n", i)
		}
		got := out.String()
		if got != want.String() {
			t.Fatalf("run %d: output length = %d, want %d", run, len(got), want.Len())
		}

		if hostRes := h.wait(t, 10*time.Second); hostRes.code != 3 {
			t.Errorf("run %d: Host exit code = %d, want 3", run, hostRes.code)
		}
	}
}

// throttledConn simulates a view connection whose reader consumes bytes at a
// fixed rate. A Write blocks until the reader has consumed the bytes, and the
// write deadline behaves like a socket deadline: if the whole buffer cannot be
// written before it, the write fails.
type throttledConn struct {
	net.Conn

	rate int

	mu       sync.Mutex
	written  int
	start    time.Time
	deadline time.Time
}

func (c *throttledConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.start.IsZero() {
		c.start = time.Now()
	}
	finish := c.start.Add(time.Duration(float64(c.written+len(p)) / float64(c.rate) * float64(time.Second)))
	if !c.deadline.IsZero() && finish.After(c.deadline) {
		if wait := time.Until(c.deadline); wait > 0 {
			time.Sleep(wait)
		}
		return 0, os.ErrDeadlineExceeded
	}
	if wait := time.Until(finish); wait > 0 {
		time.Sleep(wait)
	}
	c.written += len(p)
	return len(p), nil
}

func (c *throttledConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

// TestSlowSteadyViewProgressesPerPiece reproduces the ~15 KB/s stall: writing
// a whole frame in one call takes longer than the stall timeout, but writing it
// in progressChunkSize pieces records progress after each piece, so a steady
// reader is never dropped.
func TestSlowSteadyViewProgressesPerPiece(t *testing.T) {
	oldStall := activeStallTimeout
	activeStallTimeout = time.Second
	t.Cleanup(func() { activeStallTimeout = oldStall })

	conn := &throttledConn{rate: 15 * 1024}
	v := &view{
		conn:         conn,
		progress:     make(chan struct{}, 32),
		lastProgress: time.Now(),
	}
	h := &host{}

	payload := bytes.Repeat([]byte("x"), outputChunkSize)
	start := time.Now()
	if err := h.writeFrameToView(v, frameOutput, payload); err != nil {
		t.Fatalf("writing a %d-byte frame at 15 KB/s failed: %v", len(payload), err)
	}
	if elapsed := time.Since(start); elapsed < 2*time.Second {
		t.Errorf("the throttled write took %s, want at least 2s for %d bytes at 15 KB/s", elapsed, len(payload))
	}

	signals := 0
drainProgress:
	for {
		select {
		case <-v.progress:
			signals++
		default:
			break drainProgress
		}
	}
	want := (5 + len(payload) + progressChunkSize - 1) / progressChunkSize
	if signals != want {
		t.Errorf("progress recorded %d times, want once per %d-byte piece (%d)", signals, progressChunkSize, want)
	}
	conn.mu.Lock()
	deadline := conn.deadline
	conn.mu.Unlock()
	if !deadline.IsZero() {
		t.Errorf("write deadline was left set to %s", deadline)
	}
	v.mu.Lock()
	last := v.lastProgress
	v.mu.Unlock()
	if !last.After(start) {
		t.Error("lastProgress was not advanced by the completed pieces")
	}
}

// TestGrandchildFloodDoesNotKeepHolderAlive reproduces the endless-grandchild
// hang: the harness starts a detached process that floods the PTY and then
// exits with code 3. A slow view must still receive the exit code within a few
// seconds, because the post-exit drain is bounded and stops reading once the
// active view is at its high-water mark.
func TestGrandchildFloodDoesNotKeepHolderAlive(t *testing.T) {
	oldHigh, oldLow := activeHighWater, activeLowWater
	oldStall, oldPoll := activeStallTimeout, activeStallPoll
	oldCoalesce := outputCoalesceDelay
	activeHighWater = 128 << 10
	activeLowWater = 32 << 10
	activeStallTimeout = 2 * time.Second
	activeStallPoll = 20 * time.Millisecond
	outputCoalesceDelay = 0
	t.Cleanup(func() {
		activeHighWater = oldHigh
		activeLowWater = oldLow
		activeStallTimeout = oldStall
		activeStallPoll = oldPoll
		outputCoalesceDelay = oldCoalesce
	})

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	spec := harnessSpec(t, "grandchild", Size{Cols: 80, Rows: 24},
		"CRUCIBLE_TEST_EXIT=3",
		"CRUCIBLE_TEST_GRANDCHILD_PID_FILE="+pidFile)
	spec.StartOnAttach = true
	h := startHostIn(t, shortRuntimeDir(t), spec)

	// The grandchild is detached in its own session; the holder no longer owns
	// it, so the test must kill it explicitly.
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile) // #nosec G304 -- test fixture path
		if err != nil {
			return
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 0 {
			return
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})

	in := newInputPipe()
	out := newRateWriter(500 * 1024)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan attachResult, 1)
	go func() {
		code, err := Attach(ctx, h.sockPath, in, out, Size{Cols: 80, Rows: 24}, nil)
		done <- attachResult{code: code, err: err}
	}()

	var res attachResult
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		cancel()
		in.close()
		t.Fatalf("Attach did not return while a grandchild flooded the PTY; got %d bytes", len(out.String()))
	}
	in.close()
	cancel()

	if res.err != nil {
		t.Fatalf("Attach error: %v", res.err)
	}
	if res.code != 3 {
		t.Fatalf("Attach exit code = %d, want 3", res.code)
	}
	if !strings.Contains(out.String(), "READY") {
		t.Errorf("output does not contain READY")
	}
	if hostRes := h.wait(t, 10*time.Second); hostRes.code != 3 {
		t.Errorf("Host exit code = %d, want 3", hostRes.code)
	}
}

// TestContinuousInputKeepsOutputAndExit checks that typing while the harness
// exits does not turn a failed input send into a detach: the output and exit
// code must still be delivered.
func TestContinuousInputKeepsOutputAndExit(t *testing.T) {
	for run := 0; run < 40; run++ {
		spec := harnessSpec(t, "exit", Size{Cols: 80, Rows: 24}, "CRUCIBLE_TEST_EXIT=3")
		spec.StartOnAttach = true
		h := startHostIn(t, shortRuntimeDir(t), spec)

		in := newContinuousReader()
		out := newSyncBuffer()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan attachResult, 1)
		go func() {
			code, err := Attach(ctx, h.sockPath, in, out, Size{Cols: 80, Rows: 24}, nil)
			done <- attachResult{code: code, err: err}
		}()

		var res attachResult
		select {
		case res = <-done:
		case <-time.After(10 * time.Second):
			in.close()
			cancel()
			t.Fatalf("run %d: Attach did not finish; output:\n%s", run, out.String())
		}
		in.close()
		cancel()

		if res.err != nil {
			t.Fatalf("run %d: Attach error: %v", run, res.err)
		}
		if res.code != 3 {
			t.Fatalf("run %d: Attach exit code = %d, want 3", run, res.code)
		}
		if !strings.Contains(out.String(), "FINAL") {
			t.Fatalf("run %d: output does not contain FINAL:\n%s", run, out.String())
		}

		h.wait(t, 10*time.Second)
	}
}

// TestFocusStateResyncedWhenViewBecomesActive reproduces the two-terminal focus
// bug: B reports focus-in while it is not active, so the report is dropped. When
// the user types in B and it becomes active, the holder must re-apply B's last
// focus state, or the harness still believes the terminal is unfocused.
func TestFocusStateResyncedWhenViewBecomesActive(t *testing.T) {
	spec := harnessSpec(t, "focus", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHostIn(t, shortRuntimeDir(t), spec)

	a := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	a.out.waitFor(t, "READY", testTimeout)

	b := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	// B's attach makes it active; its default focus state (focused) is applied.
	b.out.waitForCount(t, "FOCUS I", 1, testTimeout)

	// A types, becoming active again; its remembered state is focused.
	a.in.send(t, "a")
	b.out.waitForCount(t, "FOCUS I", 2, testTimeout)

	// B reports focus-in while A is active. The report must be remembered but
	// not delivered.
	b.in.send(t, "\x1b[I")
	time.Sleep(200 * time.Millisecond)
	if got := strings.Count(b.out.String(), "FOCUS I"); got != 2 {
		t.Errorf("a non-active view's focus report was delivered: FOCUS I count = %d, want 2", got)
	}

	// Typing in B activates it and re-applies the remembered focus-in.
	b.in.send(t, "b")
	b.out.waitForCount(t, "FOCUS I", 3, testTimeout)

	// A reports focus-out while B is active; it is remembered but dropped.
	a.in.send(t, "\x1b[O")
	time.Sleep(200 * time.Millisecond)
	if got := strings.Count(b.out.String(), "FOCUS O"); got != 0 {
		t.Errorf("a non-active view's focus-out was delivered: FOCUS O count = %d, want 0", got)
	}

	// Typing in A activates it and re-applies the remembered focus-out.
	a.in.send(t, "c")
	b.out.waitForCount(t, "FOCUS O", 1, testTimeout)
	if got := strings.Count(b.out.String(), "FOCUS I"); got != 3 {
		t.Errorf("activating A with a remembered focus-out wrote focus-in: FOCUS I count = %d, want 3", got)
	}
}

// TestFocusStateResyncedWhenViewIsPromoted checks that when the active view
// leaves, the promoted view's remembered focus state is applied.
func TestFocusStateResyncedWhenViewIsPromoted(t *testing.T) {
	spec := harnessSpec(t, "focus", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHostIn(t, shortRuntimeDir(t), spec)

	a := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	a.out.waitFor(t, "READY", testTimeout)

	b := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	b.out.waitForCount(t, "FOCUS I", 1, testTimeout)

	// A becomes active again.
	a.in.send(t, "a")
	b.out.waitForCount(t, "FOCUS I", 2, testTimeout)

	// B reports focus-out while it is not active; the report is dropped but
	// remembered.
	b.in.send(t, "\x1b[O")
	time.Sleep(200 * time.Millisecond)
	if got := strings.Count(b.out.String(), "FOCUS O"); got != 0 {
		t.Errorf("a non-active view's focus-out was delivered: FOCUS O count = %d, want 0", got)
	}

	// A detaches; B is promoted and its remembered focus-out is applied.
	a.cancel()
	if res := a.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching A returned (%d, %v), want ErrDetached", res.code, res.err)
	}
	b.out.waitForCount(t, "FOCUS O", 1, testTimeout)
}

// TestDrainBudgetReadsTailBeforeBackPressure pins the drain budget directly:
// when the active view is above the high-water mark, the first bytes of the
// residual PTY output must be read without waiting for the view, or the tail is
// discarded when the drain deadline expires. Without a budget the reader pauses
// before reading anything.
func TestDrainBudgetReadsTailBeforeBackPressure(t *testing.T) {
	oldHigh, oldLow := activeHighWater, activeLowWater
	activeHighWater = 4 << 10
	activeLowWater = 1 << 10
	t.Cleanup(func() {
		activeHighWater = oldHigh
		activeLowWater = oldLow
	})

	const marker = "TAIL-MARKER"

	run := func(t *testing.T, budget int, stopAfter time.Duration) []byte {
		t.Helper()
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		t.Cleanup(func() { _ = pr.Close() })

		h := &host{
			buf:      newReplayBuffer(64 << 10),
			views:    make(map[*view]struct{}),
			modes:    newModeTracker(),
			ptmx:     pr,
			readDone: make(chan struct{}),
			readStop: make(chan struct{}),
		}
		v := &view{
			done:         make(chan struct{}),
			progress:     make(chan struct{}, 1),
			size:         Size{Cols: 80, Rows: 24},
			lastProgress: time.Now(),
			attached:     time.Now(),
			lastActive:   time.Now(),
			focus:        'I',
		}
		v.cond = sync.NewCond(&v.mu)
		h.views[v] = struct{}{}
		h.active = v

		// The view is already above the high-water mark, as it is when the
		// harness exits while a slow view is behind.
		v.mu.Lock()
		v.buf = bytes.Repeat([]byte("p"), activeHighWater+1)
		v.mu.Unlock()

		h.mu.Lock()
		h.draining = true
		h.drainBudget = budget
		h.mu.Unlock()

		if _, err := pw.WriteString(marker); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		_ = pw.Close()
		if stopAfter > 0 {
			go func() {
				time.Sleep(stopAfter)
				close(h.readStop)
			}()
		}
		go h.readPTY()
		<-h.readDone

		v.mu.Lock()
		defer v.mu.Unlock()
		return append([]byte(nil), v.buf...)
	}

	t.Run("budget reads tail", func(t *testing.T) {
		out := run(t, drainBudgetBytes, 0)
		if !bytes.HasSuffix(out, []byte(marker)) {
			t.Errorf("drain output does not end with %q; got %d bytes", marker, len(out))
		}
	})

	t.Run("no budget pauses", func(t *testing.T) {
		out := run(t, 0, 50*time.Millisecond)
		if bytes.Contains(out, []byte(marker)) {
			t.Errorf("drain read the tail without a budget; last 32 bytes = %q",
				out[max(0, len(out)-32):])
		}
	})
}

// TestPostExitDrainDeliversTailToSlowView reproduces the tail-loss bug: the
// harness exits while the active view is above the high-water mark, and the view
// reads so slowly that the old drain's wait for low water exceeded drainTimeout,
// discarding the PTY buffer that held the marker. The drain budget must read the
// tail before back-pressure applies.
//
// The exact timing depends on kernel socket slack, so
// TestDrainBudgetReadsTailBeforeBackPressure pins the budget deterministically.
func TestPostExitDrainDeliversTailToSlowView(t *testing.T) {
	oldHigh, oldLow := activeHighWater, activeLowWater
	oldStall, oldPoll := activeStallTimeout, activeStallPoll
	oldCoalesce := outputCoalesceDelay
	activeHighWater = 256 << 10
	activeLowWater = 64 << 10
	// The view sleeps for six seconds before reading; keep the stall timeout
	// above that so the pause itself does not disconnect it.
	activeStallTimeout = 10 * time.Second
	activeStallPoll = 20 * time.Millisecond
	outputCoalesceDelay = 0
	t.Cleanup(func() {
		activeHighWater = oldHigh
		activeLowWater = oldLow
		activeStallTimeout = oldStall
		activeStallPoll = oldPoll
		outputCoalesceDelay = oldCoalesce
	})

	const n = 700000
	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	spec := Spec{
		ID:   id,
		Name: "tail",
		Argv: []string{"sh", "-c",
			fmt.Sprintf("sleep 1; head -c %d /dev/zero | tr '\\0' x; echo TAIL-MARKER; exit 3", n)},
		Dir:           t.TempDir(),
		Env:           os.Environ(),
		Size:          Size{Cols: 80, Rows: 24},
		ReplayBytes:   4 << 20,
		StartOnAttach: true,
	}
	h := startHostIn(t, shortRuntimeDir(t), spec)

	conn := dialRaw(t, h.sockPath)
	defer func() { _ = conn.Close() }()
	if uc, ok := conn.(*net.UnixConn); ok {
		// Reduce the receive buffer to limit the kernel socket slack, so the
		// holder is more likely to pause at the high-water mark instead of
		// pushing the whole output into the socket.
		_ = uc.SetReadBuffer(4096)
	}
	if err := writeFrame(conn, frameHello, encodeSize(Size{Cols: 80, Rows: 24})); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	// Do not read for six seconds. The holder pauses at high water, the harness
	// blocks, and its marker stays in the PTY buffer.
	time.Sleep(6 * time.Second)
	if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}

	var out bytes.Buffer
	code := -1
	start := time.Now()
readLoop:
	for {
		typ, payload, err := readFrame(conn)
		if err != nil {
			t.Fatalf("read frame: %v (got %d output bytes)", err, out.Len())
		}
		switch typ {
		case frameOutput:
			out.Write(payload)
			// Read at about 50 KB/s. Draining the ~192 KB from high water to
			// low water then takes longer than drainTimeout.
			target := time.Duration(float64(out.Len()) / float64(50*1024) * float64(time.Second))
			if elapsed := time.Since(start); target > elapsed {
				time.Sleep(target - elapsed)
			}
		case frameExit:
			var ok bool
			code, ok = decodeExit(payload)
			if !ok {
				t.Fatalf("malformed exit frame")
			}
			break readLoop
		case frameError:
			t.Fatalf("unexpected error frame: %q", payload)
		default:
			t.Fatalf("unexpected frame type %d", typ)
		}
	}

	if code != 3 {
		t.Errorf("exit code = %d, want 3", code)
	}
	want := strings.Repeat("x", n) + "TAIL-MARKER\r\n"
	got := out.String()
	if got != want {
		t.Errorf("output length = %d, want %d", len(got), len(want))
		if !strings.HasSuffix(got, "TAIL-MARKER\r\n") {
			t.Errorf("output does not end with TAIL-MARKER: last 64 bytes = %q",
				got[max(0, len(got)-64):])
		}
	}

	if hostRes := h.wait(t, 15*time.Second); hostRes.code != 3 {
		t.Errorf("Host exit code = %d, want 3", hostRes.code)
	}
}

// TestRemainingViewTakesOverWhenActiveLeaves checks that when the active view
// detaches, the most recent remaining view becomes active and its size is
// applied.
func TestRemainingViewTakesOverWhenActiveLeaves(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	first := startAttach(t, h.sockPath, Size{Cols: 90, Rows: 30}, nil)
	first.out.waitFor(t, "SIZE 90 30", testTimeout)

	second := startAttach(t, h.sockPath, Size{Cols: 100, Rows: 30}, nil)
	// Register the second view and make it active before it leaves. The echoed
	// SIZE proves the effective size after the attach.
	second.in.send(t, "second\n")
	second.out.waitFor(t, "GOT second", testTimeout)
	second.out.waitForLastSize(t, 90, 30, testTimeout)

	second.cancel()
	if res := second.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching second view returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	// The remaining view still works after the active one leaves; its input
	// round trip reports the current size.
	first.in.send(t, "still-here\n")
	first.out.waitFor(t, "GOT still-here", testTimeout)
	first.out.waitForLastSize(t, 90, 30, testTimeout)
}

func TestMalformedFramesDisconnectOnlyThatView(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	good := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	good.out.waitFor(t, "ID "+spec.ID, testTimeout)

	t.Run("data before hello", func(t *testing.T) {
		conn := dialRaw(t, h.sockPath)
		if err := writeFrame(conn, frameInput, []byte("early")); err != nil {
			t.Fatalf("write frame: %v", err)
		}
		expectClosed(t, conn)
	})

	t.Run("oversized length", func(t *testing.T) {
		conn := dialRaw(t, h.sockPath)
		// Type input, length maxPayload+1.
		header := []byte{frameInput, 0x00, 0x10, 0x00, 0x01}
		if _, err := conn.Write(header); err != nil {
			t.Fatalf("write header: %v", err)
		}
		expectClosed(t, conn)
	})

	t.Run("unknown type after hello", func(t *testing.T) {
		conn := dialRaw(t, h.sockPath)
		if err := writeFrame(conn, frameHello, encodeSize(Size{Cols: 80, Rows: 24})); err != nil {
			t.Fatalf("write hello: %v", err)
		}
		if err := writeFrame(conn, 42, nil); err != nil {
			t.Fatalf("write unknown frame: %v", err)
		}
		expectClosed(t, conn)
	})

	good.in.send(t, "still here\n")
	good.out.waitFor(t, "GOT still here", testTimeout)
}
