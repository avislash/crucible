package session

import (
	"bytes"
	"sort"
	"strconv"
)

const (
	escByte = 0x1b
	belByte = 0x07
	enqByte = 0x05
	canByte = 0x18
	subByte = 0x1a

	// maxPendingSequence bounds the live bytes the mode tracker holds while
	// waiting for an escape sequence to finish.
	maxPendingSequence = 64 << 10
	// maxUnterminatedString is the longest unterminated OSC/DCS/SOS/PM/APC
	// string kept as live output at the end of a snapshot. A longer one is
	// treated as aborted and its body is filtered normally.
	maxUnterminatedString = 64 << 10
	// kittyStackLimit bounds the saved kitty keyboard flag stack.
	kittyStackLimit = 16
)

// filterReplay returns a copy of a replay snapshot with terminal queries and
// side effects removed. Everything else, including UTF-8 and unknown escape
// sequences, is kept byte for byte.
//
// A string or sequence that is still incomplete at the very end of the
// snapshot is live output in progress and is kept when it is short enough;
// otherwise its introducer is treated as aborted and filtering continues.
func filterReplay(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); {
		b := data[i]
		if b == belByte || b == enqByte {
			// A bare BEL or ENQ is a side effect.
			i++
			continue
		}
		if b != escByte {
			out = append(out, b)
			i++
			continue
		}
		if i+1 >= len(data) {
			// An ESC at the very end may be the start of a live sequence.
			return append(out, data[i:]...)
		}
		switch data[i+1] {
		case '[':
			next, tail := filterCSI(data, i, &out)
			if tail {
				return out
			}
			i = next
		case ']':
			next, tail := filterString(data, i, &out, true)
			if tail {
				return out
			}
			i = next
		case 'P', 'X', '^', '_':
			next, tail := filterString(data, i, &out, false)
			if tail {
				return out
			}
			i = next
		case 'Z':
			// DECID: a terminal identity query.
			i += 2
		default:
			// Any other escape sequence: keep it. The next byte is ordinary
			// text for our purposes, so advancing one byte preserves it.
			out = append(out, escByte)
			i++
		}
	}
	return out
}

// filterCSI filters one CSI sequence starting at start (ESC [). It returns the
// index to resume at, or tail=true when the incomplete sequence ran to the end
// of the snapshot and was kept.
func filterCSI(data []byte, start int, out *[]byte) (next int, tail bool) {
	j := start + 2
	var ctrl []byte
	for j < len(data) {
		b := data[j]
		if b >= 0x40 && b <= 0x7e {
			if dropCSI(data[start:j+1], b) {
				// C0 controls inside the sequence were executed; keep them,
				// but a BEL is a side effect and is not re-emitted.
				*out = append(*out, ctrl...)
			} else {
				*out = appendCSIBytes(*out, data[start:j+1])
			}
			return j + 1, false
		}
		switch {
		case b == canByte || b == subByte:
			// CAN/SUB abort the sequence. Controls already executed remain.
			*out = append(*out, ctrl...)
			return j + 1, false
		case b == escByte:
			// ESC cancels the CSI and starts a new sequence, which the caller
			// filters next.
			*out = append(*out, ctrl...)
			return j, false
		case b == 0x7f:
			// DEL inside a CSI is stripped, not treated as malformed.
			j++
		case b >= 0x20 && b <= 0x3f:
			// Parameter and intermediate bytes.
			j++
		case b < 0x20:
			// C0 controls inside a CSI are executed without ending it.
			if b != belByte {
				ctrl = append(ctrl, b)
			}
			j++
		default:
			// Malformed: keep the prefix and resume scanning at the offending
			// byte.
			*out = appendCSIBytes(*out, data[start:j])
			return j, false
		}
	}
	// Incomplete CSI at the end of the snapshot: live output in progress.
	*out = appendCSIBytes(*out, data[start:])
	return len(data), true
}

// appendCSIBytes appends CSI bytes with DEL (0x7f) and BEL (0x07) removed:
// DEL is not a meaningful CSI byte, and a BEL is a side effect that must not be
// replayed.
func appendCSIBytes(out, p []byte) []byte {
	for _, b := range p {
		if b != 0x7f && b != belByte {
			out = append(out, b)
		}
	}
	return out
}

type stringTerm int

const (
	termEnd stringTerm = iota
	termBEL
	termST
	termCAN
	termSUB
	termESC
)

// scanString finds the end of an OSC, DCS, SOS, PM or APC string whose body
// starts at start. OSC ends at BEL, and every string ends at ST (ESC \), CAN,
// SUB, or at an ESC that starts a new sequence. It returns the index just past
// the terminator, or the index of the ESC that aborted the string.
func scanString(data []byte, start int, belTerminates bool) (int, stringTerm) {
	for i := start; i < len(data); i++ {
		b := data[i]
		if belTerminates && b == belByte {
			return i + 1, termBEL
		}
		switch b {
		case canByte:
			return i + 1, termCAN
		case subByte:
			return i + 1, termSUB
		case escByte:
			if i+1 >= len(data) {
				return len(data), termEnd
			}
			if data[i+1] == '\\' {
				return i + 2, termST
			}
			return i, termESC
		}
	}
	return len(data), termEnd
}

// filterString filters one OSC/DCS/SOS/PM/APC string starting at start.
func filterString(data []byte, start int, out *[]byte, belTerminates bool) (next int, tail bool) {
	end, term := scanString(data, start+2, belTerminates)
	switch term {
	case termBEL, termST:
		seq := data[start:end]
		if !dropString(seq, data[start+1]) {
			*out = appendKeptString(*out, seq, data[start+1] != ']')
		}
		return end, false
	case termCAN, termSUB:
		// Aborted: the string and the CAN/SUB are dropped.
		return end, false
	case termESC:
		// The ESC starts a new sequence; drop the aborted string and let the
		// caller filter that ESC.
		return end, false
	default: // termEnd
		if len(data)-start < maxUnterminatedString {
			// Short live output in progress: keep it.
			*out = append(*out, data[start:]...)
			return len(data), true
		}
		// Too long to be live output: treat the introducer as aborted and
		// continue filtering after it. Never return the rest unfiltered.
		return start + 2, false
	}
}

// appendKeptString appends a kept string, dropping BEL bytes from strings where
// BEL is content rather than a terminator.
func appendKeptString(out []byte, seq []byte, stripBEL bool) []byte {
	if !stripBEL {
		return append(out, seq...)
	}
	for _, c := range seq {
		if c != belByte {
			out = append(out, c)
		}
	}
	return out
}

// dropString reports whether a complete string is a query or side effect.
func dropString(seq []byte, introducer byte) bool {
	switch introducer {
	case ']':
		return dropOSC(seq)
	case 'P':
		return dropDCS(seq)
	case '_':
		return dropAPC(seq)
	}
	return false
}

// csiInfo is the part of a CSI sequence the filter and tracker care about.
type csiInfo struct {
	priv            byte
	params          []int
	hasDollar       bool
	hasBang         bool
	hasStar         bool
	hasHash         bool
	hasIntermediate bool
}

// parseCSIBody splits the body of a CSI sequence (the bytes between ESC [ and
// the final byte) into its private marker, parameters and intermediates.
func parseCSIBody(body []byte) csiInfo {
	var info csiInfo
	if len(body) > 0 {
		switch body[0] {
		case '<', '=', '>', '?':
			info.priv = body[0]
			body = body[1:]
		}
	}

	var raw []byte
	for _, b := range body {
		switch {
		case b >= 0x30 && b <= 0x3f:
			raw = append(raw, b)
		case b >= 0x20 && b <= 0x2f:
			info.hasIntermediate = true
			switch b {
			case '$':
				info.hasDollar = true
			case '!':
				info.hasBang = true
			case '*':
				info.hasStar = true
			case '#':
				info.hasHash = true
			}
		}
	}
	info.params = parseParams(raw)
	return info
}

// parseCSI splits seq (ESC [ body final) into its parts.
func parseCSI(seq []byte) csiInfo {
	return parseCSIBody(seq[2 : len(seq)-1])
}

// dropCSI reports whether a complete CSI sequence is a terminal query.
func dropCSI(seq []byte, final byte) bool {
	info := parseCSI(seq)
	switch final {
	case 'c': // device attributes
		return (info.priv == 0 || info.priv == '>' || info.priv == '=') &&
			(len(info.params) == 0 || (len(info.params) == 1 && info.params[0] == 0))
	case 'n': // device status and cursor position reports
		if info.priv == 0 && len(info.params) >= 1 &&
			(info.params[0] == 5 || info.params[0] == 6) {
			return true
		}
		return info.priv == '?' && len(info.params) >= 1
	case 'p': // DECRQM
		return info.hasDollar && (info.priv == 0 || info.priv == '?')
	case 'q': // XTVERSION
		return info.priv == '>' &&
			(len(info.params) == 0 || (len(info.params) == 1 && info.params[0] == 0))
	case 'u': // kitty keyboard query, DECRQSS-ish CSI Ps $ u
		if info.hasDollar && info.priv == 0 {
			return true
		}
		// Kitty keyboard mode changes are carried by the attach prefix, so
		// replaying them would apply the flags twice and unbalance the stack.
		switch info.priv {
		case '>', '<', '=':
			return true
		}
		return info.priv == '?' && len(info.params) == 0
	case 't': // window reports: first parameter is a report code
		return info.priv == 0 && len(info.params) >= 1 && windowReport(info.params[0])
	case 'x': // DECREQTPARM: only the bare form, not DECFRA/DECSACE
		return info.priv == 0 && !info.hasIntermediate
	case 'S': // XTSMGRAPHICS: every private query
		return info.priv == '?'
	case 'm': // XTQMODKEYS query
		return info.priv == '?'
	case 'w': // CSI Ps $ w
		return info.hasDollar && info.priv == 0
	case 'y': // DECRQCRA (CSI ... * y)
		return info.hasStar
	case 'R': // CSI # R
		return info.hasHash
	}
	return false
}

func windowReport(ps int) bool {
	switch ps {
	case 11, 13, 14, 15, 16, 18, 19, 20, 21:
		return true
	}
	return false
}

// parseParams parses CSI parameter bytes. An empty parameter is 0. A byte that
// is not a digit or semicolon makes the whole parameter list unusable, so nil
// is returned and no drop rule can match.
func parseParams(raw []byte) []int {
	if len(raw) == 0 {
		return nil
	}
	params := make([]int, 0, 4)
	value := 0
	have := false
	for _, b := range raw {
		switch {
		case b >= '0' && b <= '9':
			value = value*10 + int(b-'0')
			have = true
		case b == ';':
			if !have {
				value = 0
			}
			params = append(params, value)
			value = 0
			have = false
		default:
			return nil
		}
	}
	if !have {
		value = 0
	}
	return append(params, value)
}

// stringBody returns the payload of an OSC or DCS sequence, without ESC, the
// introducer byte and the terminator.
func stringBody(seq []byte) []byte {
	end := len(seq)
	if end > 0 && seq[end-1] == belByte {
		end--
	} else if end >= 2 && seq[end-1] == '\\' && seq[end-2] == escByte {
		end -= 2
	}
	if end < 2 {
		return nil
	}
	return seq[2:end]
}

// dropOSC reports whether an OSC sequence is a side effect or a colour query.
func dropOSC(seq []byte) bool {
	content := stringBody(seq)
	code, ok := oscCode(content)
	if !ok {
		return false
	}
	switch code {
	case 9, 52, 99, 777, 1337, 5522: // notifications, clipboard, kitty, iTerm2, kitty
		return true
	}
	// Colour queries have a '?' field: OSC 4, 5, 10 through 19, and 21.
	if code == 4 || code == 5 || (code >= 10 && code <= 19) || code == 21 {
		return oscHasQueryField(content)
	}
	return false
}

// oscHasQueryField reports whether any semicolon-separated field after the OSC
// code is exactly "?".
func oscHasQueryField(content []byte) bool {
	fields := bytes.Split(content, []byte(";"))
	for _, field := range fields[1:] {
		if bytes.Equal(field, []byte("?")) {
			return true
		}
	}
	return false
}

// oscCode returns the numeric code of an OSC payload.
func oscCode(content []byte) (int, bool) {
	if len(content) == 0 {
		return 0, false
	}
	end := len(content)
	for i, b := range content {
		if b == ';' {
			end = i
			break
		}
	}
	if end == 0 {
		return 0, false
	}
	value := 0
	for _, b := range content[:end] {
		if b < '0' || b > '9' {
			return 0, false
		}
		value = value*10 + int(b-'0')
	}
	return value, true
}

// dropDCS reports whether a DCS sequence is DECRQSS or XTGETTCAP.
func dropDCS(seq []byte) bool {
	content := stringBody(seq)
	return len(content) >= 2 &&
		(content[0] == '$' || content[0] == '+') && content[1] == 'q'
}

// dropAPC reports whether an APC sequence is a kitty graphics command that
// would make the terminal answer or re-upload an image. Any kitty graphics APC
// is dropped unless it is quiet (q=1 or q=2).
func dropAPC(seq []byte) bool {
	content := stringBody(seq)
	if len(content) == 0 || content[0] != 'G' {
		return false
	}
	// The control data runs to the first ';'; keys are comma-separated.
	ctrl := content[1:]
	if i := bytes.IndexByte(ctrl, ';'); i >= 0 {
		ctrl = ctrl[:i]
	}
	for _, field := range bytes.Split(ctrl, []byte(",")) {
		switch string(field) {
		case "q=1", "q=2":
			return false
		}
	}
	return true
}

// modeTracker follows the terminal state that survives in a terminal across a
// detach. It parses the live output stream, so it also sees changes that the
// replay buffer has already trimmed away. Sequences may be split across reads.
type modeTracker struct {
	pending []byte
	pos     int
	state   map[int]bool

	kittyStack []int
	kittyFlags int
	kittySeen  bool

	modifyOtherKeys int
	mokSeen         bool

	keypad     bool
	keypadSeen bool

	// lastAlt is the alternate-screen mode (47, 1047 or 1049) most recently
	// set and not since reset.
	lastAlt int
}

func newModeTracker() *modeTracker {
	return &modeTracker{state: make(map[int]bool)}
}

// feed consumes live output and updates the tracked state.
func (m *modeTracker) feed(p []byte) {
	m.pending = append(m.pending, p...)
	m.consume()
}

// consume walks the pending bytes from the saved resume offset, applying
// complete sequences and keeping any incomplete tail for the next feed.
func (m *modeTracker) consume() {
	data := m.pending
	i := m.pos
scan:
	for i < len(data) {
		if data[i] != escByte {
			i++
			continue
		}
		if i+1 >= len(data) {
			break
		}
		switch data[i+1] {
		case '[':
			end, final, stop := scanCSI(data, i+2)
			switch stop {
			case csiComplete:
				m.observe(data[i+2:end], final)
				i = end + 1
			case csiAbortAfter:
				i = end + 1
			case csiAbortAt:
				// Resume at the offending byte, as the filter does.
				i = end
			default: // csiIncomplete
				break scan
			}
		case ']', 'P', 'X', '^', '_':
			end, term := scanString(data, i+2, data[i+1] == ']')
			if term == termEnd {
				break scan
			}
			// For an ESC terminator this resumes at the ESC and processes the
			// new sequence on the next iteration.
			i = end
		case 'c':
			m.reset()
			i += 2
		case '=':
			m.keypad = true
			m.keypadSeen = true
			i += 2
		case '>':
			m.keypad = false
			m.keypadSeen = true
			i += 2
		default:
			i++
		}
	}

	m.pos = i
	// Drop the consumed prefix so the next feed does not rescan it.
	if m.pos > 0 {
		m.pending = append(m.pending[:0], data[m.pos:]...)
		m.pos = 0
	}
	// Cap the pending buffer; a sequence longer than this is treated as
	// malformed rather than held without limit.
	if len(m.pending) > maxPendingSequence {
		m.pending = append([]byte(nil), m.pending[len(m.pending)-maxPendingSequence:]...)
		m.pos = 0
	}
}

type csiStop int

const (
	csiComplete csiStop = iota
	csiAbortAfter
	csiAbortAt
	csiIncomplete
)

// scanCSI finds the end of a CSI sequence whose body starts at start. C0
// controls are skipped (they are executed inside the CSI); CAN/SUB abort it and
// resume after them; ESC and an invalid byte abort it and resume at them.
func scanCSI(data []byte, start int) (end int, final byte, stop csiStop) {
	for i := start; i < len(data); i++ {
		b := data[i]
		if b >= 0x40 && b <= 0x7e {
			return i, b, csiComplete
		}
		switch {
		case b == canByte || b == subByte:
			return i, 0, csiAbortAfter
		case b == escByte:
			return i, 0, csiAbortAt
		case b >= 0x20 && b <= 0x3f:
			// Parameter and intermediate bytes.
			continue
		case b == 0x7f:
			// DEL inside a CSI is stripped.
			continue
		case b < 0x20:
			// Executed without ending the CSI.
			continue
		default:
			return i, 0, csiAbortAt
		}
	}
	return len(data), 0, csiIncomplete
}

// observe applies a complete CSI sequence to the tracked state.
func (m *modeTracker) observe(body []byte, final byte) {
	info := parseCSIBody(body)
	switch final {
	case 'h', 'l':
		if info.priv != '?' {
			return
		}
		set := final == 'h'
		for _, mode := range info.params {
			if trackedMode(mode) {
				m.state[mode] = set
			}
			switch mode {
			case 47, 1047, 1049:
				if set {
					m.lastAlt = mode
				} else if m.lastAlt == mode {
					m.lastAlt = 0
				}
			}
		}
	case 'u':
		switch info.priv {
		case '>':
			flags := 0
			if len(info.params) > 0 {
				flags = info.params[0]
			}
			m.pushKitty(flags)
		case '<':
			n := 1
			if len(info.params) > 0 {
				n = info.params[0]
			}
			m.popKitty(n)
		case '=':
			flags := 0
			if len(info.params) > 0 {
				flags = info.params[0]
			}
			mode := 1
			if len(info.params) > 1 {
				mode = info.params[1]
			}
			m.setKitty(flags, mode)
		}
	case 'm':
		// modifyOtherKeys: CSI > 4 ; v m
		if info.priv == '>' && len(info.params) >= 1 && info.params[0] == 4 {
			value := 0
			if len(info.params) > 1 {
				value = info.params[1]
			}
			m.modifyOtherKeys = value
			m.mokSeen = true
		}
	case 'p':
		// DECSTR: CSI ! p
		if info.hasBang {
			m.reset()
		}
	}
}

func (m *modeTracker) pushKitty(flags int) {
	if len(m.kittyStack) >= kittyStackLimit {
		m.kittyStack = append(m.kittyStack[:0], m.kittyStack[1:]...)
	}
	m.kittyStack = append(m.kittyStack, m.kittyFlags)
	m.kittyFlags = flags
	m.kittySeen = true
}

func (m *modeTracker) popKitty(n int) {
	if n <= 0 {
		n = 1
	}
	if n > len(m.kittyStack) {
		// Popping more than the stack holds clears it and resets the flags.
		m.kittyStack = nil
		m.kittyFlags = 0
		m.kittySeen = true
		return
	}
	for ; n > 0; n-- {
		m.kittyFlags = m.kittyStack[len(m.kittyStack)-1]
		m.kittyStack = m.kittyStack[:len(m.kittyStack)-1]
	}
	m.kittySeen = true
}

func (m *modeTracker) setKitty(flags, mode int) {
	switch mode {
	case 2:
		m.kittyFlags |= flags
	case 3:
		m.kittyFlags &^= flags
	default:
		m.kittyFlags = flags
	}
	m.kittySeen = true
}

// mouseEncoding returns the mouse report encoding most recently enabled. The
// tracker does not keep mode ordering, so the more specific encodings win.
func (m *modeTracker) mouseEncoding() mouseEncoding {
	switch {
	case m.state[1015]:
		return mouseURXVT
	case m.state[1006]:
		return mouseSGR
	case m.state[1005]:
		return mouseUTF8
	default:
		return mouseX10
	}
}

// reset clears every tracked mode. RIS (ESC c) and DECSTR (CSI ! p) do this.
func (m *modeTracker) reset() {
	m.state = make(map[int]bool)
	m.kittyStack = nil
	m.kittyFlags = 0
	m.kittySeen = false
	m.modifyOtherKeys = 0
	m.mokSeen = false
	m.keypad = false
	m.keypadSeen = false
	m.lastAlt = 0
}

// trackedMode reports whether a DEC private mode is one the tracker keeps.
func trackedMode(mode int) bool {
	switch mode {
	case 1, 7, 25, 47, 1000, 1002, 1003, 1004, 1005, 1006,
		1015, 1016, 1047, 1049, 2004, 2026:
		return true
	}
	return false
}

// prefix returns the escape sequences that re-apply the tracked state. DEC
// private modes come first (sets, then resets), followed by kitty keyboard
// flags, modifyOtherKeys and keypad mode.
func (m *modeTracker) prefix() []byte {
	var out []byte

	if len(m.state) > 0 {
		modes := make([]int, 0, len(m.state))
		for mode := range m.state {
			modes = append(modes, mode)
		}
		sort.Ints(modes)

		var sets, resets []int
		for _, mode := range modes {
			if m.state[mode] {
				sets = append(sets, mode)
			} else {
				resets = append(resets, mode)
			}
		}
		out = appendModeSequence(out, sets, 'h')
		out = appendModeSequence(out, resets, 'l')
	}

	if m.kittySeen {
		// When the harness has an outstanding push, re-apply it with a push so
		// its later pop returns the terminal to its pre-session state. With no
		// saved entries, setting the flags is enough.
		if len(m.kittyStack) > 0 {
			out = append(out, escByte, '[', '>')
			out = strconv.AppendInt(out, int64(m.kittyFlags), 10)
			out = append(out, 'u')
		} else {
			out = append(out, escByte, '[', '=')
			out = strconv.AppendInt(out, int64(m.kittyFlags), 10)
			out = append(out, ';', '1', 'u')
		}
	}
	if m.mokSeen {
		out = append(out, escByte, '[', '>', '4', ';')
		out = strconv.AppendInt(out, int64(m.modifyOtherKeys), 10)
		out = append(out, 'm')
	}
	if m.keypadSeen {
		if m.keypad {
			out = append(out, escByte, '=')
		} else {
			out = append(out, escByte, '>')
		}
	}
	return out
}

// OutputModes tracks terminal modes seen in a stream of output bytes. It is
// used by the client to decide which modes to reset when a view leaves
// abnormally. It is not safe for concurrent use.
type OutputModes struct {
	tracker *modeTracker
}

// NewOutputModes returns an empty OutputModes.
func NewOutputModes() *OutputModes {
	return &OutputModes{tracker: newModeTracker()}
}

// Feed consumes output bytes.
func (o *OutputModes) Feed(p []byte) {
	o.tracker.feed(p)
}

// Set reports whether the given DEC private mode is currently set.
func (o *OutputModes) Set(mode int) bool {
	return o.tracker.state[mode]
}

// AltScreen returns the alternate-screen mode (47, 1047 or 1049) most recently
// set and not since reset, or 0 if none is set.
func (o *OutputModes) AltScreen() int {
	return o.tracker.lastAlt
}

// KittyPushed reports whether the harness left kitty keyboard flags pushed.
func (o *OutputModes) KittyPushed() bool {
	return len(o.tracker.kittyStack) > 0
}

func appendModeSequence(out []byte, modes []int, final byte) []byte {
	if len(modes) == 0 {
		return out
	}
	out = append(out, escByte, '[', '?')
	for i, mode := range modes {
		if i > 0 {
			out = append(out, ';')
		}
		out = strconv.AppendInt(out, int64(mode), 10)
	}
	return append(out, final)
}
