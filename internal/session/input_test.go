package session

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIsReportFrame(t *testing.T) {
	reports := []struct {
		name string
		in   string
	}{
		{"CPR", "\x1b[12;40R"},
		{"CPR question", "\x1b[?12;40R"},
		{"DECXCPR with page", "\x1b[?12;40;1R"},
		{"CPR row two", "\x1b[2;3R"},
		{"CPR column nine is not F3", "\x1b[1;9R"},
		{"DA1 reply", "\x1b[?1;2c"},
		{"DA2 reply", "\x1b[>1;2c"},
		{"DA3 reply", "\x1b[=1c"},
		{"DSR ready", "\x1b[0n"},
		{"DSR printer", "\x1b[3n"},
		{"private DSR one parameter", "\x1b[?13n"},
		{"private DSR colour scheme", "\x1b[?997;1n"},
		{"DECRPM", "\x1b[?25;1$y"},
		{"DECRPM no question", "\x1b[25;1$y"},
		{"kitty keyboard flags", "\x1b[?1u"},
		{"XTSMGRAPHICS", "\x1b[?1;2;3S"},
		{"XTSMGRAPHICS two parameters", "\x1b[?1;2S"},
		{"window state", "\x1b[1t"},
		{"window iconified", "\x1b[2t"},
		{"window position", "\x1b[3;10;20t"},
		{"window pixels", "\x1b[4;480;640t"},
		{"window screen pixels", "\x1b[5;480;640t"},
		{"window cell pixels", "\x1b[6;16;8t"},
		{"window chars", "\x1b[8;24;80t"},
		{"window screen chars", "\x1b[9;24;80t"},
		{"in-band resize", "\x1b[48;24;80t"},
		{"in-band resize pixels", "\x1b[48;24;80;480;640t"},
		{"modifyOtherKeys", "\x1b[>4;2m"},
		{"OSC reply BEL", "\x1b]10;rgb:ffff/ffff/ffff\x07"},
		{"OSC reply ST", "\x1b]4;1;rgb:0000/0000/0000\x1b\\"},
		{"DCS XTVERSION", "\x1bP>|XTerm(123)\x1b\\"},
		{"DCS XTGETTCAP", "\x1bP+q544e\x1b\\"},
		{"APC kitty graphics", "\x1b_Gi=1;OK\x1b\\"},
		{"focus in", "\x1b[I"},
		{"focus out", "\x1b[O"},
		{"SGR motion no button", "\x1b[<35;10;20M"},
		{"SGR motion with modifiers", "\x1b[<51;10;20M"},
		{"X10 motion", "\x1b[M\x43\x2a\x2b"},
		{"1015 motion", "\x1b[67;10;20M"},
		{"two reports", "\x1b[12;40R\x1b[?1;2c"},
		{"several reports", "\x1b[12;40R\x1b[?1;2c\x1b[I\x1b]10;rgb:ffff/ffff/ffff\x07"},
	}
	for _, tc := range reports {
		t.Run(tc.name, func(t *testing.T) {
			if !isReportFrame([]byte(tc.in), mouseX10) {
				t.Errorf("isReportFrame(%q) = false, want true", tc.in)
			}
		})
	}

	inputs := []struct {
		name string
		in   string
	}{
		{"plain text", "hello"},
		{"single byte", "a"},
		{"lone ESC", "\x1b"},
		{"incomplete CSI", "\x1b["},
		{"incomplete CPR", "\x1b[12;"},
		{"split CPR first half", "\x1b[12;40"},
		{"split CPR second half", "R"},
		{"split private DSR first half", "\x1b[?997;"},
		{"split private DSR second half", "1n"},
		{"split in-band resize first half", "\x1b[48;24;80;"},
		{"split in-band resize second half", "480;640t"},
		{"report then keystroke", "\x1b[12;40Ra"},
		{"report then lone ESC", "\x1b[12;40R\x1b"},
		{"report then request", "\x1b[12;40R\x1b[6n"},
		{"CPR request", "\x1b[6n"},
		{"DSR request", "\x1b[5n"},
		{"CPR three parameters", "\x1b[1;2;3R"},
		{"CPR one parameter", "\x1b[1R"},
		{"CPR with intermediate", "\x1b[1;2 R"},
		{"modified F3", "\x1b[1;2R"},
		{"in-band resize two parameters", "\x1b[48;24t"},
		{"in-band resize four parameters", "\x1b[48;24;80;1t"},
		{"DA reply with intermediate", "\x1b[?1$c"},
		{"DA request", "\x1b[c"},
		{"DA2 request", "\x1b[>c"},
		{"private DSR no parameters", "\x1b[?n"},
		{"kitty flags two parameters", "\x1b[?1;2u"},
		{"window request", "\x1b[11t"},
		{"XTQMODKEYS request", "\x1b[?4m"},
		{"modifyOtherKeys without value", "\x1b[>4m"},
		{"focus with parameter", "\x1b[?1I"},
		{"SGR press", "\x1b[<0;10;20M"},
		{"SGR release", "\x1b[<0;10;20m"},
		{"SGR wheel", "\x1b[<64;10;20M"},
		{"SGR motion with button held", "\x1b[<33;10;20M"},
		{"SGR button 11 drag", "\x1b[<99;10;20M"},
		{"X10 press", "\x1b[M\x20\x2a\x2b"},
		{"X10 release", "\x1b[M\x23\x2a\x2b"},
		{"1015 press", "\x1b[32;10;20M"},
		{"1015 release", "\x1b[35;10;20M"},
		{"APC non-kitty", "\x1b_something\x1b\\"},
		{"incomplete OSC", "\x1b]10;rgb:ffff/ffff"},
		{"incomplete DCS", "\x1bP>|XTerm"},
		{"OSC aborted by ESC", "\x1b]0;title\x1b[12;40R"},
		{"BEL alone", "\x07"},
		{"CSI with BEL", "\x1b[1\x07R"},
		{"CSI with DEL", "\x1b[1\x7fR"},
	}
	for _, tc := range inputs {
		t.Run(tc.name, func(t *testing.T) {
			if isReportFrame([]byte(tc.in), mouseX10) {
				t.Errorf("isReportFrame(%q) = true, want false", tc.in)
			}
		})
	}
}

// TestModifiedF3IsInput pins the legacy modified F3 trade-off: CSI 1 ; m R with
// m in 2..8 is a key, so a genuine CPR at row 1 with column 2..8 is treated as
// input. The alternative would make F3 (a user keystroke) unable to activate a
// view.
func TestModifiedF3IsInput(t *testing.T) {
	for m := 2; m <= 8; m++ {
		seq := []byte("\x1b[1;" + strconv.Itoa(m) + "R")
		if isReportFrame(seq, mouseX10) {
			t.Errorf("isReportFrame(%q) = true, want input (legacy modified F3)", seq)
		}
	}
	if !isReportFrame([]byte("\x1b[1;1R"), mouseX10) {
		t.Error("CSI 1;1R = false, want a report (column 1 is not a modified F3)")
	}
}

// TestSplitReportIsInput pins that a terminal report split across input frames
// is not reassembled: each fragment is treated as user input. Reassembling would
// delay every keystroke, and terminals write a report in one piece.
func TestSplitReportIsInput(t *testing.T) {
	halves := [][2]string{
		{"\x1b[12;40", "R"},
		{"\x1b[?997;", "1n"},
		{"\x1b[48;24;80;", "480;640t"},
		{"\x1b[?1;2", "S"},
		{"\x1b[<35;10;", "20M"},
	}
	for _, h := range halves {
		if isReportFrame([]byte(h[0]), mouseSGR) {
			t.Errorf("first half %q = report, want input", h[0])
		}
		if isReportFrame([]byte(h[1]), mouseSGR) {
			t.Errorf("second half %q = report, want input", h[1])
		}
	}
}

func TestIsReportFrameMouseEncodings(t *testing.T) {
	x10 := "\x1b[M\x43\x2a\x2b" // Cb = 67 -> button 35 (motion, no button)
	if !isReportFrame([]byte(x10), mouseX10) {
		t.Errorf("X10 motion report was not recognised in X10 mode")
	}
	if !isReportFrame([]byte(x10), mouseUTF8) {
		t.Errorf("single-byte 1005 motion report was not recognised")
	}

	utf8 := "\x1b[M\x43\xc2\x84\x34" // coordinates 132 and 52, UTF-8 encoded
	if !isReportFrame([]byte(utf8), mouseUTF8) {
		t.Errorf("multi-byte 1005 motion report was not recognised")
	}
	if isReportFrame([]byte(utf8), mouseX10) {
		t.Errorf("a 1005 report with a trailing byte was treated as a report in X10 mode")
	}

	for _, mouse := range []mouseEncoding{mouseX10, mouseUTF8, mouseSGR, mouseURXVT} {
		if !isReportFrame([]byte("\x1b[<35;10;20M"), mouse) {
			t.Errorf("SGR motion report was not recognised in mode %d", mouse)
		}
		if !isReportFrame([]byte("\x1b[67;10;20M"), mouse) {
			t.Errorf("1015 motion report was not recognised in mode %d", mouse)
		}
		// Button 11 drag carries the wheel bits (64/128) with the motion bit;
		// it is input, not hover motion.
		if isReportFrame([]byte("\x1b[<99;10;20M"), mouse) {
			t.Errorf("SGR button 11 drag was treated as a report in mode %d", mouse)
		}
		if isReportFrame([]byte("\x1b[131;10;20M"), mouse) {
			t.Errorf("1015 button 11 drag was treated as a report in mode %d", mouse)
		}
		if isReportFrame([]byte("\x1b[M\x83\x2a\x2b"), mouse) {
			t.Errorf("X10 button 11 drag was treated as a report in mode %d", mouse)
		}
	}
}

func TestLastFocusReport(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		want  byte
		found bool
	}{
		{"focus in", "\x1b[I", 'I', true},
		{"focus out", "\x1b[O", 'O', true},
		{"last wins", "\x1b[O\x1b[I", 'I', true},
		{"among reports", "\x1b[12;40R\x1b[O\x1b[?1;2c", 'O', true},
		{"with parameters", "\x1b[?1I", 0, false},
		{"with intermediate", "\x1b[ I", 0, false},
		{"none", "\x1b[12;40R", 0, false},
		{"split", "\x1b[", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, found := lastFocusReport([]byte(tc.in))
			if got != tc.want || found != tc.found {
				t.Errorf("lastFocusReport(%q) = (%q, %v), want (%q, %v)", tc.in, got, found, tc.want, tc.found)
			}
		})
	}
}

func TestModeTrackerMouseEncoding(t *testing.T) {
	tr := newModeTracker()
	if got := tr.mouseEncoding(); got != mouseX10 {
		t.Errorf("mouseEncoding = %d, want X10", got)
	}
	tr.feed([]byte("\x1b[?1005h"))
	if got := tr.mouseEncoding(); got != mouseUTF8 {
		t.Errorf("mouseEncoding = %d, want 1005", got)
	}
	tr.feed([]byte("\x1b[?1006h"))
	if got := tr.mouseEncoding(); got != mouseSGR {
		t.Errorf("mouseEncoding = %d, want SGR", got)
	}
	tr.feed([]byte("\x1b[?1015h"))
	if got := tr.mouseEncoding(); got != mouseURXVT {
		t.Errorf("mouseEncoding = %d, want 1015", got)
	}
	tr.feed([]byte("\x1b[?1015l"))
	if got := tr.mouseEncoding(); got != mouseSGR {
		t.Errorf("mouseEncoding = %d, want SGR after 1015 was reset", got)
	}
	tr.feed([]byte("\x1b[?1006l"))
	if got := tr.mouseEncoding(); got != mouseUTF8 {
		t.Errorf("mouseEncoding = %d, want 1005 after SGR was reset", got)
	}
	tr.feed([]byte("\x1b[?1005l"))
	if got := tr.mouseEncoding(); got != mouseX10 {
		t.Errorf("mouseEncoding = %d, want X10 after all mouse modes were reset", got)
	}
}

// queryResponder is a test terminal: it records output and answers each cursor
// position and device attributes query it sees, like a real terminal.
type queryResponder struct {
	sink *syncBuffer
	in   *inputPipe
	cpr  string
	da   string

	mu      sync.Mutex
	buf     []byte
	stopped bool
}

func (r *queryResponder) Write(p []byte) (int, error) {
	_, _ = r.sink.Write(p)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return len(p), nil
	}
	r.buf = append(r.buf, p...)
	for {
		iCPR := bytes.Index(r.buf, []byte("\x1b[6n"))
		iDA := bytes.Index(r.buf, []byte("\x1b[c"))
		switch {
		case iCPR < 0 && iDA < 0:
			// Keep a possible partial query for the next write.
			if len(r.buf) > 3 {
				r.buf = r.buf[len(r.buf)-3:]
			}
			return len(p), nil
		case iCPR >= 0 && (iDA < 0 || iCPR < iDA):
			r.send(r.cpr)
			r.buf = r.buf[iCPR+len("\x1b[6n"):]
		default:
			r.send(r.da)
			r.buf = r.buf[iDA+len("\x1b[c"):]
		}
	}
}

// send is called with r.mu held.
func (r *queryResponder) send(s string) {
	if r.stopped {
		return
	}
	select {
	case r.in.ch <- []byte(s):
	default:
	}
}

func (r *queryResponder) stop() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
}

type queryView struct {
	in     *inputPipe
	resp   *queryResponder
	cancel context.CancelFunc
	done   chan attachResult
}

func startQueryView(t *testing.T, sockPath string, size Size, cpr, da string) *queryView {
	t.Helper()

	in := newInputPipe()
	resp := &queryResponder{sink: newSyncBuffer(), in: in, cpr: cpr, da: da}
	ctx, cancel := context.WithCancel(context.Background())
	v := &queryView{in: in, resp: resp, cancel: cancel, done: make(chan attachResult, 1)}
	go func() {
		code, err := Attach(ctx, sockPath, in, resp, size, nil)
		v.done <- attachResult{code: code, err: err}
	}()
	t.Cleanup(func() {
		cancel()
		resp.stop()
		in.close()
		select {
		case <-v.done:
		case <-time.After(testTimeout):
			t.Errorf("query view did not detach")
		}
	})
	return v
}

type winchStat struct {
	winches int
	aCPR    int
	aDA     int
	bCPR    int
	bDA     int
}

func parseStat(output string) (winchStat, bool) {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		fields := strings.Fields(strings.TrimSpace(lines[i]))
		if len(fields) != 6 || fields[0] != "STAT" {
			continue
		}
		values := make([]int, 5)
		ok := true
		for j := 1; j < 6; j++ {
			n, err := strconv.Atoi(fields[j])
			if err != nil {
				ok = false
				break
			}
			values[j-1] = n
		}
		if !ok {
			continue
		}
		return winchStat{
			winches: values[0],
			aCPR:    values[1],
			aDA:     values[2],
			bCPR:    values[3],
			bDA:     values[4],
		}, true
	}
	return winchStat{}, false
}

func (v *queryView) waitStat(t *testing.T, pred func(winchStat) bool) winchStat {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		if st, ok := parseStat(v.resp.sink.String()); ok && pred(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for STAT; output:\n%s", v.resp.sink.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestNonActiveViewReportsAreDropped is the two-terminal reproduction: two
// views of different sizes answer the harness's cursor-position and device
// attribute queries automatically. Only the active view's answers may reach the
// harness, and the answers must not cause an endless resize/query loop.
func TestNonActiveViewReportsAreDropped(t *testing.T) {
	spec := harnessSpec(t, "winch", Size{Cols: 100, Rows: 30})
	spec.StartOnAttach = true
	h := startHostIn(t, shortRuntimeDir(t), spec)

	a := startQueryView(t, h.sockPath, Size{Cols: 100, Rows: 30}, "\x1b[10;10R", "\x1b[?1;2c")
	a.resp.sink.waitFor(t, "READY", testTimeout)
	a.waitStat(t, func(st winchStat) bool { return st.aDA >= 1 })

	b := startQueryView(t, h.sockPath, Size{Cols: 80, Rows: 24}, "\x1b[20;20R", "\x1b[>1;2c")
	b.resp.sink.waitFor(t, "READY", testTimeout)
	b.waitStat(t, func(st winchStat) bool { return st.bDA >= 1 && st.winches >= 1 })

	// Let the resize burst caused by the second attach settle, then check that
	// nothing keeps changing.
	time.Sleep(500 * time.Millisecond)
	first := b.waitStat(t, func(winchStat) bool { return true })
	time.Sleep(500 * time.Millisecond)
	second := b.waitStat(t, func(winchStat) bool { return true })

	if second.winches != first.winches {
		t.Errorf("SIGWINCH count grew from %d to %d with no user input", first.winches, second.winches)
	}
	if second.winches > 6 {
		t.Errorf("SIGWINCH count = %d, want a bounded number", second.winches)
	}
	if second.aDA != first.aDA {
		t.Errorf("non-active view's DA answers grew from %d to %d", first.aDA, second.aDA)
	}
	if second.aDA != 1 {
		t.Errorf("non-active view's DA answers = %d, want only the initial one", second.aDA)
	}
	if second.aCPR != 1 {
		t.Errorf("non-active view's CPR answers = %d, want only the initial one", second.aCPR)
	}
	if second.bDA < 1 {
		t.Errorf("active view's DA answers = %d, want at least one", second.bDA)
	}
	if second.bCPR < 1 {
		t.Errorf("active view's CPR answers = %d, want at least one", second.bCPR)
	}
}
