package session

import (
	"bytes"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestTwoViewsUseSmallestSize attaches a 120x40 view and an 80x24 view and
// checks that the PTY is 80x24 regardless of which view is active or types.
// Removing the small view lets the session grow back to 120x40.
func TestTwoViewsUseSmallestSize(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	large := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	large.out.waitFor(t, "SIZE 120 40", testTimeout)

	small := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	// An input round trip registers the small view; the harness reports the
	// current size before echoing, so this checks the size after the attach.
	small.in.send(t, "small\n")
	small.out.waitFor(t, "GOT small", testTimeout)
	small.out.waitForLastSize(t, 80, 24, testTimeout)

	// Typing in either view must not change the effective size.
	large.in.send(t, "large\n")
	large.out.waitFor(t, "GOT large", testTimeout)
	large.out.waitForLastSize(t, 80, 24, testTimeout)

	small.in.send(t, "again\n")
	small.out.waitFor(t, "GOT again", testTimeout)
	small.out.waitForLastSize(t, 80, 24, testTimeout)

	// The session grows back to the remaining view's size.
	small.cancel()
	if res := small.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching the small view returned (%d, %v), want ErrDetached", res.code, res.err)
	}
	large.in.send(t, "after-leave\n")
	large.out.waitFor(t, "GOT after-leave", testTimeout)
	large.out.waitForLastSize(t, 120, 40, testTimeout)
}

// TestEffectiveSizeIsIndependentMinimum checks that columns and rows are
// minimised independently: 100x50 and 120x30 give 100 columns and 30 rows.
func TestEffectiveSizeIsIndependentMinimum(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	wide := startAttach(t, h.sockPath, Size{Cols: 100, Rows: 50}, nil)
	wide.out.waitFor(t, "SIZE 100 50", testTimeout)

	short := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 30}, nil)
	short.out.waitForLastSize(t, 100, 30, testTimeout)
}

// TestResizeUsesEffectiveSize checks that resizing any attached view
// recomputes the effective size. Resizing the active large view while the
// small one is attached changes nothing; resizing the small, non-active view
// to 60x20 does. Frames are sent on one connection so each resize is
// processed before the input that proves it.
func TestResizeUsesEffectiveSize(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	// Each view's attach nudge completes before that connection's input is
	// read, so an input round trip also settles the nudge.
	small := startRawView(t, h.sockPath, Size{Cols: 80, Rows: 24})
	if err := writeFrame(small.conn, frameInput, []byte("register\n")); err != nil {
		t.Fatalf("write input: %v", err)
	}
	small.waitForCount(t, "GOT register", 1, testTimeout)
	small.waitForLastSize(t, 80, 24, testTimeout)

	// Make the large view active.
	large := startRawView(t, h.sockPath, Size{Cols: 120, Rows: 40})
	if err := writeFrame(large.conn, frameInput, []byte("large\n")); err != nil {
		t.Fatalf("write input: %v", err)
	}
	large.waitForCount(t, "GOT large", 1, testTimeout)
	large.waitForLastSize(t, 80, 24, testTimeout)

	// Resizing the active large view does not raise the effective size.
	if err := writeFrame(large.conn, frameResize, encodeSize(Size{Cols: 140, Rows: 50})); err != nil {
		t.Fatalf("write resize: %v", err)
	}
	if err := writeFrame(large.conn, frameInput, []byte("after\n")); err != nil {
		t.Fatalf("write input: %v", err)
	}
	large.waitForCount(t, "GOT after", 1, testTimeout)
	large.waitForLastSize(t, 80, 24, testTimeout)

	// Resizing the non-active small view changes the effective size to 60x20.
	if err := writeFrame(small.conn, frameResize, encodeSize(Size{Cols: 60, Rows: 20})); err != nil {
		t.Fatalf("write resize: %v", err)
	}
	if err := writeFrame(small.conn, frameInput, []byte("small\n")); err != nil {
		t.Fatalf("write input: %v", err)
	}
	small.waitForCount(t, "GOT small", 1, testTimeout)
	small.waitForLastSize(t, 60, 20, testTimeout)
}

// TestSingleViewFollowsResizes checks that with one view the PTY still follows
// that view's resizes.
func TestSingleViewFollowsResizes(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	resize := make(chan Size, 4)
	v := startAttach(t, h.sockPath, Size{Cols: 100, Rows: 40}, resize)
	v.out.waitFor(t, "SIZE 100 40", testTimeout)

	resize <- Size{Cols: 90, Rows: 30}
	v.out.waitForLastSize(t, 90, 30, testTimeout)

	resize <- Size{Cols: 110, Rows: 35}
	v.out.waitForLastSize(t, 110, 35, testTimeout)
}

// TestAttachNudgeUsesEffectiveSize checks that the redraw nudge after a large
// view attaches starts from the effective size of all views (80x24), not from
// the new view's own size (120x40), and that it changes the width.
func TestAttachNudgeUsesEffectiveSize(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	small := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	// Wait for the small view's own nudge to finish, so it is part of the
	// replay the large view receives.
	small.out.waitForCount(t, "SIZE 79 24", 1, testTimeout)
	small.out.waitForLastSize(t, 80, 24, testTimeout)

	large := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)

	// The replay already contains the small view's nudge. The large view's
	// attach must add another nudge at the effective width, then restore it.
	large.out.waitForCount(t, "SIZE 79 24", 2, testTimeout)
	large.out.waitForLastSize(t, 80, 24, testTimeout)

	out := large.out.String()
	if strings.Contains(out, "SIZE 80 23") {
		t.Errorf("the attach nudge changed the height:\n%s", out)
	}
	if strings.Contains(out, "SIZE 120 39") || strings.Contains(out, "SIZE 120 40") {
		t.Errorf("the attach nudge used the new view's own size:\n%s", out)
	}
}

// TestNudgeRestoresWhenAnotherViewTypes checks that a nudge is not cut short
// when another view becomes active while it is running: the nudge still
// restores the effective size.
func TestNudgeRestoresWhenAnotherViewTypes(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	spec.redrawNudgeDelay = 500 * time.Millisecond
	h := startHost(t, spec)

	small := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	small.out.waitForCount(t, "SIZE 79 24", 1, testTimeout)
	small.out.waitForLastSize(t, 80, 24, testTimeout)

	large := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	// The replay has one SIZE 79 24; the large view's nudge adds another.
	large.out.waitForCount(t, "SIZE 79 24", 2, testTimeout)

	// Type in the small view while the PTY is narrowed by the large view's
	// nudge. This view has now seen SIZE 79 24 three times: its own nudge, the
	// large view's nudge, and this input. The third line proves the input
	// arrived mid-nudge.
	small.in.send(t, "during\n")
	small.out.waitForCount(t, "SIZE 79 24", 3, testTimeout)
	small.out.waitFor(t, "GOT during", testTimeout)

	// The nudge must restore the effective size even though another view is
	// now active.
	large.out.waitForLastSize(t, 80, 24, testTimeout)
}

// TestNonActiveSmallestViewLeavingGrowsSession checks that removing the small
// view grows the session even when it was not the active view. The large view
// types last, so it is active when the small one leaves.
func TestNonActiveSmallestViewLeavingGrowsSession(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	large := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	large.out.waitFor(t, "SIZE 120 40", testTimeout)

	small := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	small.in.send(t, "small\n")
	small.out.waitFor(t, "GOT small", testTimeout)
	small.out.waitForLastSize(t, 80, 24, testTimeout)

	// The large view types last, so it is active when the small view leaves.
	large.in.send(t, "large\n")
	large.out.waitFor(t, "GOT large", testTimeout)
	large.out.waitForLastSize(t, 80, 24, testTimeout)

	small.cancel()
	if res := small.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching the small view returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	// The session grows back to the large view's size; the input round trip
	// proves the harness saw it.
	large.in.send(t, "after-leave\n")
	large.out.waitFor(t, "GOT after-leave", testTimeout)
	large.out.waitForLastSize(t, 120, 40, testTimeout)
}

// TestZeroDimensionViewIsIgnored checks that a view whose hello reports a zero
// dimension does not constrain the effective size.
func TestZeroDimensionViewIsIgnored(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	// The zero-column view must be registered before the valid view attaches;
	// receiving the replay proves the holder processed its hello.
	zero := startAttach(t, h.sockPath, Size{Cols: 0, Rows: 10}, nil)
	zero.out.waitFor(t, "SIZE 80 24", testTimeout)

	valid := startAttach(t, h.sockPath, Size{Cols: 100, Rows: 40}, nil)
	valid.out.waitForLastSize(t, 100, 40, testTimeout)
}

// TestNudgeSizeComputation pins the nudge computation, including the
// one-column guard that an integration test cannot observe.
func TestNudgeSizeComputation(t *testing.T) {
	cases := []struct {
		name      string
		size      Size
		wantEff   Size
		wantNudge Size
		wantOK    bool
	}{
		{"narrowable", Size{Cols: 80, Rows: 24}, Size{Cols: 80, Rows: 24}, Size{Cols: 79, Rows: 24}, true},
		{"two columns", Size{Cols: 2, Rows: 24}, Size{Cols: 2, Rows: 24}, Size{Cols: 1, Rows: 24}, true},
		{"one column skips", Size{Cols: 1, Rows: 24}, Size{}, Size{}, false},
		{"zero column ignored", Size{Cols: 0, Rows: 24}, Size{}, Size{}, false},
		{"zero rows ignored", Size{Cols: 80, Rows: 0}, Size{}, Size{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := &view{size: tc.size}
			h := &host{views: map[*view]struct{}{v: {}}}
			eff, nudge, ok := h.nudgeSizeLocked()
			if eff != tc.wantEff || nudge != tc.wantNudge || ok != tc.wantOK {
				t.Errorf("nudgeSizeLocked() = (%v, %v, %v), want (%v, %v, %v)",
					eff, nudge, ok, tc.wantEff, tc.wantNudge, tc.wantOK)
			}
		})
	}
}

// TestApplySizeSkipsUnchanged checks that applySizeLocked does not issue a
// resize when the effective size already matches the PTY.
func TestApplySizeSkipsUnchanged(t *testing.T) {
	calls := 0

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})

	v := &view{size: Size{Cols: 80, Rows: 24}}
	h := &host{
		views:       map[*view]struct{}{v: {}},
		ptmx:        pr,
		appliedSize: Size{Cols: 80, Rows: 24},
		setWinsize: func(_ int, _ *unix.Winsize) error {
			calls++
			return nil
		},
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	h.applySizeLocked()
	if calls != 0 {
		t.Fatalf("applySizeLocked issued %d resize(s) for an unchanged size, want 0", calls)
	}

	v.size = Size{Cols: 60, Rows: 20}
	h.applySizeLocked()
	if calls != 1 {
		t.Fatalf("applySizeLocked issued %d resize(s) after a change, want 1", calls)
	}

	h.applySizeLocked()
	if calls != 1 {
		t.Fatalf("applySizeLocked issued %d resize(s) for an unchanged size, want still 1", calls)
	}
}

// winsizeRecorder records PTY resize calls in order and still performs the
// ioctl, so the harness sees the SIGWINCH the holder sends.
type winsizeRecorder struct {
	mu    sync.Mutex
	calls []Size
	times []time.Time
	ch    chan Size
}

func newWinsizeRecorder() *winsizeRecorder {
	return &winsizeRecorder{ch: make(chan Size, 64)}
}

func (r *winsizeRecorder) record(fd int, ws *unix.Winsize) error {
	sz := Size{Cols: ws.Col, Rows: ws.Row}
	r.mu.Lock()
	r.calls = append(r.calls, sz)
	r.times = append(r.times, time.Now())
	r.mu.Unlock()
	select {
	case r.ch <- sz:
	default:
	}
	return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, ws)
}

func (r *winsizeRecorder) snapshot() ([]Size, []time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Size(nil), r.calls...), append([]time.Time(nil), r.times...)
}

func (r *winsizeRecorder) lastTime(want Size) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.calls) - 1; i >= 0; i-- {
		if r.calls[i] == want {
			return r.times[i]
		}
	}
	return time.Time{}
}

func (r *winsizeRecorder) waitUntil(t *testing.T, timeout time.Duration, pred func([]Size) bool) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if calls, _ := r.snapshot(); pred(calls) {
			return
		}
		select {
		case <-r.ch:
		case <-deadline:
			calls, _ := r.snapshot()
			t.Fatalf("timed out waiting for resize calls; got %v", calls)
		}
	}
}

func waitForSizeCall(t *testing.T, ch <-chan Size, want Size, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for a %v resize call", want)
		}
	}
}

func callsContainSequence(calls []Size, start int, seq ...Size) bool {
	next := 0
	for i := start; i < len(calls); i++ {
		if calls[i] == seq[next] {
			next++
			if next == len(seq) {
				return true
			}
		}
	}
	return false
}

// TestNudgeGuardsResize checks that a resize processed while a nudge is
// running does not resize the PTY until the nudge ends, and then applies the
// new effective size exactly once after the shrink's own width nudge.
func TestNudgeGuardsResize(t *testing.T) {
	const delay = 500 * time.Millisecond
	rec := newWinsizeRecorder()
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	spec.redrawNudgeDelay = delay
	spec.setWinsizeHook = rec.record
	h := startHost(t, spec)

	aResize := make(chan Size, 1)
	a := startAttach(t, h.sockPath, Size{Cols: 100, Rows: 50}, aResize)
	a.out.waitFor(t, "ID "+spec.ID, testTimeout)

	startAttach(t, h.sockPath, Size{Cols: 120, Rows: 30}, nil)
	// B's attach applies 100x30, then starts a nudge to 99x30.
	waitForSizeCall(t, rec.ch, Size{Cols: 99, Rows: 30}, testTimeout)
	callsBefore, _ := rec.snapshot()
	nudgeAt := rec.lastTime(Size{Cols: 99, Rows: 30})
	if nudgeAt.IsZero() {
		t.Fatal("nudge resize call has no timestamp")
	}

	// Resize A while B's nudge is running.
	aResize <- Size{Cols: 80, Rows: 60}

	// The guard must keep the new effective size out until the nudge ends. The
	// shrink also starts a width nudge, so the PTY is narrowed to 79 columns
	// first and then restored to the new effective size.
	waitForSizeCall(t, rec.ch, Size{Cols: 80, Rows: 30}, testTimeout)
	calls, _ := rec.snapshot()
	after := calls[len(callsBefore):]
	want := []Size{{Cols: 79, Rows: 30}, {Cols: 80, Rows: 30}}
	if !slices.Equal(after, want) {
		t.Fatalf("resize calls after the nudge started = %v, want %v", after, want)
	}
	restoreAt := rec.lastTime(Size{Cols: 80, Rows: 30})
	if restoreAt.Sub(nudgeAt) < delay-100*time.Millisecond {
		t.Fatalf("new effective size applied %v after the nudge started, want at least %v",
			restoreAt.Sub(nudgeAt), delay-100*time.Millisecond)
	}
}

// TestNudgeGuardsAttach checks that a view attaching while another nudge is
// running does not resize the PTY immediately; the overlapping nudges produce
// one restore, after the later nudge ends.
func TestNudgeGuardsAttach(t *testing.T) {
	const delay = 500 * time.Millisecond
	rec := newWinsizeRecorder()
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	spec.redrawNudgeDelay = delay
	spec.setWinsizeHook = rec.record
	h := startHost(t, spec)

	a := startAttach(t, h.sockPath, Size{Cols: 100, Rows: 50}, nil)
	a.out.waitFor(t, "ID "+spec.ID, testTimeout)

	startAttach(t, h.sockPath, Size{Cols: 120, Rows: 30}, nil)
	waitForSizeCall(t, rec.ch, Size{Cols: 99, Rows: 30}, testTimeout)
	callsBefore, _ := rec.snapshot()

	// Attach C while B's nudge is running. With the guard, C's attach does not
	// resize the PTY; C's own nudge runs, then the last nudge restores 80x30.
	startAttach(t, h.sockPath, Size{Cols: 80, Rows: 60}, nil)
	rec.waitUntil(t, delay+testTimeout, func(calls []Size) bool {
		return callsContainSequence(calls, len(callsBefore),
			Size{Cols: 79, Rows: 30}, Size{Cols: 80, Rows: 30})
	})

	calls, _ := rec.snapshot()
	after := calls[len(callsBefore):]
	want := []Size{{Cols: 79, Rows: 30}, {Cols: 80, Rows: 30}}
	if !slices.Equal(after, want) {
		t.Fatalf("resize calls after the second attach = %v, want %v", after, want)
	}
}

// TestNudgeRestoresAfterOnlyViewLeaves checks that when the only view leaves
// mid-nudge, the nudge restores the pre-nudge size rather than leaving the PTY
// one column narrow.
func TestNudgeRestoresAfterOnlyViewLeaves(t *testing.T) {
	const delay = 500 * time.Millisecond
	rec := newWinsizeRecorder()
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.redrawNudgeDelay = delay
	spec.setWinsizeHook = rec.record
	h := startHost(t, spec)

	v := startAttach(t, h.sockPath, Size{Cols: 100, Rows: 40}, nil)
	v.out.waitFor(t, "ID "+spec.ID, testTimeout)

	// Attach applies 100x40, then starts a nudge to 99x40.
	waitForSizeCall(t, rec.ch, Size{Cols: 99, Rows: 40}, testTimeout)
	callsBefore, _ := rec.snapshot()
	nudgeAt := rec.lastTime(Size{Cols: 99, Rows: 40})
	if nudgeAt.IsZero() {
		t.Fatal("nudge resize call has no timestamp")
	}

	v.cancel()
	if res := v.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching the view returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	// The nudge restores the pre-nudge size even though the view is gone.
	waitForSizeCall(t, rec.ch, Size{Cols: 100, Rows: 40}, testTimeout)
	calls, _ := rec.snapshot()
	after := calls[len(callsBefore):]
	want := []Size{{Cols: 100, Rows: 40}}
	if !slices.Equal(after, want) {
		t.Fatalf("resize calls after the view left = %v, want %v", after, want)
	}
	restoreAt := rec.lastTime(Size{Cols: 100, Rows: 40})
	if restoreAt.Sub(nudgeAt) < delay-100*time.Millisecond {
		t.Fatalf("pre-nudge size restored %v after the nudge started, want at least %v",
			restoreAt.Sub(nudgeAt), delay-100*time.Millisecond)
	}
}

// rawView is a view driven directly over the protocol, so a test can send a
// resize and an input frame in a known order on one connection.
type rawView struct {
	conn net.Conn
	out  bytes.Buffer
}

func startRawView(t *testing.T, sockPath string, size Size) *rawView {
	t.Helper()
	conn := dialRaw(t, sockPath)
	t.Cleanup(func() { _ = conn.Close() })
	if err := writeFrame(conn, frameHello, encodeSize(size)); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	return &rawView{conn: conn}
}

func (v *rawView) waitForCount(t *testing.T, sub string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	if err := v.conn.SetReadDeadline(deadline); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	for {
		if strings.Count(v.out.String(), sub) >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d occurrences of %q; output:\n%s", want, sub, v.out.String())
		}
		typ, payload, err := readFrame(v.conn)
		if err != nil {
			t.Fatalf("read frame: %v; output:\n%s", err, v.out.String())
		}
		if typ != frameOutput {
			t.Fatalf("unexpected frame type %d: %q", typ, payload)
		}
		_, _ = v.out.Write(payload)
	}
}

func (v *rawView) waitForLastSize(t *testing.T, cols, rows uint16, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	if err := v.conn.SetReadDeadline(deadline); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	for {
		if size, ok := lastSize(v.out.String()); ok && size == (Size{Cols: cols, Rows: rows}) {
			return
		}
		if time.Now().After(deadline) {
			size, _ := lastSize(v.out.String())
			t.Fatalf("timed out waiting for last SIZE %d %d; last was %d %d; output:\n%s",
				cols, rows, size.Cols, size.Rows, v.out.String())
		}
		typ, payload, err := readFrame(v.conn)
		if err != nil {
			t.Fatalf("read frame: %v; output:\n%s", err, v.out.String())
		}
		if typ != frameOutput {
			t.Fatalf("unexpected frame type %d: %q", typ, payload)
		}
		_, _ = v.out.Write(payload)
	}
}
