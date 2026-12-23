package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

// checklistSetting identifies one row of the rerun checklist. The values are
// also keys into the set of marked settings returned by the checklist.
type checklistSetting string

const (
	settingHub      checklistSetting = "hub"
	settingPairing  checklistSetting = "pairing"
	settingClaude   checklistSetting = "claude"
	settingRouting  checklistSetting = "routing"
	settingAlias    checklistSetting = "alias"
	settingService  checklistSetting = "service"
	settingTerminal checklistSetting = "terminal"
)

// checklistRow is one setting in the current-setup list. Problem rows show a
// cross and start marked, because the user most likely wants to fix them.
type checklistRow struct {
	ID      checklistSetting
	Label   string
	Value   string
	Problem bool
	Marked  bool
}

// checklistResult is how the checklist ended.
type checklistResult int

const (
	checklistEditing checklistResult = iota
	checklistSubmitted
	checklistAborted
)

// checklistKey is one decoded key press.
type checklistKey int

const (
	keyUnknown checklistKey = iota
	keyUp
	keyDown
	keyToggle
	keySubmit
	keyAbort
)

// checklistState is the pure checklist model: the rows, the cursor and the
// marked flags. Every transition returns a new state without touching the old
// one, so it can be tested without a terminal.
type checklistState struct {
	Rows   []checklistRow
	Cursor int
	Result checklistResult
}

// checklistSetupInfo describes the saved setup to show in the checklist. It
// is pure input so tests can render a checklist with fake paths.
type checklistSetupInfo struct {
	Hub            string
	HubProblem     bool
	Pairing        string
	PairingProblem bool
	ShowClaude     bool
	Claude         string
	ClaudeProblem  bool
	ShowRouting    bool
	Routing        string
	ShowAlias      bool
	Alias          string
	ShowService    bool
	Service        string
	ServiceProblem bool
	ShowTerminal   bool
	Terminal       string
	// FlagMarked holds rows whose value was set directly by a flag; those
	// rows start marked and are not asked about.
	FlagMarked map[checklistSetting]bool
}

// buildChecklistRows builds the applicable rows in table order.
func buildChecklistRows(info checklistSetupInfo) []checklistRow {
	marked := func(id checklistSetting) bool { return info.FlagMarked[id] }
	rows := []checklistRow{
		{ID: settingHub, Label: "Hub", Value: info.Hub, Problem: info.HubProblem, Marked: marked(settingHub)},
		{ID: settingPairing, Label: "Pairing", Value: info.Pairing, Problem: info.PairingProblem, Marked: marked(settingPairing)},
	}
	if info.ShowClaude {
		rows = append(rows, checklistRow{ID: settingClaude, Label: "Claude Code", Value: info.Claude, Problem: info.ClaudeProblem, Marked: marked(settingClaude)})
	}
	if info.ShowRouting {
		rows = append(rows, checklistRow{ID: settingRouting, Label: "Routing", Value: info.Routing, Marked: marked(settingRouting)})
	}
	if info.ShowAlias {
		rows = append(rows, checklistRow{ID: settingAlias, Label: "claude alias", Value: info.Alias, Marked: marked(settingAlias)})
	}
	if info.ShowService {
		rows = append(rows, checklistRow{ID: settingService, Label: "Service", Value: info.Service, Problem: info.ServiceProblem, Marked: marked(settingService)})
	}
	if info.ShowTerminal {
		rows = append(rows, checklistRow{ID: settingTerminal, Label: "Browser terminal access from the hub", Value: info.Terminal, Marked: marked(settingTerminal)})
	}
	return rows
}

// newSetupChecklist creates the initial editing state. Problem rows start
// marked.
func newSetupChecklist(rows []checklistRow) checklistState {
	cloned := append([]checklistRow(nil), rows...)
	for i := range cloned {
		if cloned[i].Problem {
			cloned[i].Marked = true
		}
	}
	return checklistState{Rows: cloned}
}

// WithKey returns the state after one key press. It never mutates the
// receiver. Unknown keys leave the state unchanged.
func (s checklistState) WithKey(key checklistKey) checklistState {
	if s.Result != checklistEditing || key == keyUnknown {
		return s
	}
	next := s
	next.Rows = append([]checklistRow(nil), s.Rows...)
	switch key {
	case keyUp:
		if len(next.Rows) > 0 {
			next.Cursor = (next.Cursor - 1 + len(next.Rows)) % len(next.Rows)
		}
	case keyDown:
		if len(next.Rows) > 0 {
			next.Cursor = (next.Cursor + 1) % len(next.Rows)
		}
	case keyToggle:
		if next.Cursor >= 0 && next.Cursor < len(next.Rows) {
			next.Rows[next.Cursor].Marked = !next.Rows[next.Cursor].Marked
		}
	case keySubmit:
		next.Result = checklistSubmitted
	case keyAbort:
		next.Result = checklistAborted
	}
	return next
}

// Marked returns the marked settings in table order.
func (s checklistState) Marked() []checklistSetting {
	var marked []checklistSetting
	for _, row := range s.Rows {
		if row.Marked {
			marked = append(marked, row.ID)
		}
	}
	return marked
}

// checklistLabel pads short labels to the table column and separates longer
// labels from the value with one space.
func checklistLabel(label string) string {
	if len(label) >= 15 {
		return label + " "
	}
	return fmt.Sprintf("%-15s", label)
}

// Render returns the checklist as plain lines, with no ANSI escapes, so the
// renderer can be golden-tested and the terminal layer can redraw it in place.
func (s checklistState) Render() []string {
	lines := []string{
		"Current setup — space to mark for change, Enter to continue",
		"",
	}
	for i, row := range s.Rows {
		marker := "  "
		if i == s.Cursor {
			marker = "> "
		}
		tick := " "
		if row.Marked {
			tick = "x"
		}
		value := row.Value
		if row.Problem {
			value = "✗ " + value
		}
		lines = append(lines, fmt.Sprintf("%s[%s] %s%s", marker, tick, checklistLabel(row.Label), value))
	}
	lines = append(lines, "", "  ↑/↓ move   space mark   Enter continue   q quit")
	return lines
}

// renderNumberedChecklist returns the plain numbered table used when there is
// no terminal.
func renderNumberedChecklist(rows []checklistRow) []string {
	lines := []string{"Current setup", ""}
	for i, row := range rows {
		value := row.Value
		if row.Problem {
			value = "✗ " + value
		}
		lines = append(lines, fmt.Sprintf("  %d. %s%s", i+1, checklistLabel(row.Label), value))
	}
	lines = append(lines, "")
	return lines
}

// parseChecklistNumbers parses the answer to the no-terminal prompt. An empty
// line keeps everything. Numbers may be separated by spaces or commas.
func parseChecklistNumbers(line string, count int) ([]int, error) {
	if strings.TrimSpace(line) == "" {
		return nil, nil
	}
	fields := strings.FieldsFunc(line, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
	var indices []int
	seen := make(map[int]bool, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		n, err := strconv.Atoi(field)
		if err != nil || n < 1 || n > count {
			if count == 0 {
				return nil, fmt.Errorf("%q is not a row number: there are no rows", field)
			}
			return nil, fmt.Errorf("%q is not a row number (1-%d)", field, count)
		}
		if seen[n-1] {
			continue
		}
		seen[n-1] = true
		indices = append(indices, n-1)
	}
	return indices, nil
}

// rawTerminal enters and leaves raw terminal mode. The restore function must
// run on every exit path, including panics.
type rawTerminal interface {
	makeRaw() (restore func(), err error)
}

// termRawMode enters raw mode on the terminal behind in. For tests and other
// non-terminal readers it is a no-op.
type termRawMode struct {
	in io.Reader
}

func (t termRawMode) makeRaw() (func(), error) {
	f, ok := t.in.(*os.File)
	if !ok {
		return func() {}, nil
	}
	fd := int(f.Fd()) // #nosec G115 -- file descriptors fit in int.
	if !term.IsTerminal(fd) {
		return func() {}, nil
	}
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	return func() { _ = term.Restore(fd, state) }, nil
}

// withRawMode runs fn in raw mode and restores the terminal afterwards. The
// defer runs on normal return and while unwinding a panic.
func withRawMode(t rawTerminal, fn func() error) (err error) {
	restore, err := t.makeRaw()
	if err != nil {
		return err
	}
	if restore != nil {
		defer restore()
	}
	return fn()
}

// readChecklistKey decodes one key press from r. Escape sequences are parsed
// with a short timeout so a lone Esc aborts instead of waiting forever.
func readChecklistKey(r *bufio.Reader) (checklistKey, error) {
	b, err := r.ReadByte()
	if err != nil {
		return keyAbort, err
	}
	switch b {
	case ' ':
		return keyToggle, nil
	case '\r', '\n':
		return keySubmit, nil
	case 'k', 'K':
		return keyUp, nil
	case 'j', 'J':
		return keyDown, nil
	case 'q':
		return keyAbort, nil
	case 3: // Ctrl+C
		return keyAbort, nil
	case 0x1b:
		return readEscapeKey(r), nil
	default:
		return keyUnknown, nil
	}
}

const checklistEscapeTimeout = 50 * time.Millisecond

func readEscapeKey(r *bufio.Reader) checklistKey {
	second, ok := readChecklistByteTimeout(r)
	if !ok {
		return keyAbort
	}
	if second != '[' && second != 'O' {
		return keyAbort
	}
	for i := 0; i < 8; i++ {
		third, ok := readChecklistByteTimeout(r)
		if !ok {
			return keyUnknown
		}
		if second == 'O' {
			switch third {
			case 'A':
				return keyUp
			case 'B':
				return keyDown
			}
			return keyUnknown
		}
		switch third {
		case 'A':
			return keyUp
		case 'B':
			return keyDown
		}
		if (third >= 'A' && third <= 'Z') || (third >= 'a' && third <= 'z') || third == '~' {
			return keyUnknown
		}
	}
	return keyUnknown
}

func readChecklistByteTimeout(r *bufio.Reader) (byte, bool) {
	if r.Buffered() > 0 {
		b, err := r.ReadByte()
		if err != nil {
			return 0, false
		}
		return b, true
	}
	ch := make(chan byte, 1)
	go func() {
		b, err := r.ReadByte()
		if err != nil {
			close(ch)
			return
		}
		ch <- b
	}()
	timer := time.NewTimer(checklistEscapeTimeout)
	defer timer.Stop()
	select {
	case b, ok := <-ch:
		return b, ok
	case <-timer.C:
		return 0, false
	}
}

func drawChecklistFrame(out io.Writer, lines []string, first bool) {
	if !first {
		_, _ = fmt.Fprintf(out, "\x1b[%dA", len(lines))
	}
	for _, line := range lines {
		if first {
			_, _ = fmt.Fprintf(out, "%s\r\n", line)
			continue
		}
		_, _ = fmt.Fprintf(out, "\r\x1b[2K%s\r\n", line)
	}
}

// runSetupChecklist shows the checklist with raw mode enabled only while the
// UI is running and returns the final state. The terminal is always restored
// before this returns or panics.
func runSetupChecklist(deps initClientDeps, p *prompter, model checklistState) (checklistState, error) {
	raw := deps.RawMode
	if raw == nil {
		raw = termRawMode{in: deps.In}
	}
	final := model
	err := withRawMode(raw, func() error {
		current := model
		drawChecklistFrame(deps.Out, current.Render(), true)
		for current.Result == checklistEditing {
			key, readErr := readChecklistKey(p.in)
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					current = current.WithKey(keyAbort)
					break
				}
				return readErr
			}
			if key == keyUnknown {
				continue
			}
			next := current.WithKey(key)
			if next.Result == checklistEditing {
				drawChecklistFrame(deps.Out, next.Render(), false)
			}
			current = next
		}
		final = current
		return nil
	})
	return final, err
}
