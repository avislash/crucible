package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testTimeout is deliberately generous so condition waits survive a loaded
// machine.
const testTimeout = 30 * time.Second

// syncBuffer is a goroutine-safe output sink that wakes waiters on every write.
type syncBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	notify chan struct{}
}

func newSyncBuffer() *syncBuffer {
	return &syncBuffer{notify: make(chan struct{})}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	close(b.notify)
	b.notify = make(chan struct{})
	b.mu.Unlock()
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitFor waits until the buffer contains sub or the timeout expires.
func (b *syncBuffer) waitFor(t *testing.T, sub string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		// Check the buffer and capture the notify channel under one lock. If
		// they were read under separate locks, a write between them would
		// close the old channel and leave this waiter on the new, unclosed one
		// until the timeout expires even though the data is already present.
		b.mu.Lock()
		out := b.buf.String()
		if strings.Contains(out, sub) {
			b.mu.Unlock()
			return
		}
		ch := b.notify
		b.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q; output so far:\n%s", sub, out)
		}
		select {
		case <-ch:
		case <-time.After(time.Until(deadline)):
		}
	}
}

// waitForCount waits until the buffer contains at least want occurrences of
// sub.
func (b *syncBuffer) waitForCount(t *testing.T, sub string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		b.mu.Lock()
		out := b.buf.String()
		got := strings.Count(out, sub)
		if got >= want {
			b.mu.Unlock()
			return
		}
		ch := b.notify
		b.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d occurrences of %q (got %d); output so far:\n%s",
				want, sub, got, out)
		}
		select {
		case <-ch:
		case <-time.After(time.Until(deadline)):
		}
	}
}

// waitForLastSize waits until the most recent complete "SIZE cols rows" line
// reports the given size.
func (b *syncBuffer) waitForLastSize(t *testing.T, cols, rows uint16, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		b.mu.Lock()
		out := b.buf.String()
		size, ok := lastSize(out)
		if ok && size.Cols == cols && size.Rows == rows {
			b.mu.Unlock()
			return
		}
		ch := b.notify
		b.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for last SIZE %d %d; last was %d %d; output so far:\n%s",
				cols, rows, size.Cols, size.Rows, out)
		}
		select {
		case <-ch:
		case <-time.After(time.Until(deadline)):
		}
	}
}

func lastSize(output string) (Size, bool) {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "SIZE ") {
			continue
		}
		var cols, rows int
		if _, err := fmt.Sscanf(line, "SIZE %d %d", &cols, &rows); err != nil {
			return Size{}, false
		}
		return Size{Cols: uint16(cols), Rows: uint16(rows)}, true // #nosec G115 -- sizes are small
	}
	return Size{}, false
}

// slowWriter is a goroutine-safe output sink that pauses on every write, so a
// view drains its holder buffer slowly but steadily.
type slowWriter struct {
	delay time.Duration

	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *slowWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// rateWriter is a goroutine-safe output sink that consumes bytes at a fixed
// rate, so a view drains slowly but steadily.
type rateWriter struct {
	rate int // bytes per second

	mu      sync.Mutex
	buf     bytes.Buffer
	written int
	start   time.Time
}

func newRateWriter(rate int) *rateWriter {
	return &rateWriter{rate: rate, start: time.Now()}
}

func (w *rateWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	w.written += n
	target := time.Duration(float64(w.written) / float64(w.rate) * float64(time.Second))
	if elapsed := time.Since(w.start); target > elapsed {
		time.Sleep(target - elapsed)
	}
	return n, err
}

func (w *rateWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// continuousReader keeps producing lines until closed, so a view is still
// typing while the harness exits.
type continuousReader struct {
	stop chan struct{}
	once sync.Once
}

func newContinuousReader() *continuousReader {
	return &continuousReader{stop: make(chan struct{})}
}

func (r *continuousReader) Read(p []byte) (int, error) {
	select {
	case <-r.stop:
		return 0, io.EOF
	default:
	}
	time.Sleep(time.Millisecond)
	return copy(p, "x\n"), nil
}

func (r *continuousReader) close() {
	r.once.Do(func() { close(r.stop) })
}

// inputPipe feeds bytes to Attach and reports end of file when closed.
type inputPipe struct {
	ch        chan []byte
	remainder []byte
	once      sync.Once
}

func newInputPipe() *inputPipe {
	return &inputPipe{ch: make(chan []byte, 64)}
}

func (p *inputPipe) Read(b []byte) (int, error) {
	for len(p.remainder) == 0 {
		data, ok := <-p.ch
		if !ok {
			return 0, io.EOF
		}
		p.remainder = data
	}
	n := copy(b, p.remainder)
	p.remainder = p.remainder[n:]
	return n, nil
}

func (p *inputPipe) send(t *testing.T, s string) {
	t.Helper()
	select {
	case p.ch <- []byte(s):
	case <-time.After(testTimeout):
		t.Fatalf("could not send input %q", s)
	}
}

func (p *inputPipe) close() {
	p.once.Do(func() { close(p.ch) })
}

type hostResult struct {
	code int
	err  error
}

type hostRun struct {
	runtimeDir string
	sockPath   string
	cancel     context.CancelFunc
	done       chan hostResult

	mu     sync.Mutex
	result *hostResult
}

// startHost starts Host in the background on a short runtime folder and waits
// until the harness is running and its metadata has been published. The short
// folder keeps the session socket under the Unix path limit even when TMPDIR is
// long, as it is on macOS.
func startHost(t *testing.T, spec Spec) *hostRun {
	t.Helper()
	return startHostIn(t, shortRuntimeDir(t), spec)
}

// startHostIn is startHost with a caller-chosen runtime folder, for tests that
// need a specific folder.
func startHostIn(t *testing.T, runtimeDir string, spec Spec) *hostRun {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	h := &hostRun{
		runtimeDir: runtimeDir,
		sockPath:   SocketPath(runtimeDir, spec.ID),
		cancel:     cancel,
		done:       make(chan hostResult, 1),
	}
	go func() {
		code, err := Host(ctx, runtimeDir, spec)
		h.done <- hostResult{code: code, err: err}
	}()
	t.Cleanup(func() {
		cancel()
		h.wait(t, 15*time.Second)
	})

	waitForMetaOrHost(t, h, metaPath(runtimeDir, spec.ID))
	return h
}

// waitForMetaOrHost waits for a holder's metadata, but reports the holder's
// real error if it returned before publishing the metadata. Without this, a
// test with an overlong socket path would only time out and hide the reason.
func waitForMetaOrHost(t *testing.T, h *hostRun, path string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case res := <-h.done:
			h.mu.Lock()
			h.result = &res
			h.mu.Unlock()
			if res.err != nil {
				t.Fatalf("Host failed before publishing metadata: %v", res.err)
			}
			t.Fatalf("Host returned before publishing metadata (code %d)", res.code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *hostRun) wait(t *testing.T, timeout time.Duration) hostResult {
	t.Helper()
	h.mu.Lock()
	if h.result != nil {
		res := *h.result
		h.mu.Unlock()
		return res
	}
	h.mu.Unlock()

	select {
	case res := <-h.done:
		h.mu.Lock()
		h.result = &res
		h.mu.Unlock()
		return res
	case <-time.After(timeout):
		t.Fatalf("host did not exit within %v", timeout)
		return hostResult{}
	}
}

type attachResult struct {
	code int
	err  error
}

type attachRun struct {
	in     *inputPipe
	out    *syncBuffer
	cancel context.CancelFunc
	done   chan attachResult

	mu     sync.Mutex
	result *attachResult
}

// startAttach attaches a view in the background.
func startAttach(t *testing.T, sockPath string, size Size, resize <-chan Size) *attachRun {
	t.Helper()

	in := newInputPipe()
	out := newSyncBuffer()
	ctx, cancel := context.WithCancel(context.Background())
	a := &attachRun{
		in:     in,
		out:    out,
		cancel: cancel,
		done:   make(chan attachResult, 1),
	}
	go func() {
		code, err := Attach(ctx, sockPath, in, out, size, resize)
		a.done <- attachResult{code: code, err: err}
	}()
	t.Cleanup(func() {
		cancel()
		in.close()
		a.wait(t, testTimeout)
	})
	return a
}

func (a *attachRun) wait(t *testing.T, timeout time.Duration) attachResult {
	t.Helper()
	a.mu.Lock()
	if a.result != nil {
		res := *a.result
		a.mu.Unlock()
		return res
	}
	a.mu.Unlock()

	select {
	case res := <-a.done:
		a.mu.Lock()
		a.result = &res
		a.mu.Unlock()
		return res
	case <-time.After(timeout):
		t.Fatalf("attach did not return within %v", timeout)
		return attachResult{}
	}
}

// harnessSpec builds a Spec that re-executes the test binary as a fake harness.
func harnessSpec(t *testing.T, mode string, size Size, extraEnv ...string) Spec {
	t.Helper()

	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatalf("absolute test binary path: %v", err)
	}

	env := append(os.Environ(), "CRUCIBLE_TEST_HARNESS="+mode)
	env = append(env, extraEnv...)
	return Spec{
		ID:          id,
		Name:        "test",
		Argv:        []string{self},
		Dir:         t.TempDir(),
		Env:         env,
		Size:        size,
		ReplayBytes: 64 << 10,
	}
}

type holderProcess struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	done   chan error

	mu     sync.Mutex
	result *error
}

// startHolderProcess runs Host in a separate process (the test binary in its
// holder mode), which exits as soon as Host returns.
func startHolderProcess(t *testing.T, runtimeDir, id, harnessMode, dir string, extraEnv ...string) *holderProcess {
	t.Helper()

	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatalf("absolute test binary path: %v", err)
	}

	env := make([]string, 0, len(os.Environ())+6)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CRUCIBLE_TEST_HOLDER=") || strings.HasPrefix(kv, "CRUCIBLE_TEST_HARNESS=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"CRUCIBLE_TEST_HOLDER=1",
		"CRUCIBLE_TEST_RUNTIME_DIR="+runtimeDir,
		"CRUCIBLE_TEST_SESSION_ID="+id,
		"CRUCIBLE_TEST_HARNESS_MODE="+harnessMode,
		"CRUCIBLE_TEST_DIR="+dir,
	)
	env = append(env, extraEnv...)

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, self) // #nosec G204,G702 -- re-exec the test binary as the holder
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start holder process: %v", err)
	}

	h := &holderProcess{cmd: cmd, cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- cmd.Wait() }()
	t.Cleanup(func() {
		cancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = h.wait(t, 5*time.Second)
	})
	return h
}

func (h *holderProcess) wait(t *testing.T, timeout time.Duration) error {
	t.Helper()
	h.mu.Lock()
	if h.result != nil {
		err := *h.result
		h.mu.Unlock()
		return err
	}
	h.mu.Unlock()

	select {
	case err := <-h.done:
		h.mu.Lock()
		h.result = &err
		h.mu.Unlock()
		return err
	case <-time.After(timeout):
		t.Fatalf("holder process did not exit within %v", timeout)
		return nil
	}
}

func waitForPath(t *testing.T, path string) {
	t.Helper()
	waitForPathWithin(t, path, testTimeout)
}

// waitForPathWithin is waitForPath with an explicit timeout, for tests that
// start a separate race-instrumented process and need more than testTimeout.
func waitForPathWithin(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func dialRaw(t *testing.T, sockPath string) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		t.Fatalf("dial %s: %v", sockPath, err)
	}
	return conn
}

// expectClosed asserts that the holder closes conn, failing if it stays open.
func expectClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	defer func() { _ = conn.Close() }()

	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 4096)
	for {
		_, err := conn.Read(buf)
		if err == nil {
			continue
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("holder did not close the connection")
		}
		return
	}
}
