package session

import (
	"strconv"
	"unicode/utf8"
)

// Scroll-region handling for taller views.
//
// A view whose terminal has more rows than the effective (shared) height gets
// a DECSTBM scroll region covering the shared rows. The harness keeps drawing
// as if the terminal were exactly that tall, so its own full-screen region
// resets are rewritten to keep the region at the shared height. The rest of the
// view's terminal below the region is cleared so a stale frame cannot show
// there.

// maxScrollbackNewlines bounds the newlines in the scrollback push for a very
// tall view. A view may be tens of thousands of rows tall; pushing all of them
// would make the initial sequence large enough to overflow a view's pending
// limit, and no terminal keeps that much scrollback anyway.
const maxScrollbackNewlines = 1000

// regionSetSeq returns ESC 7 CSI 1;rows r ESC 8: set the scroll region without
// moving the cursor.
func regionSetSeq(rows uint16) []byte {
	out := make([]byte, 0, 16)
	out = append(out, escByte, '7', escByte, '[', '1', ';')
	out = strconv.AppendInt(out, int64(rows), 10)
	return append(out, 'r', escByte, '8')
}

// regionResetSeq returns ESC 7 CSI r ESC 8: restore the full-screen scroll
// region without moving the cursor.
func regionResetSeq() []byte {
	return []byte("\x1b7\x1b[r\x1b8")
}

// clearBelowSeq returns ESC 7 CSI rows+1;1 H CSI J ESC 8: clear the terminal
// below the region and restore the cursor.
func clearBelowSeq(rows uint16) []byte {
	out := make([]byte, 0, 24)
	out = append(out, escByte, '7', escByte, '[')
	out = strconv.AppendInt(out, int64(rows)+1, 10)
	return append(out, ';', '1', 'H', escByte, '[', 'J', escByte, '8')
}

// scrollbackSeq pushes up to maxScrollbackNewlines lines of a view's visible
// screen into the terminal's scrollback: CSI rows;1 H followed by the newlines.
// It leaves the cursor on the bottom row.
func scrollbackSeq(rows uint16) []byte {
	newlines := int(rows)
	if newlines > maxScrollbackNewlines {
		newlines = maxScrollbackNewlines
	}
	out := make([]byte, 0, 16+newlines)
	out = append(out, escByte, '[')
	out = strconv.AppendInt(out, int64(rows), 10)
	out = append(out, ';', '1', 'H')
	for i := 0; i < newlines; i++ {
		out = append(out, '\n')
	}
	return out
}

// initialRegionSeq is sent to a new taller view before its mode prefix and
// replay. It pushes the view's previous screen into scrollback, homes the
// cursor, sets the shared scroll region and clears the terminal below it.
func initialRegionSeq(viewRows, regionRows uint16) []byte {
	out := make([]byte, 0, len(scrollbackSeq(viewRows))+len(regionSetSeq(regionRows))+len(clearBelowSeq(regionRows))+3)
	out = append(out, scrollbackSeq(viewRows)...)
	out = append(out, escByte, '[', 'H')
	out = append(out, regionSetSeq(regionRows)...)
	out = append(out, clearBelowSeq(regionRows)...)
	return out
}

// regionRewriter rewrites DECSTBM sequences in one view's harness output so a
// taller view keeps the shared scroll region. It scans every view's output,
// holding incomplete escape sequences and split UTF-8 characters across feeds,
// so a holder sequence is never inserted inside one of the harness's sequences
// or characters.
//
// It also tracks the harness's cursor saves. The holder's ESC 7/ESC 8 sequences
// use the terminal's single saved-cursor slot, so while the harness has an open
// save the holder sequences are held until the harness restores. The zero value
// is ready to use.
type regionRewriter struct {
	// pending is an incomplete harness escape sequence or UTF-8 character.
	pending []byte
	// held is a holder sequence waiting for a safe insertion boundary.
	held []byte
	// saveDepth counts harness cursor saves (ESC 7, CSI s) without a matching
	// restore (ESC 8, CSI u). While it is non-zero, held sequences wait.
	saveDepth int
}

// feed returns the bytes to send for p. rows is the shared height; zero means
// the view is not taller, so the harness's own region resets are left
// unchanged. Held holder sequences are emitted at the next token boundary,
// unless the harness has an open cursor save.
func (r *regionRewriter) feed(p []byte, rows uint16) []byte {
	startedEmpty := len(r.pending) == 0
	if len(p) > 0 {
		r.pending = append(r.pending, p...)
	}
	out := make([]byte, 0, len(r.pending))
	data := r.pending
	i := 0
	// boundary reports whether data[i] starts a new harness token. It is false
	// while an incomplete sequence or character carried over from an earlier
	// feed is still being completed.
	boundary := startedEmpty
	emitHeld := func() {
		if boundary && len(r.held) > 0 && r.saveDepth == 0 {
			out = append(out, r.held...)
			r.held = nil
		}
	}
scan:
	for i < len(data) {
		emitHeld()
		b := data[i]
		if b != escByte {
			if b < 0x80 {
				out = append(out, b)
				i++
				boundary = true
				continue
			}
			if !utf8.FullRune(data[i:]) {
				// An incomplete UTF-8 character: hold it until the rest
				// arrives, so a holder sequence cannot split it.
				boundary = false
				break scan
			}
			decoded, size := utf8.DecodeRune(data[i:])
			if decoded == utf8.RuneError && size == 1 {
				// An invalid byte: pass it through rather than holding it.
				out = append(out, b)
				i++
				boundary = true
				continue
			}
			out = append(out, data[i:i+size]...)
			i += size
			boundary = true
			continue
		}
		if i+1 >= len(data) {
			boundary = false
			break scan
		}
		switch data[i+1] {
		case '[':
			end, final, stop := scanCSI(data, i+2)
			switch stop {
			case csiComplete:
				body := data[i+2 : end]
				seq := data[i : end+1]
				if final == 'r' {
					if rewritten, ok := rewriteRegionReset(body, rows); ok {
						out = append(out, rewritten...)
					} else {
						out = append(out, seq...)
					}
				} else {
					out = append(out, seq...)
				}
				r.observeCSI(body, final, rows, &out)
				i = end + 1
				boundary = true
			case csiAbortAfter:
				// CAN/SUB abort the sequence; keep the bytes through them.
				out = append(out, data[i:end+1]...)
				i = end + 1
				boundary = true
			case csiAbortAt:
				// ESC or an invalid byte aborts the sequence; keep the prefix
				// and process the offending byte next.
				out = append(out, data[i:end]...)
				i = end
				boundary = true
			default: // csiIncomplete
				boundary = false
				break scan
			}
		case ']', 'P', 'X', '^', '_':
			end, term := scanString(data, i+2, data[i+1] == ']')
			if term == termEnd {
				boundary = false
				break scan
			}
			out = append(out, data[i:end]...)
			i = end
			boundary = true
		case 'c':
			// RIS resets the terminal, including the scroll region and the
			// saved-cursor slot. Re-send the region for a taller view.
			out = append(out, escByte, 'c')
			i += 2
			boundary = true
			r.saveDepth = 0
			if rows > 0 {
				out = append(out, regionSetSeq(rows)...)
			}
		case '7', '8':
			out = append(out, escByte, data[i+1])
			if data[i+1] == '7' {
				r.saveDepth++
			} else if r.saveDepth > 0 {
				r.saveDepth--
			}
			i += 2
			boundary = true
		case '=', '>':
			out = append(out, escByte, data[i+1])
			i += 2
			boundary = true
		default:
			// Any other ESC sequence: zero or more intermediate bytes
			// (0x20-0x2f) followed by a final byte (0x30-0x7e). Recognising
			// these generically keeps a holder sequence out of sequences such
			// as ESC ( B or ESC # 8, which the scanner does not otherwise know.
			j := i + 1
			for j < len(data) && data[j] >= 0x20 && data[j] <= 0x2f {
				j++
			}
			if j >= len(data) {
				boundary = false
				break scan
			}
			if data[j] < 0x30 || data[j] > 0x7e {
				// Not a valid escape sequence: keep the ESC and let the next
				// byte be handled on its own, so a following ESC still starts
				// a sequence.
				out = append(out, escByte)
				i++
				boundary = true
				continue
			}
			out = append(out, data[i:j+1]...)
			i = j + 1
			boundary = true
		}
	}
	if i == len(data) {
		boundary = true
	}
	emitHeld()
	if i > 0 {
		r.pending = append(r.pending[:0], data[i:]...)
	}
	if len(r.pending) > maxPendingSequence {
		// Too long to be a real escape sequence: send it unchanged rather than
		// holding it forever. Emit held holder sequences after it: the bytes
		// are malformed, so the terminal has already abandoned the sequence.
		out = append(out, r.pending...)
		r.pending = nil
		if r.saveDepth == 0 && len(r.held) > 0 {
			out = append(out, r.held...)
			r.held = nil
		}
	}
	return out
}

// observeCSI updates the tracked harness state for a complete CSI sequence and
// appends a region re-apply after a soft reset (CSI ! p). out receives the
// bytes to send.
func (r *regionRewriter) observeCSI(body []byte, final byte, rows uint16, out *[]byte) {
	switch final {
	case 's':
		// Bare CSI s is SCP (save cursor).
		info := parseCSIBody(body)
		if info.priv == 0 && !info.hasIntermediate && len(info.params) == 0 {
			r.saveDepth++
		}
	case 'u':
		// Bare CSI u is RCP (restore cursor). Kit and DECRQM forms carry a
		// private marker or parameters and are not cursor saves.
		info := parseCSIBody(body)
		if info.priv == 0 && !info.hasIntermediate && len(info.params) == 0 && r.saveDepth > 0 {
			r.saveDepth--
		}
	case 'p':
		// DECSTR (CSI ! p) resets the scroll region and the saved-cursor
		// slot, so the region can be re-sent and any held sequences may
		// follow it.
		info := parseCSIBody(body)
		if info.hasBang {
			r.saveDepth = 0
			if rows > 0 {
				*out = append(*out, regionSetSeq(rows)...)
			}
		}
	}
}

// hold queues a holder sequence until the harness is at a safe insertion
// boundary (no incomplete sequence or character, and no open cursor save).
func (r *regionRewriter) hold(seq []byte) {
	if len(seq) > 0 {
		r.held = append(r.held, seq...)
	}
}

// canEmitHeld reports whether a holder sequence can be inserted now.
func (r *regionRewriter) canEmitHeld() bool {
	return len(r.pending) == 0 && r.saveDepth == 0
}

// takeHeld returns and clears the queued holder sequences.
func (r *regionRewriter) takeHeld() []byte {
	if len(r.held) == 0 {
		return nil
	}
	out := r.held
	r.held = nil
	return out
}

// flush returns the held incomplete bytes unchanged, followed by any queued
// holder sequences, and clears both. It is used before the exit frame so the
// tail is not lost when the harness ends mid-sequence.
func (r *regionRewriter) flush() []byte {
	var out []byte
	if len(r.pending) > 0 {
		out = append(out, r.pending...)
		r.pending = nil
	}
	if len(r.held) > 0 {
		out = append(out, r.held...)
		r.held = nil
	}
	return out
}

// rewriteRegionReset rewrites one DECSTBM body when it would set a bottom
// margin at or beyond the shared height, or reset the region to the terminal's
// own full height. It returns false when the sequence must be kept unchanged.
// A top margin is clamped to the shared height so the rewritten region stays
// valid, and a top margin that is missing or zero defaults to 1.
//
// Extra parameters are ignored (only the first two matter for DECSTBM), and
// C0 controls inside the sequence are ignored, as the terminal executes them
// without ending the sequence.
func rewriteRegionReset(body []byte, rows uint16) ([]byte, bool) {
	if rows == 0 {
		return nil, false
	}
	info := parseCSIBody(body)
	if info.priv != 0 || info.hasIntermediate {
		return nil, false
	}

	var top, bottom int
	switch {
	case len(info.params) == 0:
		// parseParams returns nil both for an empty body and for unusable
		// parameter bytes such as sub-parameters. Only a body with no
		// parameter bytes at all is a bare region reset.
		if hasParamBytes(body) {
			return nil, false
		}
		top, bottom = 1, 0
	case len(info.params) == 1:
		top = info.params[0]
		if top == 0 {
			top = 1
		}
		bottom = 0
	default:
		top, bottom = info.params[0], info.params[1]
		if top == 0 {
			top = 1
		}
	}
	if bottom != 0 && bottom < int(rows) {
		return nil, false
	}
	if top > int(rows) {
		top = int(rows)
	}

	out := make([]byte, 0, 16)
	out = append(out, escByte, '[')
	out = strconv.AppendInt(out, int64(top), 10)
	out = append(out, ';')
	out = strconv.AppendInt(out, int64(rows), 10)
	return append(out, 'r'), true
}

// hasParamBytes reports whether body contains any parameter or intermediate
// byte (0x20-0x3f), as opposed to only C0 controls or DEL.
func hasParamBytes(body []byte) bool {
	for _, b := range body {
		if b >= 0x20 && b <= 0x3f {
			return true
		}
	}
	return false
}
