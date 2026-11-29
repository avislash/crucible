package session

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestFilterReplayDropsQueriesAndSideEffects(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"DA no parameters", "\x1b[c", ""},
		{"DA parameter zero", "\x1b[0c", ""},
		{"DA greater than", "\x1b[>c", ""},
		{"DA greater than zero", "\x1b[>0c", ""},
		{"DA equals", "\x1b[=c", ""},
		{"DA equals zero", "\x1b[=0c", ""},
		{"DSR status", "\x1b[5n", ""},
		{"DSR cursor position", "\x1b[6n", ""},
		{"CPR private", "\x1b[?6n", ""},
		{"DSR private other", "\x1b[?1n", ""},
		{"DECRQM", "\x1b[0$p", ""},
		{"DECRQM private", "\x1b[?6$p", ""},
		{"XTVERSION", "\x1b[>q", ""},
		{"XTVERSION zero", "\x1b[>0q", ""},
		{"kitty keyboard query", "\x1b[?u", ""},
		{"window report 11", "\x1b[11t", ""},
		{"window report 13", "\x1b[13t", ""},
		{"window report 14", "\x1b[14t", ""},
		{"window report 15", "\x1b[15t", ""},
		{"window report 16", "\x1b[16t", ""},
		{"window report 18", "\x1b[18t", ""},
		{"window report 19", "\x1b[19t", ""},
		{"window report 20", "\x1b[20t", ""},
		{"window report 21", "\x1b[21t", ""},
		{"OSC 4 colour query BEL", "\x1b]4;1;?\x07", ""},
		{"OSC 10 colour query ST", "\x1b]10;?\x1b\\", ""},
		{"OSC 11 colour query BEL", "\x1b]11;?\x07", ""},
		{"OSC 12 colour query ST", "\x1b]12;?\x1b\\", ""},
		{"OSC 52 clipboard", "\x1b]52;c;Zm9v\x07", ""},
		{"OSC 9 notification", "\x1b]9;hi\x07", ""},
		{"OSC 777 notification", "\x1b]777;notify;hi\x1b\\", ""},
		{"DECRQSS", "\x1bP$q\"m\x1b\\", ""},
		{"XTGETTCAP", "\x1bP+q544e\x1b\\", ""},
		{"OSC 99 kitty notification", "\x1b]99;i=1:d=0;hi\x07", ""},
		{"DECID", "\x1bZ", ""},
		{"XTSMGRAPHICS read", "\x1b[?1;1;0S", ""},
		{"window report multiple parameters", "\x1b[11;2t", ""},
		{"window report three parameters", "\x1b[14;1;2t", ""},
		{"DECREQTPARM", "\x1b[x", ""},
		{"DECREQTPARM zero", "\x1b[0x", ""},
		{"ENQ", "\x05", ""},
		{"kitty graphics query", "\x1b_Ga=q,i=1;\x1b\\", ""},
		{"kitty graphics upload without q", "\x1b_Ga=t,i=1;\x1b\\", ""},
		{"kitty graphics transmit without q", "\x1b_Gf=32,s=1,v=1,i=1;\x1b\\", ""},
		{"kitty keyboard push", "\x1b[>1u", ""},
		{"kitty keyboard pop", "\x1b[<1u", ""},
		{"kitty keyboard set", "\x1b[=1;1u", ""},
		{"DSR first parameter", "\x1b[6;1n", ""},
		{"DSR status first parameter", "\x1b[5;1n", ""},
		{"XTSMGRAPHICS any private S", "\x1b[?1;2;0S", ""},
		{"XTSMGRAPHICS bare private S", "\x1b[?S", ""},
		{"XTQMODKEYS", "\x1b[?4m", ""},
		{"XTQMODKEYS one", "\x1b[?1m", ""},
		{"DECRQPSR", "\x1b[1$w", ""},
		{"DECRQSS u", "\x1b[1$u", ""},
		{"DECRQCRA", "\x1b[1;2*y", ""},
		{"CSI hash R", "\x1b[1#R", ""},
		{"OSC 4 any query field", "\x1b]4;?;x\x07", ""},
		{"OSC 5 query", "\x1b]5;?\x07", ""},
		{"OSC 10 query with extra field", "\x1b]10;?;rgb:0000/0000/0000\x07", ""},
		{"OSC 21 query", "\x1b]21;?\x07", ""},
		{"OSC 1337 notification", "\x1b]1337;Notify;hi\x07", ""},
		{"OSC 5522", "\x1b]5522;data\x07", ""},
		{"BEL inside dropped CSI is not re-emitted", "\x1b[6\x07n", ""},
		{"DEL inside dropped CSI is stripped", "\x1b[6\x7fn", ""},
		{"C0 inside dropped CSI is re-emitted", "\x1b[6\x01n", "\x01"},
		{"standalone BEL", "a\x07b", "ab"},
		{"BEL alone", "\x07", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(filterReplay([]byte(tc.in))); got != tc.want {
				t.Errorf("filterReplay(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFilterReplayKeepsEverythingElse(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"plain text", "hello"},
		{"UTF-8", "héllo → ✓"},
		{"SGR", "\x1b[1;31mred\x1b[0m"},
		{"cursor mode", "\x1b[?25l"},
		{"alternate screen", "\x1b[?1049h"},
		{"bracketed paste", "\x1b[?2004h"},
		{"mouse modes", "\x1b[?1000;1006h"},
		{"clear", "\x1b[2J"},
		{"OSC title", "\x1b]0;title\x07"},
		{"OSC 4 colour value", "\x1b]4;1;rgb:00/00/00\x07"},
		{"OSC 10 colour value", "\x1b]10;rgb:ffff/ffff/ffff\x1b\\"},
		{"OSC hyperlink", "\x1b]8;;https://example.test\x1b\\x\x1b]8;;\x1b\\"},
		{"unknown CSI", "\x1b[999z"},
		{"ESC 7 save cursor", "\x1b7"},
		{"DSR other", "\x1b[3n"},
		{"DSR other first parameter", "\x1b[3;1n"},
		{"window report 12", "\x1b[12t"},
		{"window report 12 multiple parameters", "\x1b[12;2t"},
		{"DECREQTPARM private", "\x1b[>x"},
		{"DECFRA with intermediate", "\x1b[1;2;3;4;5$x"},
		{"DECSACE with intermediate", "\x1b[2*x"},
		{"modifyOtherKeys set", "\x1b[>4;2m"},
		{"DECRQCRA without star", "\x1b[1;2y"},
		{"CSI R without hash", "\x1b[1R"},
		{"OSC 4 non-query ? field", "\x1b]4;1;?x\x07"},
		{"kitty graphics quiet q=1", "\x1b_Ga=t,q=1,i=1;\x1b\\"},
		{"kitty graphics quiet q=2", "\x1b_Ga=t,q=2,i=1;\x1b\\"},
		{"OSC other code", "\x1b]98;hi\x07"},
		{"private DSR without question", "\x1b[>1n"},
		{"unknown DCS", "\x1bP1;2|data\x1b\\"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(filterReplay([]byte(tc.in))); got != tc.in {
				t.Errorf("filterReplay(%q) = %q, want it unchanged", tc.in, got)
			}
		})
	}
}

func TestFilterReplayKeepsIncompleteSequences(t *testing.T) {
	cases := []string{
		"abc\x1b",
		"abc\x1b[1;2",
		"abc\x1b]4;1;?",
		"abc\x1b]10;?\x1b",
		"abc\x1bP$q",
	}
	for _, in := range cases {
		if got := string(filterReplay([]byte(in))); got != in {
			t.Errorf("filterReplay(%q) = %q, want the incomplete sequence kept", in, got)
		}
	}
}

func TestFilterReplayMixed(t *testing.T) {
	in := "a\x1b[6nb\x1b[?25lc\x1b]52;c;x\x07d\x1b[11te"
	want := "ab\x1b[?25lcde"
	if got := string(filterReplay([]byte(in))); got != want {
		t.Errorf("filterReplay(%q) = %q, want %q", in, got, want)
	}
}

// TestFilterReplayStringTerminators covers the DEC/xterm string model.
func TestFilterReplayStringTerminators(t *testing.T) {
	longBody := strings.Repeat("a", maxUnterminatedString)
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"OSC ends at BEL", "a\x1b]9;hi\x07b", "ab"},
		{"OSC ends at ST", "\x1b]9;hi\x1b\\", ""},
		{"OSC aborted by CAN", "\x1b]9;hi\x18x", "x"},
		{"OSC aborted by SUB", "\x1b]9;hi\x1ax", "x"},
		{"OSC aborted by ESC then new CSI", "\x1b]9;hi\x1b[2Jx", "\x1b[2Jx"},
		{"DCS BEL is content, ST terminates", "\x1bP$q\x07rest\x1b\\", ""},
		{"DCS aborted by CAN", "\x1bP$q\x18x", "x"},
		{"short unterminated OSC kept", "a\x1b]0;title", "a\x1b]0;title"},
		{"long unterminated OSC body filtered", "\x1b]0;" + longBody, "0;" + longBody},
		{"C0 inside kept CSI", "\x1b[1\nm", "\x1b[1\nm"},
		{"BEL inside kept CSI is stripped", "\x1b[1\x07m", "\x1b[1m"},
		{"C0 inside dropped CSI is executed", "\x1b[6\nn", "\n"},
		{"CAN aborts CSI", "\x1b[6\x18x", "x"},
		{"ESC aborts CSI and starts new", "\x1b[6\x1b[2J", "\x1b[2J"},
		{"malformed CSI resumes at offending byte", "\x1b[6\x80Z", "\x1b[6\x80Z"},
		{"DEL inside kept CSI is stripped", "\x1b[1\x7fm", "\x1b[1m"},
		{"DEL inside malformed CSI is stripped", "\x1b[6\x7f\x80Z", "\x1b[6\x80Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(filterReplay([]byte(tc.in))); got != tc.want {
				t.Errorf("filterReplay(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestModeTrackerSplitAcrossReads(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b[?10"))
	tr.feed([]byte("00;1006h"))
	tr.feed([]byte("\x1b[?2"))
	tr.feed([]byte("5l"))

	if !tr.state[1000] {
		t.Error("mode 1000 should be set")
	}
	if !tr.state[1006] {
		t.Error("mode 1006 should be set")
	}
	if tr.state[25] {
		t.Error("mode 25 should be reset")
	}

	want := "\x1b[?1000;1006h\x1b[?25l"
	if got := string(tr.prefix()); got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}
}

func TestModeTrackerByteByByte(t *testing.T) {
	tr := newModeTracker()
	for _, b := range []byte("\x1b[?1000;1006h\x1b[?25l") {
		tr.feed([]byte{b})
	}
	if !tr.state[1000] || !tr.state[1006] {
		t.Errorf("state = %v, want modes 1000 and 1006 set", tr.state)
	}
	if tr.state[25] {
		t.Error("mode 25 should be reset")
	}
}

func TestModeTrackerIgnoresUntrackedAndNonPrivateModes(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b[?12h"))        // mode 12 is not tracked
	tr.feed([]byte("\x1b[4h"))          // not a DEC private mode
	tr.feed([]byte("\x1b[?25;1049;9h")) // 25 and 1049 tracked, 9 not
	if len(tr.state) != 2 {
		t.Fatalf("state = %v, want exactly modes 25 and 1049", tr.state)
	}
	if !tr.state[25] || !tr.state[1049] {
		t.Errorf("state = %v, want modes 25 and 1049 set", tr.state)
	}
}

// TestModeTrackerESCEndsString checks that an ESC inside an OSC or DCS ends the
// string and starts a new sequence, as the DEC parser does.
func TestModeTrackerESCEndsString(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b]0;\x1b[?25l\x07"))
	if tr.state[25] {
		t.Errorf("state = %v, want mode 25 reset after the ESC-ended OSC", tr.state)
	}

	tr.feed([]byte("\x1bP1;2|\x1b[?1049h\x1b\\"))
	if !tr.state[1049] {
		t.Errorf("state = %v, want mode 1049 set after the ESC-ended DCS", tr.state)
	}

	// The same, split across reads.
	tr.feed([]byte("\x1b]0;\x1b[?2"))
	tr.feed([]byte("5l\x07"))
	if tr.state[25] {
		t.Errorf("state = %v, want mode 25 reset after a split OSC", tr.state)
	}
}

func TestModeTrackerLastChangeWins(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b[?25l\x1b[?25h"))
	if !tr.state[25] {
		t.Error("mode 25 should be set after set follows reset")
	}
	if got, want := string(tr.prefix()), "\x1b[?25h"; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}

	tr.feed([]byte("\x1b[?1049h\x1b[?1049l"))
	if tr.state[1049] {
		t.Error("mode 1049 should be reset after reset follows set")
	}
	if got, want := string(tr.prefix()), "\x1b[?25h\x1b[?1049l"; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}
}

func TestModeTrackerPrefixOrder(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b[?1049h\x1b[?25l\x1b[?7l\x1b[?2004h\x1b[?1000h\x1b[?1000l"))

	want := "\x1b[?1049;2004h\x1b[?7;25;1000l"
	if got := string(tr.prefix()); got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}
}

func TestModeTrackerWaitsForCompleteSequence(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b[?25"))
	if _, ok := tr.state[25]; ok {
		t.Error("an incomplete sequence must not change state")
	}
	tr.feed([]byte("l"))
	if tr.state[25] {
		t.Error("mode 25 should be reset")
	}
}

func TestModeTrackerHandlesMalformedInput(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b[\x01\x1b[?25h"))
	if !tr.state[25] {
		t.Error("a malformed sequence should be skipped and the next one parsed")
	}
}

func TestModeTrackerEmptyPrefix(t *testing.T) {
	tr := newModeTracker()
	if got := tr.prefix(); got != nil {
		t.Errorf("prefix = %q, want nil before any mode is seen", got)
	}
}

func TestModeTrackerKittyKeyboard(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b[>1u")) // push 0, set flags 1
	if got, want := string(tr.prefix()), "\x1b[>1u"; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}

	tr.feed([]byte("\x1b[=2;2u")) // add 2
	if got, want := string(tr.prefix()), "\x1b[>3u"; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}

	tr.feed([]byte("\x1b[<1u")) // pop the saved 0
	if got, want := string(tr.prefix()), "\x1b[=0;1u"; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}

	tr.feed([]byte("\x1b[=1;3u")) // remove 1 from 0: still 0
	if got, want := string(tr.prefix()), "\x1b[=0;1u"; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}
}

func TestModeTrackerKittyStackLimit(t *testing.T) {
	tr := newModeTracker()
	for i := 0; i < 40; i++ {
		tr.feed([]byte("\x1b[>1u"))
	}
	if got := len(tr.kittyStack); got != kittyStackLimit {
		t.Errorf("kitty stack length = %d, want %d", got, kittyStackLimit)
	}
}

func TestModeTrackerModifyOtherKeysAndKeypad(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("\x1b[>4;2m"))
	if got, want := string(tr.prefix()), "\x1b[>4;2m"; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}

	tr.feed([]byte("\x1b="))
	if got, want := string(tr.prefix()), "\x1b[>4;2m\x1b="; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}

	tr.feed([]byte("\x1b>"))
	if got, want := string(tr.prefix()), "\x1b[>4;2m\x1b>"; got != want {
		t.Errorf("prefix = %q, want %q", got, want)
	}
}

func TestModeTrackerResetOnRISAndDECSTR(t *testing.T) {
	for _, reset := range []string{"\x1bc", "\x1b[!p"} {
		t.Run(reset, func(t *testing.T) {
			tr := newModeTracker()
			tr.feed([]byte("\x1b[?25l\x1b[>1u\x1b[>4;2m\x1b="))
			if len(tr.prefix()) == 0 {
				t.Fatal("prefix is empty before the reset")
			}
			tr.feed([]byte(reset))
			if got := tr.prefix(); got != nil {
				t.Errorf("prefix after reset = %q, want nil", got)
			}
		})
	}
}

func TestModeTrackerMalformedResumeAtOffendingByte(t *testing.T) {
	tr := newModeTracker()
	// 0x7f cannot belong to a CSI. The tracker must resume at it, not after,
	// so the following sequence is still seen.
	tr.feed([]byte("\x1b[?\x7f\x1b[?25h"))
	if !tr.state[25] {
		t.Errorf("state = %v, want mode 25 set after a malformed CSI", tr.state)
	}
}

func TestModeTrackerResumeOffsetAndPendingCap(t *testing.T) {
	tr := newModeTracker()
	tr.feed([]byte("x\x1b[?25"))
	if len(tr.pending) == 0 {
		t.Fatal("an incomplete sequence should be kept pending")
	}
	tr.feed([]byte("l"))
	if len(tr.pending) != 0 {
		t.Errorf("pending = %q, want empty after the sequence completed", tr.pending)
	}
	if tr.state[25] {
		t.Error("mode 25 should be reset")
	}

	// An incomplete sequence larger than the cap is truncated rather than held
	// without limit.
	big := append([]byte("\x1b]0;"), make([]byte, maxPendingSequence+1024)...)
	for i := len(big) - 1; i >= 6; i-- {
		big[i] = 'a'
	}
	tr.feed(big)
	if got := len(tr.pending); got > maxPendingSequence {
		t.Errorf("pending length = %d, want at most %d", got, maxPendingSequence)
	}
}

// TestReplayDoesNotRepeatTerminalQuery checks the end-to-end path: a harness
// asks for device attributes, the first view sees the query live, and a later
// view's replay omits it, so the new terminal has nothing to answer.
func TestReplayDoesNotRepeatTerminalQuery(t *testing.T) {
	spec := harnessSpec(t, "query", Size{Cols: 80, Rows: 24})
	// Start on attach so the query is live output for the first view rather
	// than replay output, which is already filtered.
	spec.StartOnAttach = true
	h := startHost(t, spec)

	first := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	first.out.waitFor(t, "ID "+spec.ID, testTimeout)
	first.out.waitFor(t, "\x1b[c", testTimeout)
	first.in.send(t, "first\n")
	first.out.waitFor(t, "GOT first", testTimeout)

	first.cancel()
	if res := first.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching Attach returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	second := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	second.out.waitFor(t, "GOT first", testTimeout)

	if strings.Contains(second.out.String(), "\x1b[c") {
		t.Fatalf("replay repeated the terminal query:\n%q", second.out.String())
	}

	// Nothing new should arrive until something is typed. If the query had
	// been answered, the harness would echo the answer as input.
	before := second.out.String()
	time.Sleep(200 * time.Millisecond)
	if after := second.out.String(); after != before {
		t.Fatalf("harness produced output without typed input: %q", after[len(before):])
	}

	second.in.send(t, "second\n")
	second.out.waitFor(t, "GOT second", testTimeout)
}

// TestReplayCarriesModePrefix checks that modes changed before a detach are
// re-applied on reattach even when the replay buffer has trimmed them away.
func TestReplayCarriesModePrefix(t *testing.T) {
	spec := harnessSpec(t, "modes", Size{Cols: 80, Rows: 24})
	spec.ReplayBytes = 8 // trim the mode sequences out of the replay
	spec.StartOnAttach = true
	h := startHost(t, spec)

	first := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	first.out.waitFor(t, "MODES", testTimeout)

	first.cancel()
	if res := first.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching Attach returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	wantPrefix := "\x1b[?1049h\x1b[?25l"
	second := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	second.out.waitFor(t, wantPrefix, testTimeout)

	if got := second.out.String(); !strings.HasPrefix(got, wantPrefix) {
		t.Errorf("replay starts with %q, want the mode prefix %q", got, wantPrefix)
	}
}

// TestReplayKittyPushPopBalanced checks the byte stream a reattached terminal
// sees when the harness pushed kitty keyboard flags before the detach: the
// replay must not repeat the push, the prefix must push once, and the harness's
// later pop must leave the terminal's stack balanced.
func TestReplayKittyPushPopBalanced(t *testing.T) {
	spec := harnessSpec(t, "kitty", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHost(t, spec)

	first := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	first.out.waitFor(t, "KITTY", testTimeout)

	first.cancel()
	if res := first.wait(t, testTimeout); !errors.Is(res.err, ErrDetached) {
		t.Fatalf("detaching Attach returned (%d, %v), want ErrDetached", res.code, res.err)
	}

	second := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	second.out.waitFor(t, "KITTY", testTimeout)
	second.in.send(t, "pop\n")
	second.out.waitFor(t, "POPPED", testTimeout)

	got := second.out.String()
	if n := strings.Count(got, "\x1b[>1u"); n != 1 {
		t.Errorf("output contains %d kitty pushes, want exactly one (the prefix): %q", n, got)
	}
	if n := strings.Count(got, "\x1b[<u"); n != 1 {
		t.Errorf("output contains %d kitty pops, want exactly one: %q", n, got)
	}
	push := strings.Index(got, "\x1b[>1u")
	pop := strings.Index(got, "\x1b[<u")
	if push < 0 || pop < 0 || push > pop {
		t.Errorf("push/pop order is wrong (push at %d, pop at %d): %q", push, pop, got)
	}

	modes := NewOutputModes()
	modes.Feed([]byte(got))
	if modes.KittyPushed() {
		t.Error("the terminal-side kitty stack is still non-empty after the harness pop")
	}
}

// TestOutputModesAltScreenAndKitty checks the reset decisions the client makes
// when a view leaves abnormally.
func TestOutputModesAltScreenAndKitty(t *testing.T) {
	modes := NewOutputModes()
	if got := modes.AltScreen(); got != 0 {
		t.Errorf("AltScreen before any output = %d, want 0", got)
	}
	if modes.KittyPushed() {
		t.Error("KittyPushed before any output is true")
	}

	modes.Feed([]byte("\x1b[?1049h\x1b[>1u"))
	if got := modes.AltScreen(); got != 1049 {
		t.Errorf("AltScreen = %d, want 1049", got)
	}
	if !modes.KittyPushed() {
		t.Error("KittyPushed after a push is false")
	}

	modes.Feed([]byte("\x1b[?1047h"))
	if got := modes.AltScreen(); got != 1047 {
		t.Errorf("AltScreen = %d, want the most recently set 1047", got)
	}
	modes.Feed([]byte("\x1b[?1049l"))
	if got := modes.AltScreen(); got != 1047 {
		t.Errorf("AltScreen = %d, want 1047 still set", got)
	}
	modes.Feed([]byte("\x1b[?1047l"))
	if got := modes.AltScreen(); got != 0 {
		t.Errorf("AltScreen = %d, want 0 after the last set mode was reset", got)
	}

	modes.Feed([]byte("\x1b[<u"))
	if modes.KittyPushed() {
		t.Error("KittyPushed after the pop is true")
	}
}
