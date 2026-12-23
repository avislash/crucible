package session

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// startOnAttachTimeout is how long a session with StartOnAttach waits for its
// first view before giving up. It is a variable so tests can shorten it.
var startOnAttachTimeout = 30 * time.Second

// activeStallTimeout is how long a view may stop making progress while the PTY
// reader is paused (or while its writer is draining at exit) before it is
// disconnected. It is a variable so tests can shorten it.
var activeStallTimeout = 10 * time.Second

// activeStallPoll bounds how often the holder rechecks a draining view.
var activeStallPoll = 50 * time.Millisecond

// activeHighWater and activeLowWater are the pending-output marks at which the
// PTY reader pauses and resumes for the active view. They are variables so
// tests can make back-pressure easier to reach.
var (
	activeHighWater = 1 << 20
	activeLowWater  = 256 << 10
	// nonActiveBehind is the minimum distance a non-active view may fall behind
	// before it is disconnected. Non-active views never pause the reader. The
	// actual per-view limit follows a larger replay size. It is a variable so
	// tests can make the pending limit easier to reach.
	nonActiveBehind = 8 << 20
)

// outputCoalesceDelay is how long a writer waits for more output before sending
// a partial frame. It keeps a burst of tiny PTY reads from becoming a burst of
// tiny frames. It is a variable so tests can remove the delay.
var outputCoalesceDelay = time.Millisecond

const (
	// outputChunkSize bounds each output frame sent to a view.
	outputChunkSize = 32 << 10
	// progressChunkSize is how much of a frame is written at a time. Progress
	// is recorded after each piece, so a slow reader that keeps consuming is
	// never considered stalled.
	progressChunkSize = 4 << 10
	// helloTimeout is how long a new connection may take to send its hello.
	helloTimeout = 10 * time.Second
	// drainTimeout bounds how long the holder waits for final PTY output when
	// no view is behind, so a grandchild holding the PTY cannot hang it.
	drainTimeout = 2 * time.Second
	// drainBudgetBytes is how much residual PTY output the drain reads without
	// pausing for the active view. This delivers the tail of a finite output to
	// a slow view; after the budget, the high-water pause applies and the
	// drainTimeout deadline still bounds the phase.
	drainBudgetBytes = 1 << 20
	// defaultRedrawDelay is the pause between the two widths used to force a
	// redraw. A host copies it (or a test override) into h.redrawDelay.
	defaultRedrawDelay = 50 * time.Millisecond
	// eagainRetryDelay is how long to wait before retrying a PTY read or write
	// that reported EAGAIN on a non-blocking descriptor not backed by the
	// runtime poller. This should not happen for a pollable master, but the
	// fallback keeps a platform without poller support from ending the session.
	eagainRetryDelay = 10 * time.Millisecond
	// terminateGrace is how long the harness gets to react to SIGHUP.
	terminateGrace = 5 * time.Second
	// startErrorFlushTimeout bounds how long Host waits for a start-error frame
	// to be written before the holder exits.
	startErrorFlushTimeout = 3 * time.Second

	defaultCols = 80
	defaultRows = 24
)

// winsizeFunc applies a terminal size to a PTY descriptor.
type winsizeFunc func(fd int, ws *unix.Winsize) error

// host is the holder state for one session.
type host struct {
	mu      sync.Mutex
	buf     *replayBuffer
	views   map[*view]struct{}
	active  *view
	exiting bool
	// ptmx is a poller-backed, non-blocking master when the platform can
	// register it with the runtime poller; otherwise it is the original
	// blocking master. PTY operations go through SyscallConn so the code does
	// not rely on Fd() side effects.
	ptmx    *os.File
	writeMu sync.Mutex
	modes   *modeTracker
	// appliedSize is the size most recently set on the PTY, guarded by mu. It
	// lets applySizeLocked skip redundant Setsize calls.
	appliedSize Size
	// redrawDelay is how long this host's redraw nudge lasts.
	redrawDelay time.Duration
	// setWinsize applies a terminal size to a PTY descriptor. It is a field so
	// tests can record calls without touching shared state.
	setWinsize winsizeFunc
	// nudgeCount is the number of redraw nudges in progress. While it is
	// non-zero, applySizeLocked leaves the PTY alone: other paths record view
	// sizes, and the last nudge to finish restores the effective size.
	// nudgeSize is the effective size when the first overlapping nudge started.
	nudgeCount int
	nudgeSize  Size

	readDone    chan struct{}
	readStop    chan struct{}
	draining    bool
	drainBudget int

	// Harness start state. cmd and spec are prepared by Host; the harness is
	// started once, either immediately or when the first view attaches.
	cmd            *exec.Cmd
	spec           Spec
	metaFile       string
	startOnAttach  bool
	started        bool
	startErr       error
	startCh        chan struct{}
	startChOnce    sync.Once
	startErrorDone chan struct{}
	startErrorOnce sync.Once
	waitCh         chan error
}

// view is one attached terminal. Output is kept in a byte buffer rather than a
// frame queue, so a burst of tiny writes is coalesced into a few frames.
type view struct {
	conn      net.Conn
	done      chan struct{}
	closeOnce sync.Once
	cond      *sync.Cond

	mu           sync.Mutex
	closed       bool
	buf          []byte
	ctrl         []outFrame
	lastProgress time.Time
	pauseStart   time.Time
	progress     chan struct{}
	size         Size // guarded by host.mu; read when computing the effective size
	limit        int

	// region is the scroll region currently applied to this view: the shared
	// Rows when the view is taller than the shared height, or 0 when no region
	// is applied. Guarded by host.mu, like size.
	region uint16
	// rewriter scans the view's harness output. It rewrites region resets
	// while the view is taller and holds incomplete harness sequences and
	// characters so holder sequences are only inserted between them. It is
	// part of the view's output stream and is guarded by mu.
	rewriter regionRewriter

	// attached and lastActive are guarded by host.mu. They choose which
	// remaining view becomes active when the active view leaves.
	attached   time.Time
	lastActive time.Time

	// focus is the view's last focus report ('I' or 'O'), guarded by host.mu.
	// It is re-applied to the PTY when this view becomes active and the harness
	// tracks focus reporting (mode 1004), so the harness is not left believing
	// a newly active terminal is unfocused.
	focus byte
}

// outFrame is a control frame queued behind a view's buffered output.
type outFrame struct {
	typ     byte
	payload []byte
}

// Host starts spec.Argv on a new PTY and serves it on a Unix socket until the
// harness exits or ctx is cancelled. It returns the harness exit code, or
// 128+signal number if the harness was killed by a signal.
//
// When spec.StartOnAttach is true, Host publishes the socket and metadata but
// waits for the first view's hello before starting the harness. If no view
// attaches within startOnAttachTimeout, it cleans up and returns an error.
//
// Host never writes to stdout or stderr; errors are returned to the caller.
func Host(ctx context.Context, runtimeDir string, spec Spec) (int, error) {
	if len(spec.Argv) == 0 {
		return 0, errors.New("session: spec has no argv")
	}
	if !validID(spec.ID) {
		return 0, fmt.Errorf("session: invalid session id %q", spec.ID)
	}
	if err := ensureRuntimeDir(runtimeDir); err != nil {
		return 0, err
	}
	if err := ensureRuntimeDir(filepath.Join(runtimeDir, sessionsDirName)); err != nil {
		return 0, err
	}

	resolved, err := resolveExecutable(spec)
	if err != nil {
		return 0, err
	}

	sockPath := SocketPath(runtimeDir, spec.ID)
	metaFile := metaPath(runtimeDir, spec.ID)

	size := spec.Size
	if size.Cols == 0 || size.Rows == 0 {
		size = Size{Cols: defaultCols, Rows: defaultRows}
	}

	// Bind the socket before publishing the metadata, so a session that appears
	// in the listing can always be attached: a client that reads the metadata
	// and dials must not race the listener. acceptLoop starts only after this
	// write, so a connection is never accepted before the metadata exists. The
	// harness PID is filled in later.
	ln, err := listenUnix(sockPath)
	if err != nil {
		return 0, err
	}
	// Closing the listener stops accepting views but must not unlink the
	// socket: the final output and exit frame are written after that, and the
	// file is removed explicitly at the very end.
	ln.SetUnlinkOnClose(false)

	meta := Meta{
		ID:         spec.ID,
		Name:       spec.Name,
		Argv:       append([]string(nil), spec.Argv...),
		Dir:        spec.Dir,
		Started:    time.Now(),
		HolderPID:  os.Getpid(),
		HarnessPID: 0,
		Cols:       size.Cols,
		Rows:       size.Rows,
	}
	if err := writeMetaAtomic(metaFile, meta); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return 0, err
	}

	// The context is handled below (SIGHUP, then SIGKILL after a grace period),
	// so the default CommandContext cancellation must be disabled.
	cmd := exec.CommandContext(ctx, resolved) // #nosec G204 -- the caller supplies the harness command
	cmd.Cancel = nil
	cmd.Args = append([]string(nil), spec.Argv...)
	cmd.Dir = spec.Dir
	cmd.Env = harnessEnv(spec)

	nudgeDelay := defaultRedrawDelay
	if spec.redrawNudgeDelay > 0 {
		nudgeDelay = spec.redrawNudgeDelay
	}
	wsFn := setPTYWinsize
	if spec.setWinsizeHook != nil {
		wsFn = spec.setWinsizeHook
	}
	h := &host{
		buf:            newReplayBuffer(spec.ReplayBytes),
		views:          make(map[*view]struct{}),
		modes:          newModeTracker(),
		readDone:       make(chan struct{}),
		readStop:       make(chan struct{}),
		cmd:            cmd,
		spec:           spec,
		metaFile:       metaFile,
		startOnAttach:  spec.StartOnAttach,
		startCh:        make(chan struct{}),
		startErrorDone: make(chan struct{}),
		waitCh:         make(chan error, 1),
		redrawDelay:    nudgeDelay,
		setWinsize:     wsFn,
	}

	cleanup := func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		_ = os.Remove(metaFile)
	}

	if spec.StartOnAttach {
		go h.acceptLoop(ln)

		timer := time.NewTimer(startOnAttachTimeout)
		select {
		case <-h.startCh:
			timer.Stop()
			h.mu.Lock()
			startErr := h.startErr
			h.mu.Unlock()
			if startErr != nil {
				cleanup()
				return 0, startErr
			}
		case <-timer.C:
			// The first hello and this timer race for h.mu. If the view won,
			// the harness is already running and the session must continue.
			h.mu.Lock()
			started := h.started
			startErr := h.startErr
			if !started {
				h.exiting = true
			}
			h.mu.Unlock()
			if startErr != nil {
				// The view may still be receiving the error frame; let it be
				// written before the holder exits and the socket closes.
				h.waitStartErrorFlush()
				cleanup()
				return 0, startErr
			}
			if !started {
				cleanup()
				return 0, fmt.Errorf("session: no view attached within %v", startOnAttachTimeout)
			}
		case <-ctx.Done():
			h.mu.Lock()
			started := h.started
			startErr := h.startErr
			if !started {
				h.exiting = true
			}
			h.mu.Unlock()
			if startErr != nil {
				h.waitStartErrorFlush()
				cleanup()
				return 0, startErr
			}
			if !started {
				cleanup()
				return 0, ctx.Err()
			}
		}
	} else {
		if err := h.startHarness(size); err != nil {
			cleanup()
			return 0, err
		}
		go h.acceptLoop(ln)
	}

	// Wait for the harness to exit, or stop it when ctx is cancelled.
	var waitErr error
	select {
	case waitErr = <-h.waitCh:
	case <-ctx.Done():
		signalGroup(cmd.Process.Pid, syscall.SIGHUP)
		select {
		case waitErr = <-h.waitCh:
		case <-time.After(terminateGrace):
			signalGroup(cmd.Process.Pid, syscall.SIGKILL)
			waitErr = <-h.waitCh
		}
	}

	// Stop accepting new views (without unlinking the socket), then read
	// residual PTY output. The first drainBudgetBytes are read without pausing
	// for the active view, so a slow view still receives the tail of a finite
	// output. After that budget the high-water pause applies, and the whole
	// phase is bounded by drainTimeout, so an endless grandchild cannot keep
	// the holder alive forever. At the deadline, stop reading and let finish
	// flush what is already queued.
	_ = ln.Close()
	h.mu.Lock()
	h.draining = true
	h.drainBudget = drainBudgetBytes
	h.mu.Unlock()
	select {
	case <-h.readDone:
	case <-time.After(drainTimeout):
		close(h.readStop)
		// Closing the master unblocks the reader and stops the flood.
		_ = h.ptmx.Close()
		// Wait for the reader to stop before returning: it reads the
		// back-pressure variables, and tests (and callers) may change or reuse
		// them once Host returns.
		<-h.readDone
	}

	// Remove the metadata before the exit frame is delivered: the session is
	// over, and a client that sees the exit code must not find the name still
	// taken. The socket stays until the final frame has been written.
	_ = os.Remove(h.metaFile)

	code := exitCodeFromWait(waitErr)
	h.finish(code)

	_ = os.Remove(sockPath)
	_ = os.Remove(metaFile)
	if h.ptmx != nil {
		_ = h.ptmx.Close()
	}
	return code, nil
}

// startHarness starts the harness at size when it has not started yet. It is
// used for sessions that start immediately; StartOnAttach sessions call
// startHarnessLocked from the first view instead.
func (h *host) startHarness(size Size) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.startHarnessLocked(size)
}

// startHarnessLocked starts the harness and publishes its metadata. The
// caller holds h.mu. It launches the PTY reader and the waiter, then closes
// startCh so Host can begin waiting for the harness.
func (h *host) startHarnessLocked(size Size) error {
	if h.started {
		return nil
	}
	if size.Cols == 0 || size.Rows == 0 {
		size = Size{Cols: defaultCols, Rows: defaultRows}
	}
	h.started = true

	if h.spec.Umask != nil {
		old := syscall.Umask(int(*h.spec.Umask)) // #nosec G115 -- umask values are small
		defer syscall.Umask(old)
	}

	ptmx, err := pty.StartWithSize(h.cmd, &pty.Winsize{Cols: size.Cols, Rows: size.Rows})
	if err != nil {
		h.startErr = fmt.Errorf("session: start harness: %w", err)
		h.exiting = true
		// A StartOnAttach session signals startCh from sendStartError, after
		// the error frame has been written to the first view. Host's
		// non-StartOnAttach path does not wait on startCh at all.
		return h.startErr
	}
	// StartWithSize resizes through pty.Setsize, which calls (*os.File).Fd()
	// and leaves the master in blocking mode. Replace it with a non-blocking,
	// poller-backed duplicate when the platform supports it. darwin keeps the
	// blocking master because kqueue may accept a PTY but never fire; any
	// platform whose poller rejects the descriptor keeps it too. Those
	// platforms lose the drain deadline's ability to interrupt a blocked read.
	ptmx = nonblockingPTY(ptmx)
	h.ptmx = ptmx
	h.appliedSize = size

	meta := Meta{
		ID:         h.spec.ID,
		Name:       h.spec.Name,
		Argv:       append([]string(nil), h.spec.Argv...),
		Dir:        h.spec.Dir,
		Started:    time.Now(),
		HolderPID:  os.Getpid(),
		HarnessPID: h.cmd.Process.Pid,
		Cols:       size.Cols,
		Rows:       size.Rows,
	}
	if err := writeMetaAtomic(h.metaFile, meta); err != nil {
		_ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGKILL)
		_ = h.cmd.Wait()
		_ = ptmx.Close()
		h.ptmx = nil
		h.startErr = err
		h.exiting = true
		return err
	}

	go h.readPTY()
	go func() { h.waitCh <- h.cmd.Wait() }()
	h.signalStart()
	return nil
}

// acceptLoop accepts views until the listener is closed.
func (h *host) acceptLoop(ln *net.UnixListener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go h.handleConn(conn)
	}
}

// handleConn serves one view connection.
func (h *host) handleConn(conn net.Conn) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return
	}
	if err := checkPeer(uc); err != nil {
		_ = conn.Close()
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(helloTimeout)); err != nil {
		_ = conn.Close()
		return
	}

	typ, payload, err := readFrame(conn)
	if err != nil || typ != frameHello || len(payload) != 4 {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	size, _ := decodeSize(payload)

	h.mu.Lock()
	if h.exiting {
		h.mu.Unlock()
		_ = conn.Close()
		return
	}

	now := time.Now()
	v := &view{
		conn:         conn,
		done:         make(chan struct{}),
		progress:     make(chan struct{}, 1),
		size:         size,
		lastProgress: now,
		limit:        pendingLimitFor(h.buf.limit),
		attached:     now,
		lastActive:   now,
		focus:        'I',
	}
	v.cond = sync.NewCond(&v.mu)

	// A view taller than the effective height gets a scroll region covering
	// the shared rows. Its initial sequence must come before the mode prefix
	// and the replay, so the replay is laid out inside that region and the
	// view's previous screen is kept in scrollback.
	eff := h.effectiveSizeIncludingLocked(v)
	rows := eff.Rows
	taller := rows > 0 && v.size.Rows > rows
	var initial []byte
	if taller {
		v.region = rows
		initial = initialRegionSeq(v.size.Rows, rows)
	}

	// Scan the replay through the view's rewriter now, so a split sequence or
	// character at the end of the snapshot stays pending and the exact bytes
	// queued are known. The rewriter also rewrites the harness's region resets
	// for a taller view.
	prefix := h.modes.prefix()
	rawReplay := filterReplay(h.buf.snapshot())
	var replay []byte
	if taller {
		replay = v.rewriter.feed(rawReplay, rows)
	} else {
		replay = v.rewriter.feed(rawReplay, 0)
	}

	// Leave room in the pending limit for the initial sequences, the rewritten
	// replay, any bytes the rewriter is still holding, and one live read. A
	// very tall view's scrollback push and a replay full of region resets can
	// otherwise exceed the limit derived from the replay size, and the attach
	// would be dropped silently.
	need := len(initial) + len(prefix) + len(replay) + len(v.rewriter.pending) + len(v.rewriter.held) + outputChunkSize
	if need > v.limit {
		v.limit = need
	}

	if !v.appendInitial(initial) || !v.appendInitial(prefix) || !v.appendInitial(replay) {
		h.mu.Unlock()
		v.closeOnce.Do(func() { _ = conn.Close() })
		return
	}

	h.views[v] = struct{}{}
	// The view becomes active after its replay has been queued. The PTY size is
	// the effective size of every attached view, not this view's own size.
	h.active = v
	h.applySizeLocked()
	h.updateRegionsLocked()

	startedNow := false
	if h.startOnAttach && !h.started {
		if err := h.startHarnessLocked(v.size); err != nil {
			h.mu.Unlock()
			// The harness never started, so tell this view why before the
			// holder exits. The holder waits for signalStart so the frame is
			// written first.
			h.sendStartError(v, err)
			return
		}
		startedNow = true
	}
	focus := h.focusBytesLocked(v)
	h.mu.Unlock()

	h.writeFocus(focus)
	go h.writeLoop(v)
	if !startedNow {
		// The first view of a StartOnAttach session already sized the PTY
		// when it started the harness, so it needs no redraw nudge.
		h.redraw()
	}

	for {
		typ, payload, err := readFrame(conn)
		if err != nil {
			h.removeView(v)
			return
		}
		switch typ {
		case frameInput:
			h.handleInput(v, payload)
		case frameResize:
			sz, ok := decodeSize(payload)
			if !ok {
				h.removeView(v)
				return
			}
			h.handleResize(v, sz)
		default:
			h.removeView(v)
			return
		}
	}
}

// sendStartError writes an error frame to the first view of a session whose
// harness could not start, then detaches it and lets Host return.
func (h *host) sendStartError(v *view, err error) {
	payload := encodeError(startErrorCode(err, h.cmd.Path, h.spec.Dir), err.Error())
	_ = v.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = writeFrame(v.conn, frameError, payload)
	_ = v.conn.SetWriteDeadline(time.Time{})
	h.removeView(v)
	h.startErrorOnce.Do(func() { close(h.startErrorDone) })
	h.signalStart()
}

// waitStartErrorFlush waits until sendStartError has written its frame (or the
// write deadline passed), so a firing start-on-attach timer cannot make the
// holder exit and drop the error frame.
func (h *host) waitStartErrorFlush() {
	select {
	case <-h.startErrorDone:
	case <-time.After(startErrorFlushTimeout):
	}
}

// signalStart closes startCh once, unblocking Host's wait for the harness.
func (h *host) signalStart() {
	h.startChOnce.Do(func() { close(h.startCh) })
}

// readPTY reads harness output until the PTY reports EOF or EIO, the post-exit
// drain deadline passes, or the drain phase has read its fixed budget and the
// active view is above its high-water mark.
// Before each read it honors back-pressure from the active view, except during
// the first drainBudgetBytes of the post-exit drain.
func (h *host) readPTY() {
	defer close(h.readDone)
	h.readLoop(h.ptmx)
}

// readLoop is readPTY's body with the source passed in, so tests can exercise
// the EAGAIN retry without a real PTY.
func (h *host) readLoop(r io.Reader) {
	buf := make([]byte, outputChunkSize)
	for {
		select {
		case <-h.readStop:
			return
		default:
		}

		h.mu.Lock()
		draining := h.draining
		budget := h.drainBudget
		h.mu.Unlock()
		if draining {
			// The first drainBudgetBytes are read without pausing, so a slow
			// active view still receives the tail of a finite output. After the
			// budget, pause at the high-water mark and resume as it drains; the
			// drain deadline still bounds the whole phase.
			if budget <= 0 && h.activeBufferFull() && !h.waitForDrainRoom() {
				return
			}
		} else {
			h.waitForActiveDrain()
		}

		n, err := r.Read(buf)
		select {
		case <-h.readStop:
			return
		default:
		}
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])

			h.mu.Lock()
			if draining {
				h.drainBudget -= n
				if h.drainBudget < 0 {
					h.drainBudget = 0
				}
			}
			h.buf.append(data)
			h.modes.feed(data)
			var views []*view
			if !h.exiting {
				views = make([]*view, 0, len(h.views))
				for v := range h.views {
					views = append(views, v)
				}
			}
			h.mu.Unlock()

			for _, v := range views {
				if !h.enqueueOutput(v, data) {
					h.removeView(v)
				}
			}
		}
		if err != nil {
			if isWouldBlock(err) {
				time.Sleep(eagainRetryDelay)
				continue
			}
			return
		}
	}
}

// isWouldBlock reports whether err is EAGAIN or EWOULDBLOCK from a non-blocking
// descriptor.
func isWouldBlock(err error) bool {
	return errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK)
}

// activeBufferFull reports whether the active view already holds more than the
// high-water mark. During the post-exit drain this stops reading rather than
// growing the buffer without bound, so an endless grandchild cannot make the
// final flush take arbitrarily long.
func (h *host) activeBufferFull() bool {
	h.mu.Lock()
	v := h.active
	h.mu.Unlock()
	if v == nil {
		return false
	}
	v.mu.Lock()
	pending := len(v.buf)
	v.mu.Unlock()
	return pending > activeHighWater
}

// waitForDrainRoom pauses the post-exit drain while the active view holds more
// than the high-water mark, resuming once it falls to the low-water mark. It
// returns false when the drain deadline closes readStop.
func (h *host) waitForDrainRoom() bool {
	for {
		h.mu.Lock()
		v := h.active
		h.mu.Unlock()
		if v == nil {
			return true
		}
		v.mu.Lock()
		pending := len(v.buf)
		closed := v.closed
		v.mu.Unlock()
		if closed || pending <= activeLowWater {
			return true
		}
		select {
		case <-h.readStop:
			return false
		case <-time.After(activeStallPoll):
		}
	}
}

// waitForActiveDrain pauses the PTY reader while the active view has more than
// activeHighWater bytes pending, until it drains below activeLowWater. A view
// that makes no progress for activeStallTimeout is disconnected so reading can
// resume. Non-active views are never waited for.
func (h *host) waitForActiveDrain() {
	var watched *view
	paused := false
	var pauseStart time.Time
	for {
		h.mu.Lock()
		if h.draining {
			h.mu.Unlock()
			return
		}
		v := h.active
		h.mu.Unlock()
		if v == nil {
			return
		}
		if v != watched {
			watched = v
			paused = false
		}

		v.mu.Lock()
		pending := len(v.buf)
		last := v.lastProgress
		closed := v.closed
		if paused {
			v.pauseStart = pauseStart
		}
		v.mu.Unlock()
		if closed {
			// The view was removed while it was still h.active (for example
			// by an in-flight input update). Repair the active pointer so this
			// loop cannot spin on a closed view.
			h.mu.Lock()
			if h.active == v {
				h.active = mostRecentView(h.views)
			}
			// Re-apply after the closed view is gone, so the session grows
			// back when the smallest terminal leaves.
			h.applySizeLocked()
			h.updateRegionsLocked()
			h.mu.Unlock()
			watched = nil
			paused = false
			continue
		}

		if !paused {
			if pending <= activeHighWater {
				return
			}
			paused = true
			pauseStart = time.Now()
			v.mu.Lock()
			v.pauseStart = pauseStart
			v.mu.Unlock()
		}
		if pending <= activeLowWater {
			v.mu.Lock()
			v.pauseStart = time.Time{}
			v.mu.Unlock()
			return
		}
		// The stall clock starts no earlier than the moment the pause began, so
		// a view that has been idle for a long time before becoming active is
		// not disconnected immediately.
		base := last
		if pauseStart.After(base) {
			base = pauseStart
		}
		if time.Since(base) > activeStallTimeout {
			h.removeView(v)
			watched = nil
			paused = false
			continue
		}

		select {
		case <-v.progress:
		case <-time.After(activeStallPoll):
		}
	}
}

// enqueueOutput appends data to a view's pending output. Non-active views are
// disconnected when their pending limit is exceeded. Active views are never
// disconnected for that reason: the reader starts pausing at the next read, so
// a view that becomes active while near its limit is not dropped.
func (h *host) enqueueOutput(v *view, data []byte) bool {
	h.mu.Lock()
	active := h.active == v
	rows := h.effectiveSizeLocked().Rows
	taller := rows > 0 && v.size.Rows > rows
	var feedRows uint16
	if taller {
		feedRows = rows
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	defer h.mu.Unlock()
	if v.closed {
		return false
	}
	// Scan every view's output, not only a taller view's, so a holder
	// sequence queued between reads is never inserted inside a harness
	// sequence or UTF-8 character.
	out := v.rewriter.feed(data, feedRows)
	if !active && len(v.buf)+len(out) > v.limit {
		return false
	}
	if len(out) == 0 {
		// The rewriter is holding an incomplete sequence; nothing to send yet.
		return true
	}
	v.buf = append(v.buf, out...)
	v.cond.Signal()
	return true
}

// waitViewExit waits for a view's writer to deliver its buffered output and the
// exit frame. It gives up only after activeStallTimeout with no progress, so a
// slow but reading view is never cut off.
func (h *host) waitViewExit(v *view) {
	pauseStart := time.Now()
	for {
		select {
		case <-v.done:
			return
		default:
		}

		v.mu.Lock()
		last := v.lastProgress
		closed := v.closed
		v.mu.Unlock()
		if closed {
			return
		}

		base := last
		if pauseStart.After(base) {
			base = pauseStart
		}
		if time.Since(base) > activeStallTimeout {
			h.removeView(v)
			return
		}
		time.Sleep(activeStallPoll)
	}
}

// appendInitial queues the initial region sequence, mode prefix or replay into
// a new view. The pending limit is raised in handleConn to leave room for these
// bytes, so this only fails if the view was closed meanwhile.
func (v *view) appendInitial(p []byte) bool {
	if len(p) == 0 {
		return true
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed || len(v.buf)+len(p) > v.limit {
		return false
	}
	v.buf = append(v.buf, p...)
	return true
}

// appendRegion queues a region control sequence for v. It is called with
// host.mu held, so the sequence stays ordered with the view's output. When the
// rewriter is in the middle of a harness sequence or character, or the harness
// has an open cursor save, the sequence is held until it is safe to insert.
func (v *view) appendRegion(seq []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed || len(seq) == 0 {
		return
	}
	if v.rewriter.canEmitHeld() {
		if held := v.rewriter.takeHeld(); len(held) > 0 {
			v.buf = append(v.buf, held...)
		}
		v.buf = append(v.buf, seq...)
	} else {
		v.rewriter.hold(seq)
	}
	v.cond.Signal()
}

// flushRewriter appends any incomplete harness bytes the region rewriter is
// holding, unchanged, followed by any queued holder sequences, to the view's
// output. It is called before the exit frame so the tail is not lost when the
// harness ends mid-sequence.
func (v *view) flushRewriter() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return
	}
	p := v.rewriter.flush()
	if len(p) == 0 {
		return
	}
	v.buf = append(v.buf, p...)
	v.cond.Signal()
}

// pendingLimitFor derives a view's pending-byte limit from the replay buffer
// limit. The replay buffer may hold up to 1.25 times its limit, so the pending
// limit is always larger than any replay, with room for one live read and for
// the non-active behind threshold.
func pendingLimitFor(replayBytes int) int {
	if replayBytes <= 0 {
		replayBytes = defaultReplayBytes
	}
	limit := replayBytes + replayBytes/4 + 2*outputChunkSize
	if limit < nonActiveBehind {
		limit = nonActiveBehind
	}
	return limit
}

// handleInput writes input to the PTY. A frame consisting only of terminal
// reports never makes its view active and never changes the PTY size; reports
// from non-active views are dropped. Any user input is written and makes its
// view active.
func (h *host) handleInput(v *view, p []byte) {
	h.mu.Lock()
	if _, ok := h.views[v]; !ok {
		// The view was disconnected while this input was in flight.
		h.mu.Unlock()
		return
	}
	if focus, ok := lastFocusReport(p); ok {
		v.focus = focus
	}
	report := isReportFrame(p, h.modes.mouseEncoding())
	becameActive := false
	if !report {
		if h.active != v {
			h.active = v
			becameActive = true
		}
		v.lastActive = time.Now()
	}
	active := h.active == v
	var focusBytes []byte
	if becameActive {
		focusBytes = h.focusBytesLocked(v)
	}
	h.mu.Unlock()

	if report && !active {
		// A non-active view's terminal answered a query; the harness must see
		// only the active view's answers.
		return
	}

	h.writeMu.Lock()
	h.writePTYLocked(focusBytes)
	h.writePTYLocked(p)
	h.writeMu.Unlock()
}

// focusBytesLocked returns the focus report to re-apply for v when it becomes
// active, or nil when the harness has not enabled focus reporting (mode 1004).
// The caller holds h.mu. A view that has not reported focus is treated as
// focused.
func (h *host) focusBytesLocked(v *view) []byte {
	if !h.modes.state[1004] {
		return nil
	}
	if v.focus == 'O' {
		return []byte("\x1b[O")
	}
	return []byte("\x1b[I")
}

// writeFocus writes a focus report captured under h.mu to the PTY.
func (h *host) writeFocus(p []byte) {
	if len(p) == 0 || h.ptmx == nil {
		return
	}
	h.writeMu.Lock()
	h.writePTYLocked(p)
	h.writeMu.Unlock()
}

// writePTYLocked writes p to the PTY, retrying a non-blocking descriptor that
// reports EAGAIN. The caller holds h.writeMu.
func (h *host) writePTYLocked(p []byte) {
	if len(p) == 0 || h.ptmx == nil {
		return
	}
	_ = writeAllRetry(h.ptmx, p)
}

// writeAllRetry writes p to w, retrying when a non-blocking descriptor reports
// EAGAIN. A pollable descriptor does not surface EAGAIN, but a fallback
// blocking master on a platform without poller support can.
func writeAllRetry(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err == nil {
			if n == 0 {
				return io.ErrShortWrite
			}
			continue
		}
		if isWouldBlock(err) {
			time.Sleep(eagainRetryDelay)
			continue
		}
		return err
	}
	return nil
}

// handleResize remembers a view's size and re-applies the effective size of
// all attached views. A resize from any view can change the effective size,
// not only one from the active view.
func (h *host) handleResize(v *view, sz Size) {
	h.mu.Lock()
	if _, ok := h.views[v]; !ok {
		h.mu.Unlock()
		return
	}
	before := h.effectiveSizeLocked()
	v.size = sz
	after := h.effectiveSizeLocked()
	h.applySizeLocked()
	// Terminals drop a scroll region on resize, so re-send it (with the clear
	// below) for the view that resized when it is still taller than the shared
	// height.
	var force *view
	if after.Rows > 0 && v.size.Rows > after.Rows {
		force = v
	}
	h.updateRegionsWithLocked(force)
	// Any change of the shared size makes the harness do a partial redraw, so
	// nudge the width to force a full one. This includes a height-only grow
	// when the smallest view gets taller. The nudge runs after the lock is
	// released.
	nudge := before != after && !h.exiting && h.ptmx != nil
	h.mu.Unlock()
	if nudge {
		go h.redraw()
	}
}

// redraw briefly changes the PTY width so the harness repaints the screen. The
// nudge starts from the effective size of all attached views, not from the new
// view's own size, and restores the effective size afterwards. It changes the
// width rather than the height: a height-only change makes the harness do a
// light redraw that assumes its cursor is where the previous frame left it,
// which leaves a ghost frame in a newly attached terminal after replay. A
// width change forces a full clean redraw.
//
// Every new view gets a nudge, even if another view became active first. While
// one or more nudges are in progress, applySizeLocked leaves the PTY alone so
// that a resize, attach, input or detach cannot cut the nudge short; the last
// nudge to finish restores the size.
func (h *host) redraw() {
	h.mu.Lock()
	if h.exiting {
		h.mu.Unlock()
		return
	}
	eff, nudge, ok := h.nudgeSizeLocked()
	if !ok {
		h.mu.Unlock()
		return
	}
	if h.nudgeCount == 0 {
		h.nudgeSize = eff
	}
	h.nudgeCount++
	h.setSizeLocked(nudge)
	h.mu.Unlock()

	time.Sleep(h.redrawDelay)

	h.mu.Lock()
	h.nudgeCount--
	if h.nudgeCount == 0 {
		h.restoreAfterNudgeLocked()
	}
	h.mu.Unlock()
}

// nudgeSizeLocked returns the effective size, the width-reduced size to apply
// for a redraw nudge, and whether the nudge is possible. A one-column terminal
// cannot be narrowed, so its nudge is skipped. The caller holds h.mu.
func (h *host) nudgeSizeLocked() (eff, nudge Size, ok bool) {
	eff = h.effectiveSizeLocked()
	if eff.Cols <= 1 || eff.Rows == 0 {
		return Size{}, Size{}, false
	}
	return eff, Size{Cols: eff.Cols - 1, Rows: eff.Rows}, true
}

// restoreAfterNudgeLocked restores the PTY after the last overlapping nudge.
// It applies the current effective size, or the pre-nudge size when the last
// view left during the nudge. The caller holds h.mu and has already
// decremented nudgeCount to zero.
func (h *host) restoreAfterNudgeLocked() {
	sz := h.effectiveSizeLocked()
	if sz.Cols == 0 || sz.Rows == 0 {
		sz = h.nudgeSize
	}
	if sz.Cols != 0 && sz.Rows != 0 && h.ptmx != nil && sz != h.appliedSize {
		h.setSizeLocked(sz)
	}
	// View sizes may have changed while the nudge held the PTY still; bring
	// the regions in line with the effective height after the restore.
	h.updateRegionsLocked()
}

// effectiveSizeLocked returns the minimum Cols and, independently, the minimum
// Rows over all attached views whose size has both dimensions non-zero. It
// returns a zero Size when no attached view has a usable size. The caller
// holds h.mu.
func (h *host) effectiveSizeLocked() Size {
	return effectiveSizeOf(h.views, nil)
}

// effectiveSizeIncludingLocked is effectiveSizeLocked with one extra view
// considered. It is used while a new view is being prepared, before it is
// registered in h.views.
func (h *host) effectiveSizeIncludingLocked(extra *view) Size {
	return effectiveSizeOf(h.views, extra)
}

// effectiveSizeOf returns the minimum Cols and, independently, the minimum
// Rows over views with both dimensions non-zero. extra, when non-nil, is
// considered as well. It returns a zero Size when no usable size exists.
func effectiveSizeOf(views map[*view]struct{}, extra *view) Size {
	var eff Size
	found := false
	consider := func(v *view) {
		if v.size.Cols == 0 || v.size.Rows == 0 {
			return
		}
		if !found {
			eff = v.size
			found = true
			return
		}
		if v.size.Cols < eff.Cols {
			eff.Cols = v.size.Cols
		}
		if v.size.Rows < eff.Rows {
			eff.Rows = v.size.Rows
		}
	}
	for v := range views {
		consider(v)
	}
	if extra != nil {
		consider(extra)
	}
	return eff
}

// updateRegionsLocked recomputes each view's scroll region for the current
// effective height and queues any needed sequences. The caller holds h.mu.
func (h *host) updateRegionsLocked() {
	h.updateRegionsWithLocked(nil)
}

// updateRegionsWithLocked recomputes each view's scroll region. force, when
// non-nil, is a view whose region is re-sent even if it is unchanged; a resize
// uses this because terminals drop the region when the terminal is resized.
// The caller holds h.mu.
func (h *host) updateRegionsWithLocked(force *view) {
	rows := h.effectiveSizeLocked().Rows
	for v := range h.views {
		h.updateViewRegionLocked(v, rows, v == force)
	}
}

// updateViewRegionLocked brings one view's applied region in line with the
// shared height. The applied region is tracked so an unchanged region is not
// re-sent, unless force asks for it. The caller holds h.mu.
func (h *host) updateViewRegionLocked(v *view, rows uint16, force bool) {
	taller := rows > 0 && v.size.Rows > rows
	var desired uint16
	if taller {
		desired = rows
	}
	forceRegion := force && desired > 0
	if desired == v.region && !forceRegion {
		return
	}
	if desired > 0 {
		// Clear below the region when the view becomes taller, the shared
		// height shrinks, or a resize dropped the region: content below the
		// old region is now outside it.
		needClear := v.region == 0 || desired < v.region || force
		seq := regionSetSeq(desired)
		if needClear {
			seq = append(seq, clearBelowSeq(desired)...)
		}
		v.appendRegion(seq)
		v.region = desired
		return
	}
	// The view is no longer taller: restore the full-screen region. Any
	// incomplete harness bytes stay pending and are sent unchanged once the
	// harness finishes them, so the holder sequence is never inserted inside
	// one of the harness's sequences.
	v.appendRegion(regionResetSeq())
	v.region = 0
}

// applySizeLocked sets the PTY to the effective size of all attached views. It
// is a no-op before the harness starts, when no attached view has a usable
// size, when a redraw nudge is in progress, and when the PTY already has that
// size. The caller holds h.mu.
func (h *host) applySizeLocked() {
	if h.nudgeCount > 0 {
		return
	}
	sz := h.effectiveSizeLocked()
	if sz.Cols == 0 || sz.Rows == 0 || h.ptmx == nil || sz == h.appliedSize {
		return
	}
	h.setSizeLocked(sz)
}

// setPTYWinsize applies a terminal size with the TIOCSWINSZ ioctl.
func setPTYWinsize(fd int, ws *unix.Winsize) error {
	return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, ws)
}

// setSizeLocked applies sz to the PTY and records it as the PTY's size. The
// caller holds h.mu. It does nothing before the harness has started (h.ptmx is
// nil) or for a zero dimension. The ioctl runs through SyscallConn, so the code
// does not rely on Fd() and does not disturb the poller registration.
func (h *host) setSizeLocked(sz Size) {
	if h.ptmx == nil || sz.Cols == 0 || sz.Rows == 0 {
		return
	}
	rc, err := h.ptmx.SyscallConn()
	if err != nil {
		return
	}
	fn := h.setWinsize
	if fn == nil {
		fn = setPTYWinsize
	}
	var sizeErr error
	if err := rc.Control(func(fd uintptr) {
		sizeErr = fn(int(fd), &unix.Winsize{Row: sz.Rows, Col: sz.Cols}) // #nosec G115 -- fd fits in int
	}); err != nil {
		return
	}
	if sizeErr != nil {
		return
	}
	h.appliedSize = sz
}

// pollerBacked reports whether f is registered with the runtime poller.
func pollerBacked(f *os.File) bool {
	return !errors.Is(f.SetReadDeadline(time.Time{}), os.ErrNoDeadline)
}

// nonblockingPTY returns a poller-backed non-blocking duplicate of a PTY
// master, or the original blocking master when the duplicate cannot be made
// pollable. creack/pty leaves the master in blocking mode because its ioctls
// call Fd(); a poller-backed duplicate lets Close interrupt a reader blocked
// after the drain deadline. A platform whose poller rejects the descriptor
// keeps today's blocking master rather than failing the session start.
func nonblockingPTY(ptmx *os.File) *os.File {
	return nonblockingPTYFor(runtime.GOOS, ptmx)
}

// nonblockingPTYFor is nonblockingPTY with the platform passed in, so tests can
// pin the darwin behavior on any host. On darwin the PTY master is kept
// blocking: kqueue accepts it but may never fire (creack/pty#52 and #53,
// golang/go#22099), which would leave the session with no output. The cost is
// losing the drain deadline's ability to interrupt a blocked read there.
func nonblockingPTYFor(goos string, ptmx *os.File) *os.File {
	if goos == "darwin" {
		return ptmx
	}
	fd, err := unix.FcntlInt(ptmx.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return ptmx
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return ptmx
	}
	f := os.NewFile(uintptr(fd), ptmx.Name()) // #nosec G115 -- file descriptors are small non-negative integers
	if f == nil {
		_ = unix.Close(fd)
		// O_NONBLOCK is shared by the duplicate and the original, so restore
		// the original to blocking mode before returning it.
		_ = unix.SetNonblock(int(ptmx.Fd()), false)
		return ptmx
	}
	if !pollerBacked(f) {
		_ = f.Close()
		_ = unix.SetNonblock(int(ptmx.Fd()), false)
		return ptmx
	}
	if err := ptmx.Close(); err != nil {
		// The duplicate is usable even if the original could not be closed.
		return f
	}
	return f
}

// finish sends the exit frame to every attached view and waits, bounded, until
// each view's writer has written it or failed. The wait matters because Host
// usually runs in a short-lived holder process: returning before the writers
// finish would let the process exit and drop the final output and exit frame.
func (h *host) finish(code int) {
	payload := encodeExit(code)

	h.mu.Lock()
	h.exiting = true
	views := make([]*view, 0, len(h.views))
	for v := range h.views {
		views = append(views, v)
	}
	h.mu.Unlock()

	// Queue the exit frame to every view before waiting for any of them, so a
	// view whose writer is stuck cannot use up the flush budget before the
	// other views have been given their exit frame.
	queued := make([]*view, 0, len(views))
	for _, v := range views {
		// Deliver any incomplete harness tail the region rewriter held before
		// the exit frame. The client reset starts with CAN, so a partial
		// sequence cannot affect the shell.
		v.flushRewriter()
		if !v.appendControl(outFrame{typ: frameExit, payload: payload}) {
			// The view is already gone: its writer has stopped.
			h.removeView(v)
			continue
		}
		queued = append(queued, v)
	}

	// Each view gets its own progress-based budget, and all views are waited
	// for concurrently: a view that keeps consuming bytes is waited for, and
	// only a view that stops making progress is abandoned.
	var wg sync.WaitGroup
	for _, v := range queued {
		wg.Add(1)
		go func(v *view) {
			defer wg.Done()
			h.waitViewExit(v)
		}(v)
	}
	wg.Wait()
}

// writeLoop sends a view's buffered output, coalesced into frame-sized chunks,
// then any control frames queued behind it.
func (h *host) writeLoop(v *view) {
	for {
		v.mu.Lock()
		for !v.closed && len(v.buf) == 0 && len(v.ctrl) == 0 {
			v.cond.Wait()
		}
		if v.closed && len(v.buf) == 0 && len(v.ctrl) == 0 {
			v.mu.Unlock()
			return
		}

		if len(v.buf) > 0 {
			// Give a partial buffer a moment to collect more output, so a
			// burst of tiny PTY reads becomes one frame rather than many.
			if len(v.buf) < outputChunkSize {
				v.mu.Unlock()
				time.Sleep(outputCoalesceDelay)
				v.mu.Lock()
				if v.closed {
					v.mu.Unlock()
					return
				}
				if len(v.buf) == 0 {
					v.mu.Unlock()
					continue
				}
			}

			n := len(v.buf)
			if n > outputChunkSize {
				n = outputChunkSize
			}
			chunk := append([]byte(nil), v.buf[:n]...)
			v.mu.Unlock()

			if err := h.writeFrameToView(v, frameOutput, chunk); err != nil {
				h.removeView(v)
				return
			}

			v.mu.Lock()
			if v.closed {
				// removeView may have dropped the buffer while the write was
				// in flight.
				v.mu.Unlock()
				return
			}
			// The producer only appends, so the bytes before the chunk are
			// still exactly the ones just written.
			v.buf = v.buf[n:]
			if len(v.buf) == 0 {
				v.buf = nil
			}
			v.mu.Unlock()
			continue
		}

		f := v.ctrl[0]
		v.ctrl = v.ctrl[1:]
		v.mu.Unlock()

		if err := h.writeFrameToView(v, f.typ, f.payload); err != nil {
			h.removeView(v)
			return
		}
		if f.typ == frameExit || f.typ == frameError {
			h.removeView(v)
			return
		}
	}
}

// writeFrameToView writes one frame, updating the view's progress after every
// successful write. Progress therefore means bytes were consumed from the
// holder, so a slow-but-reading view is not mistaken for a stalled one.
func (h *host) writeFrameToView(v *view, typ byte, payload []byte) error {
	if len(payload) > maxPayload {
		return fmt.Errorf("%w: %d bytes", errPayloadTooLarge, len(payload))
	}
	buf := make([]byte, 5+len(payload))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload))) // #nosec G115 -- bounded by maxPayload
	copy(buf[5:], payload)
	return h.writeWithProgress(v, buf)
}

// writeWithProgress writes p in progressChunkSize pieces with a write deadline,
// recording progress after each successful piece. A slow but reading view keeps
// completing pieces and is therefore never considered stalled; a view that
// stops consuming hits the deadline and is disconnected by the caller.
func (h *host) writeWithProgress(v *view, p []byte) error {
	for len(p) > 0 {
		n := len(p)
		if n > progressChunkSize {
			n = progressChunkSize
		}
		_ = v.conn.SetWriteDeadline(time.Now().Add(activeStallTimeout))
		written, err := v.conn.Write(p[:n])
		if written > 0 {
			p = p[written:]
			v.mu.Lock()
			v.lastProgress = time.Now()
			select {
			case v.progress <- struct{}{}:
			default:
			}
			v.mu.Unlock()
		}
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
	}
	_ = v.conn.SetWriteDeadline(time.Time{})
	return nil
}

// appendControl queues a control frame behind a view's buffered output and
// wakes its writer. It reports false when the view is already gone.
func (v *view) appendControl(f outFrame) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return false
	}
	v.ctrl = append(v.ctrl, f)
	v.cond.Signal()
	return true
}

// removeView detaches a view and closes its connection. It is idempotent. If
// the departing view was active, the most recently active remaining view (or,
// failing that, the most recently attached) takes over. The PTY is then
// re-applied at the effective size of the remaining views, so removing the
// smallest terminal lets the session grow back.
func (h *host) removeView(v *view) {
	var nudge bool
	v.closeOnce.Do(func() {
		h.mu.Lock()
		before := h.effectiveSizeLocked()
		v.mu.Lock()
		v.closed = true
		v.buf = nil
		v.ctrl = nil
		v.pauseStart = time.Time{}
		v.cond.Broadcast()
		v.mu.Unlock()

		delete(h.views, v)
		var promotedFocus []byte
		if h.active == v {
			h.active = mostRecentView(h.views)
			if h.active != nil {
				h.active.lastActive = time.Now()
				promotedFocus = h.focusBytesLocked(h.active)
			}
		}
		// Removing any view can raise the effective size, not only when the
		// active view leaves.
		h.applySizeLocked()
		h.updateRegionsLocked()
		after := h.effectiveSizeLocked()
		// A departure can change the effective size; nudge the width so the
		// harness does a full redraw for it, not a partial height-only one.
		nudge = before != after && !h.exiting && h.ptmx != nil
		h.mu.Unlock()

		h.writeFocus(promotedFocus)
		close(v.done)
		_ = v.conn.Close()
	})
	if nudge {
		go h.redraw()
	}
}

// mostRecentView returns the remaining view that was most recently active, or
// the most recently attached one when none has typed. The caller holds h.mu.
func mostRecentView(views map[*view]struct{}) *view {
	var best *view
	for candidate := range views {
		if best == nil ||
			candidate.lastActive.After(best.lastActive) ||
			(candidate.lastActive.Equal(best.lastActive) && candidate.attached.After(best.attached)) {
			best = candidate
		}
	}
	return best
}

// signalGroup sends sig to the harness process group. The harness is a session
// leader, so its process group ID equals its PID.
func signalGroup(pid int, sig syscall.Signal) {
	_ = syscall.Kill(-pid, sig)
}

// exitCodeFromWait maps a cmd.Wait result to a shell-style exit code.
func exitCodeFromWait(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 1
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		return 1
	}
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ws.ExitStatus()
}

func validID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// resolveExecutable resolves Argv[0] through the PATH in spec.Env, relative to
// spec.Dir.
func resolveExecutable(spec Spec) (string, error) {
	argv0 := spec.Argv[0]
	if strings.ContainsRune(argv0, os.PathSeparator) {
		p := argv0
		if !filepath.IsAbs(p) {
			p = filepath.Join(spec.Dir, p)
		}
		return absolutePath(p)
	}

	pathEnv := envValue(spec.Env, "PATH")
	if pathEnv == "" {
		pathEnv = os.Getenv("PATH")
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(spec.Dir, dir)
		}
		candidate := filepath.Join(dir, argv0)
		info, err := os.Stat(candidate) // #nosec G703 -- argv[0] and PATH are supplied by the caller
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o111 == 0 {
			continue
		}
		return absolutePath(candidate)
	}
	return "", fmt.Errorf("session: executable %q not found in PATH", argv0)
}

// absolutePath makes p absolute so that a relative spec.Dir is not applied
// twice: the child chdirs to Dir before exec, while resolution happens in the
// holder's working directory.
func absolutePath(p string) (string, error) {
	if filepath.IsAbs(p) {
		return p, nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("session: resolve %q: %w", p, err)
	}
	return abs, nil
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return kv[len(prefix):]
		}
	}
	return ""
}

// harnessEnv returns spec.Env with CRUCIBLE_SESSION_ID set to the session ID,
// replacing any inherited value.
func harnessEnv(spec Spec) []string {
	env := make([]string, 0, len(spec.Env)+1)
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, "CRUCIBLE_SESSION_ID=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "CRUCIBLE_SESSION_ID="+spec.ID)
}

// writeMetaAtomic writes meta to path through a temporary file and rename.
func writeMetaAtomic(path string, meta Meta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("session: encode metadata: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".meta-*")
	if err != nil {
		return fmt.Errorf("session: create metadata file: %w", err)
	}
	tmpName := tmp.Name()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("session: set metadata mode: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("session: write metadata: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("session: close metadata: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("session: publish metadata: %w", err)
	}
	return nil
}

// socketPathLimit returns the longest Unix socket path the platform accepts.
func socketPathLimit() int {
	if runtime.GOOS == "darwin" {
		return 104
	}
	return 108
}

// listenUnix creates a Unix socket at path with mode 0600, removing a stale
// socket file first if nothing answers on it.
func listenUnix(path string) (*net.UnixListener, error) {
	if limit := socketPathLimit(); len(path) >= limit {
		return nil, fmt.Errorf("session: socket path %q is %d bytes, over the %d-byte limit",
			path, len(path), limit)
	}

	if _, err := os.Lstat(path); err == nil {
		conn, dialErr := dialUnix(path)
		if dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("session: socket %s is already in use", path)
		}
		var netErr net.Error
		if errors.As(dialErr, &netErr) && netErr.Timeout() {
			// Something is listening but did not answer; do not destroy it.
			return nil, fmt.Errorf("session: socket %s did not answer, refusing to replace it: %w", path, dialErr)
		}
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("session: remove stale socket %s: %w", path, rmErr)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("session: inspect socket %s: %w", path, err)
	}

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("session: listen on %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("session: set socket mode: %w", err)
	}
	return ln, nil
}

func dialUnix(path string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}

// startErrorCode maps a harness start failure to a shell-style exit code. The
// file's existence decides between 127 (not found) and 126 (found but not
// executable); a bad working folder and every other failure use 1.
func startErrorCode(err error, executable, dir string) int {
	if _, statErr := os.Stat(executable); statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return 127
		}
		return 1
	}
	if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
		// The executable exists but the harness cannot start in this folder.
		return 1
	}

	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		switch pathErr.Op {
		case "fork/exec", "exec":
			// The file and folder exist, so exec failed because the file cannot
			// be executed (permissions, bad format, missing interpreter).
			return 126
		}
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		if errors.Is(execErr.Err, exec.ErrNotFound) {
			return 127
		}
		return 126
	}
	return 1
}
