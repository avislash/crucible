package hook

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/avislash/crucible/internal/ancestry"
	"github.com/avislash/crucible/internal/event"
)

// Deadline bounds the normal hook run: reading stdin, collecting the ancestor
// chain, connecting, writing and waiting for the ack. It is deliberately well
// under the 50 ms fail-open budget, leaving room for process startup and cobra.
const Deadline = 25 * time.Millisecond

// LateGrace is the extra budget a hook gets to report, on a new connection,
// that it reached Deadline before writing any byte of its frame. The whole run,
// late path included, stays within Deadline + LateGrace (30 ms).
const LateGrace = 5 * time.Millisecond

var (
	// testPanic is a seam for the panic-recovery test.
	testPanic func()
	// collectAncestors is a seam for tests that need a slow ancestor walk.
	collectAncestors = Ancestors
	// writeHookFrame is a seam for tests that need a cut-off frame write.
	writeHookFrame = WriteHookFrameStarted
	// dialEvents is a seam for tests that need to count or fail dials.
	dialEvents = func(ctx context.Context, path string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", path)
	}
	// checkRuntimeDir is a seam for tests that need a slow folder check.
	checkRuntimeDir = CheckRuntimeDir
	// now is a seam for tests that need to control the late-path clock.
	now = time.Now
	// lateGrace is LateGrace, as a variable so tests can widen the window when
	// they need to observe a late note on a busy machine. Production always
	// uses LateGrace.
	lateGrace = LateGrace
)

// errHookDeadline reports that a step did not finish before the hook's
// deadline. A hook that hits it leaves no trace.
var errHookDeadline = errors.New("hook: deadline reached")

// Main runs one hook. It never writes to stdout or stderr and never reports
// failure: whatever happens, it returns by Deadline, plus LateGrace when it has
// to send a late note, and the caller exits 0.
func Main() {
	defer func() { _ = recover() }()
	if testPanic != nil {
		testPanic()
	}

	start := time.Now()
	deadlineAt := start.Add(Deadline)

	input, truncated, ok, timedOut := readInputBefore(os.Stdin, deadlineAt)
	if !ok {
		if timedOut {
			sendLate(start, LateStageStdin)
		}
		return
	}
	ancestors, ok, timedOut := ancestorsBefore(deadlineAt)
	if !ok {
		if timedOut {
			sendLate(start, LateStageAncestry)
		}
		return
	}

	meta := Payload{
		CrucibleSessionID: os.Getenv("CRUCIBLE_SESSION_ID"),
		Ancestors:         ancestors,
		Time:              start.UTC().Format(time.RFC3339Nano),
		Truncated:         truncated,
	}

	// The folder lookup, its lstat and the peer check must stay inside the
	// hook's budget too: a stalled filesystem must not push a hook past it.
	runtimeDir, err := RuntimeDirPath()
	if err != nil {
		return
	}
	if !time.Now().Before(deadlineAt) {
		return
	}
	if err := checkRuntimeDirBefore(runtimeDir, deadlineAt); err != nil {
		return
	}

	ctx, cancel := context.WithDeadline(context.Background(), deadlineAt)
	defer cancel()
	conn, err := dialEvents(ctx, EventsSocketPath(runtimeDir))
	if err != nil {
		// Only a dial that ran out the deadline is reported as late. A service
		// that is simply down fails at once; dialing again would be pointless
		// and would double every hook's connections during an outage.
		if deadlineReached(ctx, deadlineAt) {
			sendLate(start, LateStageDial)
		}
		return
	}
	defer func() { _ = conn.Close() }()

	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}
	if !time.Now().Before(deadlineAt) {
		return
	}
	if err := checkPeerBefore(uc, deadlineAt); err != nil {
		// A listener that fails the peer check never gets a late note either.
		return
	}

	if err := conn.SetDeadline(deadlineAt); err != nil {
		return
	}
	written, err := writeHookFrame(conn, meta, input)
	if err != nil {
		// A frame that was already started and cut off is the service's
		// "incomplete" loss; only a write that never started at the deadline
		// gets a late note. A write that fails early (a closed socket) leaves
		// no trace, like an unreachable service.
		if !written && writeFailedAtDeadline(err, deadlineAt) {
			sendLate(start, LateStageWrite)
		}
		return
	}
	var ack [1]byte
	_, _ = io.ReadFull(conn, ack[:])
}

// sendLate opens a new connection within the grace budget and writes one
// FrameLate. It never waits for an ack: any failure, including an unsafe
// runtime folder or a failed peer check, exits silently.
func sendLate(start time.Time, stage string) {
	lateDeadline := start.Add(Deadline + lateGrace)
	if !now().Before(lateDeadline) {
		return
	}
	runtimeDir, err := RuntimeDirPath()
	if err != nil {
		return
	}
	if !now().Before(lateDeadline) {
		return
	}
	if err := checkRuntimeDirBefore(runtimeDir, lateDeadline); err != nil {
		return
	}

	ctx, cancel := context.WithDeadline(context.Background(), lateDeadline)
	defer cancel()
	conn, err := dialEvents(ctx, EventsSocketPath(runtimeDir))
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}
	if !now().Before(lateDeadline) {
		return
	}
	if err := checkPeerBefore(uc, lateDeadline); err != nil {
		return
	}
	if err := conn.SetDeadline(lateDeadline); err != nil {
		return
	}

	note := LateNote{
		Time:              start.UTC().Format(time.RFC3339Nano),
		CrucibleSessionID: crucibleSessionID(),
		Stage:             stage,
	}
	payload, err := EncodeLateNote(note)
	if err != nil {
		return
	}
	_ = WriteFrame(conn, FrameLate, payload)
}

// crucibleSessionID returns CRUCIBLE_SESSION_ID when it is a valid bare
// crucible ID, and otherwise the empty string.
func crucibleSessionID() string {
	id := os.Getenv("CRUCIBLE_SESSION_ID")
	if !event.ValidCrucibleID(id) {
		return ""
	}
	return id
}

// ReadInput reads up to MaxInput bytes from r. When r has more, it returns the
// first MaxInput bytes and truncated is true.
func ReadInput(r io.Reader) (data []byte, truncated bool, err error) {
	data, err = io.ReadAll(io.LimitReader(r, MaxInput+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > MaxInput {
		return data[:MaxInput], true, nil
	}
	return data, false, nil
}

// readInputBefore reads stdin in the background and gives up at deadlineAt.
// timedOut reports that the deadline fired; a read error is not a timeout and
// must not produce a late note.
func readInputBefore(r io.Reader, deadlineAt time.Time) (data []byte, truncated, ok, timedOut bool) {
	type result struct {
		data      []byte
		truncated bool
		err       error
	}
	done := make(chan result, 1)
	go func() {
		var got result
		defer func() {
			if recover() != nil {
				got = result{err: errors.New("hook: panic reading input")}
			}
			done <- got
		}()
		got.data, got.truncated, got.err = ReadInput(r)
	}()

	timer := time.NewTimer(time.Until(deadlineAt))
	defer timer.Stop()
	select {
	case got := <-done:
		if got.err != nil {
			return nil, false, false, false
		}
		return got.data, got.truncated, true, false
	case <-timer.C:
		return nil, false, false, true
	}
}

// deadlineReached reports whether the hook's deadline has passed, either
// because the dial's context expired or because the wall clock reached it.
func deadlineReached(ctx context.Context, deadlineAt time.Time) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded) || !time.Now().Before(deadlineAt)
}

// writeFailedAtDeadline reports whether a frame write failed because the hook
// ran out of time rather than because the connection failed at once.
func writeFailedAtDeadline(err error, deadlineAt time.Time) bool {
	return errors.Is(err, os.ErrDeadlineExceeded) || !time.Now().Before(deadlineAt)
}

// checkRuntimeDirBefore runs the runtime-folder safety check in the background
// and gives up at deadlineAt. A stalled filesystem therefore cannot hold the
// hook past its budget.
func checkRuntimeDirBefore(path string, deadlineAt time.Time) error {
	check := checkRuntimeDir
	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if recover() != nil {
				err = errors.New("hook: runtime folder check panicked")
			}
			done <- err
		}()
		err = check(path)
	}()

	timer := time.NewTimer(time.Until(deadlineAt))
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errHookDeadline
	}
}

// checkPeerBefore runs the peer-credential check in the background and gives up
// at deadlineAt. The connection is closed by the caller; the check never blocks
// the hook past its budget.
func checkPeerBefore(conn *net.UnixConn, deadlineAt time.Time) error {
	check := checkPeer
	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if recover() != nil {
				err = errors.New("hook: peer check panicked")
			}
			done <- err
		}()
		err = check(conn)
	}()

	timer := time.NewTimer(time.Until(deadlineAt))
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errHookDeadline
	}
}

// ancestorsBefore collects the ancestor chain in the background and gives up
// at deadlineAt. timedOut reports that the deadline fired.
func ancestorsBefore(deadlineAt time.Time) ([]ancestry.Ancestor, bool, bool) {
	collect := collectAncestors
	done := make(chan []ancestry.Ancestor, 1)
	go func() {
		var ancestors []ancestry.Ancestor
		defer func() {
			if recover() != nil {
				ancestors = nil
			}
			done <- ancestors
		}()
		ancestors = collect()
	}()

	timer := time.NewTimer(time.Until(deadlineAt))
	defer timer.Stop()
	select {
	case ancestors := <-done:
		return ancestors, true, false
	case <-timer.C:
		return nil, false, true
	}
}
