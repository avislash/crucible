package session

import (
	"errors"
	"strings"
	"testing"
)

// TestShortViewAttachSetsRegionOnTallerView checks that attaching a shorter
// view makes the already-attached taller view get a scroll region covering the
// new shared height, while the shorter view itself gets no region.
func TestShortViewAttachSetsRegionOnTallerView(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHost(t, spec)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, "ID "+spec.ID, testTimeout)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.in.send(t, "short\n")
	short.out.waitFor(t, "GOT short", testTimeout)

	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)
	tallOut := tall.out.String()
	if !strings.Contains(tallOut, string(clearBelowSeq(20))) {
		t.Errorf("tall view did not get the clear-below sequence:\n%q", tallOut)
	}
	if strings.Contains(tallOut, string(regionSetSeq(40))) {
		t.Errorf("tall view was given a region before a shorter view attached:\n%q", tallOut)
	}

	shortOut := short.out.String()
	if strings.Contains(shortOut, string(regionSetSeq(20))) {
		t.Errorf("short view got a scroll region it does not need:\n%q", shortOut)
	}
	if strings.Contains(shortOut, string(clearBelowSeq(20))) {
		t.Errorf("short view got a clear-below sequence it does not need:\n%q", shortOut)
	}
}

// TestShortViewLeavingRemovesRegionAndNudges checks that when the shorter view
// leaves, the taller view's region is removed and the width is nudged so the
// harness redraws cleanly at the new effective size.
func TestShortViewLeavingRemovesRegionAndNudges(t *testing.T) {
	rec := newWinsizeRecorder()
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	spec.setWinsizeHook = rec.record
	h := startHost(t, spec)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, "ID "+spec.ID, testTimeout)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.in.send(t, "short\n")
	short.out.waitFor(t, "GOT short", testTimeout)
	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)

	// Let the short view's attach nudge finish before detaching, so the calls
	// after the detach are only the departure's.
	rec.waitUntil(t, testTimeout, func(calls []Size) bool {
		return callsContainSequence(calls, 0, Size{Cols: 79, Rows: 20}, Size{Cols: 80, Rows: 20})
	})
	callsBefore, _ := rec.snapshot()

	short.cancel()
	if res := short.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching the short view returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	tall.out.waitFor(t, string(regionResetSeq()), testTimeout)
	rec.waitUntil(t, testTimeout, func(calls []Size) bool {
		return callsContainSequence(calls, len(callsBefore), Size{Cols: 119, Rows: 40}, Size{Cols: 120, Rows: 40})
	})
}

// TestTallViewAttachPushesScrollbackBeforeReplay checks the bytes a new taller
// view receives before its replay: the previous screen is pushed into
// scrollback, then the cursor is homed, the region is set and the area below is
// cleared. The shorter view gets only the attach nudge redraw.
func TestTallViewAttachPushesScrollbackBeforeReplay(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "ID "+spec.ID, testTimeout)
	short.out.waitFor(t, "SIZE 80 20", testTimeout)
	shortBefore := short.out.String()

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, "SIZE 80 20", testTimeout)

	wantPrefix := string(scrollbackSeq(40)) + "\x1b[H" + string(regionSetSeq(20)) + string(clearBelowSeq(20))
	tallOut := tall.out.String()
	if !strings.HasPrefix(tallOut, wantPrefix) {
		t.Fatalf("tall view output starts with %q, want %q", tallOut, wantPrefix)
	}
	if idAt := strings.Index(tallOut, "ID "); idAt < len(wantPrefix) {
		t.Errorf("replay marker ID at %d, want after the %d-byte initial sequence:\n%q",
			idAt, len(wantPrefix), tallOut)
	}

	short.out.waitFor(t, "SIZE 79 20", testTimeout)
	short.out.waitForLastSize(t, 80, 20, testTimeout)
	shortDelta := short.out.String()[len(shortBefore):]
	for _, seq := range [][]byte{scrollbackSeq(40), regionSetSeq(20), clearBelowSeq(20)} {
		if strings.Contains(shortDelta, string(seq)) {
			t.Errorf("short view received the tall view's sequence %q:\n%q", seq, shortDelta)
		}
	}
	if !strings.Contains(shortDelta, "SIZE ") {
		t.Errorf("short view did not receive the attach nudge redraw:\n%q", shortDelta)
	}
}

// TestTallViewInitialSequenceBeforeModePrefix checks the byte order a new
// taller view receives when the harness has terminal modes to re-apply: the
// scrollback push, region and clear come before both the mode prefix and the
// replay.
func TestTallViewInitialSequenceBeforeModePrefix(t *testing.T) {
	spec := harnessSpec(t, "modes", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "MODES", testTimeout)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, "MODES", testTimeout)

	wantPrefix := initialRegionSeq(40, 20)
	tallOut := tall.out.String()
	if !strings.HasPrefix(tallOut, string(wantPrefix)) {
		t.Fatalf("tall view output starts with %q, want %q", tallOut, wantPrefix)
	}
	prefixAt := strings.Index(tallOut[len(wantPrefix):], "\x1b[?1049h")
	modesAt := strings.Index(tallOut, "MODES")
	if prefixAt < 0 || modesAt < 0 || len(wantPrefix)+prefixAt > modesAt {
		t.Errorf("mode prefix at %d and MODES at %d, want the prefix before the replay and after the initial sequence:\n%q",
			len(wantPrefix)+prefixAt, modesAt, tallOut)
	}
}

// TestTallerViewRewritesSplitRegionReset checks that a harness's full-screen
// region reset, split across two writes, is rewritten for the taller view and
// left untouched for the shorter one.
func TestTallerViewRewritesSplitRegionReset(t *testing.T) {
	spec := harnessSpec(t, "region", Size{Cols: 80, Rows: 24}, "CRUCIBLE_TEST_REGION=\x1b[r")
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "READY", testTimeout)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, "READY", testTimeout)
	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)

	tallBefore := tall.out.String()
	shortBefore := short.out.String()

	short.in.send(t, "\n")
	tall.out.waitFor(t, "PRINTED", testTimeout)
	short.out.waitFor(t, "PRINTED", testTimeout)

	tallDelta := tall.out.String()[len(tallBefore):]
	shortDelta := short.out.String()[len(shortBefore):]
	if strings.Contains(tallDelta, "\x1b[r") {
		t.Errorf("tall view received the harness's region reset unrewritten:\n%q", tallDelta)
	}
	if !strings.Contains(tallDelta, "\x1b[1;20r") {
		t.Errorf("tall view did not receive the rewritten region reset:\n%q", tallDelta)
	}
	if !strings.Contains(shortDelta, "\x1b[r") {
		t.Errorf("short view did not receive the harness's region reset unchanged:\n%q", shortDelta)
	}
}

// TestTallerViewLeavesSmallRegionUnchanged checks that a harness region reset
// whose bottom margin is already inside the shared height is not rewritten.
func TestTallerViewLeavesSmallRegionUnchanged(t *testing.T) {
	spec := harnessSpec(t, "region", Size{Cols: 80, Rows: 24}, "CRUCIBLE_TEST_REGION=\x1b[2;5r")
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "READY", testTimeout)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, "READY", testTimeout)
	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)

	tallBefore := tall.out.String()
	shortBefore := short.out.String()

	short.in.send(t, "\n")
	tall.out.waitFor(t, "PRINTED", testTimeout)
	short.out.waitFor(t, "PRINTED", testTimeout)

	tallDelta := tall.out.String()[len(tallBefore):]
	shortDelta := short.out.String()[len(shortBefore):]
	if !strings.Contains(tallDelta, "\x1b[2;5r") {
		t.Errorf("tall view did not receive the sub-region reset unchanged:\n%q", tallDelta)
	}
	if strings.Contains(tallDelta, "\x1b[2;20r") {
		t.Errorf("tall view rewrote a region reset already inside the shared height:\n%q", tallDelta)
	}
	if !strings.Contains(shortDelta, "\x1b[2;5r") {
		t.Errorf("short view did not receive the sub-region reset unchanged:\n%q", shortDelta)
	}
}

// TestTallViewShrinkRemovesRegion checks that a taller view that shrinks to the
// shared height loses its scroll region.
func TestTallViewShrinkRemovesRegion(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "ID "+spec.ID, testTimeout)

	resize := make(chan Size, 1)
	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, resize)
	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)
	tallBefore := tall.out.String()

	resize <- Size{Cols: 120, Rows: 20}
	tall.out.waitFor(t, string(regionResetSeq()), testTimeout)
	if !strings.Contains(tall.out.String()[len(tallBefore):], string(regionResetSeq())) {
		t.Errorf("tall view did not receive the region reset after shrinking to the shared height")
	}
}

// TestUnchangedRegionNotResent checks that typing in a taller view does not
// re-send its region: the tracked applied region is unchanged.
func TestUnchangedRegionNotResent(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "ID "+spec.ID, testTimeout)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)
	tall.out.waitFor(t, "ID "+spec.ID, testTimeout)
	tallBefore := tall.out.String()

	tall.in.send(t, "hello\n")
	tall.out.waitFor(t, "GOT hello", testTimeout)

	tallDelta := tall.out.String()[len(tallBefore):]
	for _, seq := range [][]byte{regionSetSeq(20), clearBelowSeq(20), regionResetSeq()} {
		if strings.Contains(tallDelta, string(seq)) {
			t.Errorf("typing in the tall view re-sent %q:\n%q", seq, tallDelta)
		}
	}
	if !strings.Contains(tallDelta, "GOT hello") {
		t.Errorf("tall view did not receive the echo:\n%q", tallDelta)
	}
}

// TestRegionRewriterUnit pins the rewrite rules and the split-sequence state
// without a PTY.
func TestRegionRewriterUnit(t *testing.T) {
	cases := []struct {
		name string
		in   string
		rows uint16
		want string
	}{
		{"bare reset", "\x1b[r", 20, "\x1b[1;20r"},
		{"semicolon reset", "\x1b[;r", 20, "\x1b[1;20r"},
		{"zero zero reset", "\x1b[0;0r", 20, "\x1b[1;20r"},
		{"missing bottom", "\x1b[2r", 20, "\x1b[2;20r"},
		{"bottom at shared height", "\x1b[1;20r", 20, "\x1b[1;20r"},
		{"bottom beyond shared height", "\x1b[1;24r", 20, "\x1b[1;20r"},
		{"bottom inside shared height", "\x1b[2;5r", 20, "\x1b[2;5r"},
		{"private marker", "\x1b[?1;24r", 20, "\x1b[?1;24r"},
		{"intermediate", "\x1b[1;24$r", 20, "\x1b[1;24$r"},
		{"sub-parameter", "\x1b[1:24r", 20, "\x1b[1:24r"},
		{"other final", "\x1b[1;24H", 20, "\x1b[1;24H"},
		{"text around", "a\x1b[2;5rb", 20, "a\x1b[2;5rb"},
		{"osc with r", "\x1b]0;r\x07", 20, "\x1b]0;r\x07"},
		{"decsc", "\x1b7\x1b[r\x1b8", 20, "\x1b7\x1b[1;20r\x1b8"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var r regionRewriter
			if got := string(r.feed([]byte(tc.in), tc.rows)); got != tc.want {
				t.Errorf("feed(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if len(r.pending) != 0 {
				t.Errorf("feed(%q) left %d pending bytes: %q", tc.in, len(r.pending), r.pending)
			}
		})
	}
}

// TestRegionRewriterSplit checks that a sequence split across feeds is held and
// rewritten once complete, and that flushing returns it unchanged.
func TestRegionRewriterSplit(t *testing.T) {
	var r regionRewriter
	if got := string(r.feed([]byte("\x1b["), 20)); got != "" {
		t.Errorf("first half produced %q, want nothing held", got)
	}
	if got := string(r.feed([]byte("r"), 20)); got != "\x1b[1;20r" {
		t.Errorf("second half produced %q, want the rewritten reset", got)
	}

	if got := string(r.feed([]byte("\x1b[2;"), 20)); got != "" {
		t.Errorf("partial sub-region produced %q, want nothing held", got)
	}
	if got := string(r.flush()); got != "\x1b[2;" {
		t.Errorf("flush = %q, want the held bytes unchanged", got)
	}
	if len(r.pending) != 0 {
		t.Errorf("flush left %d pending bytes", len(r.pending))
	}
}
