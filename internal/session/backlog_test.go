package session

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestRegionSequenceLiteralBytes pins the exact bytes of every holder sequence.
// Several plausible regressions (a clear-below off by one row, a missing ESC 8
// after setting the region) would otherwise pass because the tests compute the
// expected bytes with the same functions.
func TestRegionSequenceLiteralBytes(t *testing.T) {
	cases := []struct {
		name string
		got  []byte
		want string
	}{
		{
			name: "region set includes the restore",
			got:  regionSetSeq(20),
			want: "\x1b7\x1b[1;20r\x1b8",
		},
		{
			name: "region reset",
			got:  regionResetSeq(),
			want: "\x1b7\x1b[r\x1b8",
		},
		{
			name: "clear below starts on the next row",
			got:  clearBelowSeq(20),
			want: "\x1b7\x1b[21;1H\x1b[J\x1b8",
		},
		{
			name: "scrollback",
			got:  scrollbackSeq(3),
			want: "\x1b[3;1H\n\n\n",
		},
		{
			name: "initial",
			got:  initialRegionSeq(40, 20),
			want: "\x1b[40;1H" + strings.Repeat("\n", 40) + "\x1b[H" +
				"\x1b7\x1b[1;20r\x1b8" + "\x1b7\x1b[21;1H\x1b[J\x1b8",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if string(tc.got) != tc.want {
				t.Errorf("sequence = %q, want %q", tc.got, tc.want)
			}
		})
	}
}

// TestScrollbackSeqCapsNewlines checks that a very tall view's scrollback push
// is bounded, so it cannot overflow the view's pending limit on attach.
func TestScrollbackSeqCapsNewlines(t *testing.T) {
	got := scrollbackSeq(60000)
	if !strings.HasPrefix(string(got), "\x1b[60000;1H") {
		t.Fatalf("scrollback does not start with the cursor move: %q", got[:32])
	}
	if n := strings.Count(string(got), "\n"); n != maxScrollbackNewlines {
		t.Errorf("newlines = %d, want %d", n, maxScrollbackNewlines)
	}
	wantLen := len("\x1b[60000;1H") + maxScrollbackNewlines
	if len(got) != wantLen {
		t.Errorf("length = %d, want %d", len(got), wantLen)
	}
}

// TestRegionRewriterThreeParamsAndControls checks that DECSTBM sequences with
// extra parameters or C0 controls inside are still rewritten, and that the top
// margin is clamped so the rewritten region is valid.
func TestRegionRewriterThreeParamsAndControls(t *testing.T) {
	cases := []struct {
		name string
		in   string
		rows uint16
		want string
	}{
		{"three parameters", "\x1b[1;24;5r", 20, "\x1b[1;20r"},
		{"three parameters bottom inside", "\x1b[1;5;9r", 20, "\x1b[1;5;9r"},
		{"control inside", "\x1b[1;24\x07r", 20, "\x1b[1;20r"},
		{"bare with control", "\x1b[\x01r", 20, "\x1b[1;20r"},
		{"clamp top", "\x1b[30;40r", 20, "\x1b[20;20r"},
		{"clamp top with default bottom", "\x1b[30r", 20, "\x1b[20;20r"},
		{"sub-parameter unchanged", "\x1b[1:24r", 20, "\x1b[1:24r"},
		{"private marker unchanged", "\x1b[?1;24r", 20, "\x1b[?1;24r"},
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

// TestRegionRewriterReappliesAfterRISAndDECSTR checks that a full reset and a
// soft reset are followed by the shared scroll region for a taller view.
func TestRegionRewriterReappliesAfterRISAndDECSTR(t *testing.T) {
	var r regionRewriter
	want := "\x1bc" + string(regionSetSeq(20))
	if got := string(r.feed([]byte("\x1bc"), 20)); got != want {
		t.Errorf("RIS feed = %q, want %q", got, want)
	}

	r = regionRewriter{}
	want = "\x1b[!p" + string(regionSetSeq(20))
	if got := string(r.feed([]byte("\x1b[!p"), 20)); got != want {
		t.Errorf("DECSTR feed = %q, want %q", got, want)
	}

	// A view that is not taller leaves the harness's own reset unchanged.
	r = regionRewriter{}
	if got := string(r.feed([]byte("\x1bc"), 0)); got != "\x1bc" {
		t.Errorf("RIS feed for a non-taller view = %q, want %q", got, "\x1bc")
	}
}

// TestRegionRewriterDefersHolderSequenceWhileSaveOpen checks that a holder
// sequence is not inserted while the harness has an open cursor save, because
// the holder's ESC 7/ESC 8 would overwrite the terminal's single saved-cursor
// slot.
func TestRegionRewriterDefersHolderSequenceWhileSaveOpen(t *testing.T) {
	var r regionRewriter
	if got := string(r.feed([]byte("\x1b7"), 20)); got != "\x1b7" {
		t.Fatalf("save feed = %q, want %q", got, "\x1b7")
	}
	r.hold([]byte("HOLDER"))
	if got := string(r.feed([]byte("X"), 20)); got != "X" {
		t.Errorf("held sequence emitted while the save was open: got %q", got)
	}
	if got := string(r.feed([]byte("\x1b8"), 20)); got != "\x1b8HOLDER" {
		t.Errorf("held sequence after restore = %q, want %q", got, "\x1b8HOLDER")
	}
	if r.saveDepth != 0 {
		t.Errorf("saveDepth = %d after the restore, want 0", r.saveDepth)
	}

	// ANSI CSI s / CSI u use the same slot on terminals that alias them.
	r = regionRewriter{}
	r.feed([]byte("\x1b[s"), 20)
	r.hold([]byte("H"))
	if got := string(r.feed([]byte("Y"), 20)); got != "Y" {
		t.Errorf("held sequence emitted while CSI s was open: got %q", got)
	}
	if got := string(r.feed([]byte("\x1b[u"), 20)); got != "\x1b[uH" {
		t.Errorf("held sequence after CSI u = %q, want %q", got, "\x1b[uH")
	}

	// RIS resets the saved-cursor slot, so the held sequence can follow it.
	r = regionRewriter{}
	r.feed([]byte("\x1b7"), 20)
	r.hold([]byte("H"))
	want := "\x1bc" + string(regionSetSeq(20)) + "H"
	if got := string(r.feed([]byte("\x1bc"), 20)); got != want {
		t.Errorf("held sequence after RIS = %q, want %q", got, want)
	}
}

// TestRegionRewriterDoesNotSplitUTF8 checks that a split UTF-8 character is
// held until complete, so a holder sequence cannot be inserted between its
// bytes.
func TestRegionRewriterDoesNotSplitUTF8(t *testing.T) {
	var r regionRewriter
	if got := string(r.feed([]byte{0xE2}, 20)); got != "" {
		t.Fatalf("first byte produced %q, want it held", got)
	}
	r.hold([]byte("HOLDER"))
	if got := string(r.feed([]byte{0x82}, 20)); got != "" {
		t.Errorf("second byte produced %q, want the character still held", got)
	}
	if got := string(r.feed([]byte{0xAC}, 20)); got != "\u20acHOLDER" {
		t.Errorf("completed character = %q, want %q", got, "\u20acHOLDER")
	}
}

// TestRegionRewriterDoesNotSplitGenericESC checks that an unknown multi-byte
// ESC sequence (such as ESC ( B for a character set) is held until complete,
// so a holder sequence is not inserted between the ESC and its final byte.
func TestRegionRewriterDoesNotSplitGenericESC(t *testing.T) {
	var r regionRewriter
	if got := string(r.feed([]byte("\x1b("), 20)); got != "" {
		t.Fatalf("partial ESC sequence produced %q, want it held", got)
	}
	r.hold([]byte("HOLDER"))
	if got := string(r.feed([]byte("B"), 20)); got != "\x1b(BHOLDER" {
		t.Errorf("completed ESC sequence = %q, want %q", got, "\x1b(BHOLDER")
	}
}

// TestTallerViewResizeResendsRegion checks that a taller view that resizes but
// stays taller gets its scroll region and clear-below re-sent: terminals drop
// the region on resize.
func TestTallerViewResizeResendsRegion(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "ID "+spec.ID, testTimeout)

	resize := make(chan Size, 1)
	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, resize)
	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)
	tall.out.waitFor(t, "ID "+spec.ID, testTimeout)

	tallBefore := tall.out.String()
	resize <- Size{Cols: 120, Rows: 50}

	tall.out.waitForCount(t, string(regionSetSeq(20)), 2, testTimeout)
	tall.out.waitForCount(t, string(clearBelowSeq(20)), 2, testTimeout)
	tallDelta := tall.out.String()[len(tallBefore):]
	if !strings.Contains(tallDelta, string(regionSetSeq(20))) {
		t.Errorf("tall view did not get its region re-sent after the resize:\n%q", tallDelta)
	}
	if !strings.Contains(tallDelta, string(clearBelowSeq(20))) {
		t.Errorf("tall view did not get the clear-below re-sent after the resize:\n%q", tallDelta)
	}
}

// waitForPart1 waits for the harness's first-half marker and gives the holder
// a moment to read the split sequence from the PTY before the test changes the
// view. The marker is a file, so the harness cannot signal without writing
// terminal output that would complete the sequence.
func waitForPart1(t *testing.T, path string) {
	t.Helper()
	waitForPath(t, path)
	time.Sleep(200 * time.Millisecond)
}

// TestHolderSequenceNotInsertedInsideSplitColorWhenViewLeaves reproduces the
// backlog example: the harness writes ESC[38;5;, the short view leaves, and the
// rest of the colour CSI must not print as text because the holder's region
// reset landed inside it.
func TestHolderSequenceNotInsertedInsideSplitColorWhenViewLeaves(t *testing.T) {
	part1 := filepath.Join(t.TempDir(), "part1")
	spec := harnessSpec(t, "splitcolor", Size{Cols: 80, Rows: 20},
		"CRUCIBLE_TEST_PART1_FILE="+part1)
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "READY", testTimeout)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)
	tall.out.waitFor(t, "READY", testTimeout)

	tall.in.send(t, "\n")
	waitForPart1(t, part1)

	short.cancel()
	if res := short.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching the short view returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	tallBefore := tall.out.String()
	tall.in.send(t, "\n")
	tall.out.waitFor(t, "RED", testTimeout)

	delta := tall.out.String()[len(tallBefore):]
	if strings.Contains(delta, "\x1b[38;5;\x1b") {
		t.Errorf("holder sequence was inserted inside the harness's CSI:\n%q", delta)
	}
	if !strings.Contains(delta, "\x1b[38;5;196m") {
		t.Errorf("the completed colour sequence was not delivered:\n%q", delta)
	}
	if !strings.Contains(delta, "RED") {
		t.Errorf("the text after the colour sequence was not delivered:\n%q", delta)
	}
	colourAt := strings.Index(delta, "\x1b[38;5;196m")
	resetAt := strings.Index(delta, string(regionResetSeq()))
	if resetAt < 0 {
		t.Errorf("the region reset was not delivered:\n%q", delta)
	} else if colourAt < 0 || resetAt < colourAt {
		t.Errorf("region reset at %d is not after the completed colour sequence at %d:\n%q",
			resetAt, colourAt, delta)
	}
}

// TestHolderSequenceNotInsertedInsideSplitColorWhenViewBecomesTaller checks the
// same split-sequence rule when a view that was not taller becomes taller while
// a harness CSI is pending.
func TestHolderSequenceNotInsertedInsideSplitColorWhenViewBecomesTaller(t *testing.T) {
	part1 := filepath.Join(t.TempDir(), "part1")
	spec := harnessSpec(t, "splitcolor", Size{Cols: 80, Rows: 20},
		"CRUCIBLE_TEST_PART1_FILE="+part1)
	spec.StartOnAttach = true
	h := startHost(t, spec)

	first := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	first.out.waitFor(t, "READY", testTimeout)

	second := startRawView(t, h.sockPath, Size{Cols: 120, Rows: 20})
	second.waitForCount(t, "READY", 1, testTimeout)

	if err := writeFrame(second.conn, frameInput, []byte("\n")); err != nil {
		t.Fatalf("write input: %v", err)
	}
	waitForPart1(t, part1)

	secondBefore := second.out.String()
	// Resize first, then type: the frames are read in order on this
	// connection, so the view is taller when the second half arrives.
	if err := writeFrame(second.conn, frameResize, encodeSize(Size{Cols: 120, Rows: 40})); err != nil {
		t.Fatalf("write resize: %v", err)
	}
	if err := writeFrame(second.conn, frameInput, []byte("\n")); err != nil {
		t.Fatalf("write input: %v", err)
	}

	second.waitForCount(t, "RED", 1, testTimeout)
	delta := second.out.String()[len(secondBefore):]
	if strings.Contains(delta, "\x1b[38;5;\x1b") {
		t.Errorf("holder sequence was inserted inside the harness's CSI:\n%q", delta)
	}
	if !strings.Contains(delta, "\x1b[38;5;196m") {
		t.Errorf("the completed colour sequence was not delivered:\n%q", delta)
	}
	colourAt := strings.Index(delta, "\x1b[38;5;196m")
	setAt := strings.Index(delta, string(regionSetSeq(20)))
	if setAt < 0 {
		t.Errorf("the region set was not delivered:\n%q", delta)
	} else if colourAt < 0 || setAt < colourAt {
		t.Errorf("region set at %d is not after the completed colour sequence at %d:\n%q",
			setAt, colourAt, delta)
	}
}

// TestHolderSequenceNotInsertedInsideSplitUTF8 reproduces the split-character
// variant: the holder's region reset must not be inserted between the bytes of
// a UTF-8 character.
func TestHolderSequenceNotInsertedInsideSplitUTF8(t *testing.T) {
	part1 := filepath.Join(t.TempDir(), "part1")
	spec := harnessSpec(t, "splitutf8", Size{Cols: 80, Rows: 20},
		"CRUCIBLE_TEST_PART1_FILE="+part1)
	spec.StartOnAttach = true
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "READY", testTimeout)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, string(regionSetSeq(20)), testTimeout)
	tall.out.waitFor(t, "READY", testTimeout)

	tall.in.send(t, "\n")
	waitForPart1(t, part1)

	short.cancel()
	if res := short.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching the short view returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	tallBefore := tall.out.String()
	tall.in.send(t, "\n")
	tall.out.waitFor(t, "EURO", testTimeout)

	delta := tall.out.String()[len(tallBefore):]
	if strings.Contains(delta, "\xe2\x1b") {
		t.Errorf("holder sequence was inserted inside the UTF-8 character:\n%q", delta)
	}
	if !strings.Contains(delta, "\u20ac") {
		t.Errorf("the completed UTF-8 character was not delivered:\n%q", delta)
	}
	charAt := strings.Index(delta, "\u20ac")
	resetAt := strings.Index(delta, string(regionResetSeq()))
	if resetAt < 0 {
		t.Errorf("the region reset was not delivered:\n%q", delta)
	} else if charAt < 0 || resetAt < charAt {
		t.Errorf("region reset at %d is not after the character at %d:\n%q", resetAt, charAt, delta)
	}
}

// TestHeightOnlyGrowNudges checks that a change of the shared size in height
// only (the smallest view gets taller) still nudges the width for a full
// redraw.
func TestHeightOnlyGrowNudges(t *testing.T) {
	rec := newWinsizeRecorder()
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	spec.setWinsizeHook = rec.record
	h := startHost(t, spec)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	tall.out.waitFor(t, "SIZE 120 40", testTimeout)

	resize := make(chan Size, 1)
	small := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, resize)
	small.in.send(t, "small\n")
	small.out.waitFor(t, "GOT small", testTimeout)
	small.out.waitForLastSize(t, 80, 20, testTimeout)

	// Let the attach nudge finish, then snapshot the calls.
	rec.waitUntil(t, testTimeout, func(calls []Size) bool {
		return callsContainSequence(calls, 0, Size{Cols: 79, Rows: 20}, Size{Cols: 80, Rows: 20})
	})
	callsBefore, _ := rec.snapshot()

	// The smallest view grows from 20 to 24 rows; columns are unchanged. The
	// shared size changes, so the holder must nudge the width and restore.
	resize <- Size{Cols: 80, Rows: 24}
	rec.waitUntil(t, testTimeout, func(calls []Size) bool {
		return callsContainSequence(calls, len(callsBefore), Size{Cols: 79, Rows: 24}, Size{Cols: 80, Rows: 24})
	})
}

// TestAttachLeavesRoomForTallViewWithFullReplay reproduces the silent attach
// drop: the replay buffer is full of harness region resets, which the rewriter
// expands, and the new view is very tall, so its scrollback newlines and the
// rewritten replay would exceed the pending limit. The attach must survive.
func TestAttachLeavesRoomForTallViewWithFullReplay(t *testing.T) {
	old := nonActiveBehind
	nonActiveBehind = 200 << 10
	t.Cleanup(func() { nonActiveBehind = old })

	spec := harnessSpec(t, "regionflood", Size{Cols: 80, Rows: 20},
		"CRUCIBLE_TEST_REGION_FLOOD=32768")
	spec.StartOnAttach = true
	spec.ReplayBytes = 128 << 10
	h := startHost(t, spec)

	short := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 20}, nil)
	short.out.waitFor(t, "READY", testTimeout)
	short.in.send(t, "\n")
	short.out.waitFor(t, "FLOODED", testTimeout)

	tall := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 60000}, nil)
	tall.out.waitFor(t, "FLOODED", testTimeout)
	tall.in.send(t, "\n")
	tall.out.waitFor(t, "DONE", testTimeout)
}

// TestRestoreAfterNudgeReappliesRegions checks that a region change that is
// pending while a nudge holds the PTY still is applied when the nudge ends.
func TestRestoreAfterNudgeReappliesRegions(t *testing.T) {
	short := &view{size: Size{Cols: 80, Rows: 20}}
	tall := &view{size: Size{Cols: 120, Rows: 40}}
	short.cond = sync.NewCond(&short.mu)
	tall.cond = sync.NewCond(&tall.mu)

	h := &host{
		views:       map[*view]struct{}{short: {}, tall: {}},
		nudgeCount:  1,
		nudgeSize:   Size{Cols: 120, Rows: 40},
		appliedSize: Size{Cols: 80, Rows: 20},
	}

	h.mu.Lock()
	h.nudgeCount = 0
	h.restoreAfterNudgeLocked()
	h.mu.Unlock()

	tall.mu.Lock()
	got := string(tall.buf)
	tall.mu.Unlock()
	want := string(regionSetSeq(20)) + string(clearBelowSeq(20))
	if got != want {
		t.Errorf("tall view buffer = %q, want %q", got, want)
	}
}

// TestNonblockingPTYKeepsBlockingMasterOnDarwin checks the darwin branch
// directly on any host: kqueue may accept a PTY master but never fire, so the
// blocking master is kept there.
func TestNonblockingPTYKeepsBlockingMasterOnDarwin(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})

	got := nonblockingPTYFor("darwin", pr)
	if got != pr {
		t.Fatalf("nonblockingPTYFor(darwin) returned a different file")
	}
	flags, err := unix.FcntlInt(pr.Fd(), unix.F_GETFL, 0)
	if err != nil {
		t.Fatalf("read file flags: %v", err)
	}
	if flags&unix.O_NONBLOCK != 0 {
		t.Error("the master was left non-blocking on darwin")
	}
}

type eagainReader struct {
	calls int
	data  []byte
}

func (r *eagainReader) Read(p []byte) (int, error) {
	r.calls++
	if r.calls == 1 {
		return 0, syscall.EAGAIN
	}
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, io.EOF
}

// TestReadPTYRetriesEAGAIN checks that the PTY reader retries a non-blocking
// descriptor that reports EAGAIN instead of ending the session.
func TestReadPTYRetriesEAGAIN(t *testing.T) {
	h := &host{
		buf:      newReplayBuffer(64 << 10),
		views:    make(map[*view]struct{}),
		modes:    newModeTracker(),
		readDone: make(chan struct{}),
		readStop: make(chan struct{}),
	}
	r := &eagainReader{data: []byte("hello")}
	h.readLoop(r)

	if got := string(h.buf.snapshot()); got != "hello" {
		t.Fatalf("readLoop output = %q, want %q (Read calls = %d)", got, "hello", r.calls)
	}
	if r.calls < 2 {
		t.Fatalf("Read calls = %d, want at least 2 (EAGAIN then success)", r.calls)
	}
}

// TestStartHostUsesShortRuntimeFolderWithLongTMPDIR checks that the session
// test helper does not inherit a long TMPDIR (as on macOS) and push the socket
// path over the Unix limit.
func TestStartHostUsesShortRuntimeFolderWithLongTMPDIR(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})

	longBase := filepath.Join("/tmp", strings.Repeat("a", 200))
	if err := os.Mkdir(longBase, 0o700); err != nil {
		t.Fatalf("mkdir long TMPDIR: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(longBase) })
	t.Setenv("TMPDIR", longBase)

	h := startHost(t, spec)
	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	v.out.waitFor(t, "ID "+spec.ID, testTimeout)
}
