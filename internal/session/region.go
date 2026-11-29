package session

import "strconv"

// Scroll-region handling for taller views.
//
// A view whose terminal has more rows than the effective (shared) height gets
// a DECSTBM scroll region covering the shared rows. The harness keeps drawing
// as if the terminal were exactly that tall, so its own full-screen region
// resets are rewritten to keep the region at the shared height. The rest of the
// view's terminal below the region is cleared so a stale frame cannot show
// there.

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

// scrollbackSeq pushes rows lines of a view's visible screen into the
// terminal's scrollback: CSI rows;1 H followed by rows newlines. It leaves the
// cursor on the bottom row.
func scrollbackSeq(rows uint16) []byte {
	out := make([]byte, 0, 16+int(rows))
	out = append(out, escByte, '[')
	out = strconv.AppendInt(out, int64(rows), 10)
	out = append(out, ';', '1', 'H')
	for i := uint16(0); i < rows; i++ {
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
// taller view keeps the shared scroll region. It holds an incomplete escape
// sequence across feeds, because a sequence may be split across reads or
// frames. The zero value is ready to use.
type regionRewriter struct {
	pending []byte
}

// feed returns the bytes to send for p. rows is the shared height. A region
// reset that would restore the terminal's own full height (or set a bottom
// margin at or beyond rows) is rewritten to keep the region at rows. Every
// other byte is returned unchanged.
func (r *regionRewriter) feed(p []byte, rows uint16) []byte {
	if len(p) > 0 {
		r.pending = append(r.pending, p...)
	}
	out := make([]byte, 0, len(r.pending))
	data := r.pending
	i := 0
scan:
	for i < len(data) {
		if data[i] != escByte {
			out = append(out, data[i])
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
				seq := data[i : end+1]
				if final == 'r' {
					if rewritten, ok := rewriteRegionReset(data[i+2:end], rows); ok {
						out = append(out, rewritten...)
					} else {
						out = append(out, seq...)
					}
				} else {
					out = append(out, seq...)
				}
				i = end + 1
			case csiAbortAfter:
				// CAN/SUB abort the sequence; keep the bytes through them.
				out = append(out, data[i:end+1]...)
				i = end + 1
			case csiAbortAt:
				// ESC or an invalid byte aborts the sequence; keep the prefix
				// and process the offending byte next.
				out = append(out, data[i:end]...)
				i = end
			default: // csiIncomplete
				break scan
			}
		case ']', 'P', 'X', '^', '_':
			end, term := scanString(data, i+2, data[i+1] == ']')
			if term == termEnd {
				break scan
			}
			out = append(out, data[i:end]...)
			i = end
		case 'c', '=', '>':
			out = append(out, data[i:i+2]...)
			i += 2
		default:
			// Keep the ESC and let the next byte be handled on its own, so a
			// following ESC still starts a sequence.
			out = append(out, escByte)
			i++
		}
	}
	if i > 0 {
		r.pending = append(r.pending[:0], data[i:]...)
	}
	if len(r.pending) > maxPendingSequence {
		// Too long to be a real escape sequence: send it unchanged rather than
		// holding it forever.
		out = append(out, r.pending...)
		r.pending = nil
	}
	return out
}

// flush returns the held incomplete bytes unchanged and clears the state.
func (r *regionRewriter) flush() []byte {
	if len(r.pending) == 0 {
		return nil
	}
	out := r.pending
	r.pending = nil
	return out
}

// reset clears the held state.
func (r *regionRewriter) reset() {
	r.pending = nil
}

// rewriteRegionReset rewrites one DECSTBM body when it would set a bottom
// margin at or beyond the shared height, or reset the region to the terminal's
// own full height. It returns false when the sequence must be kept unchanged.
// A top margin is left as given, defaulting to 1 when it is missing or zero.
func rewriteRegionReset(body []byte, rows uint16) ([]byte, bool) {
	if rows == 0 {
		return nil, false
	}
	info := parseCSIBody(body)
	if info.priv != 0 || info.hasIntermediate {
		return nil, false
	}

	var top, bottom int
	switch len(info.params) {
	case 0:
		// parseParams returns nil both for an empty body (the bare CSI r) and
		// for unusable parameter bytes such as sub-parameters. Only the bare
		// form is a region reset we know how to rewrite.
		if len(body) > 0 {
			return nil, false
		}
		top, bottom = 1, 0
	case 1:
		top = info.params[0]
		if top == 0 {
			top = 1
		}
	case 2:
		top, bottom = info.params[0], info.params[1]
		if top == 0 {
			top = 1
		}
	default:
		return nil, false
	}
	if bottom != 0 && bottom < int(rows) {
		return nil, false
	}

	out := make([]byte, 0, 16)
	out = append(out, escByte, '[')
	out = strconv.AppendInt(out, int64(top), 10)
	out = append(out, ';')
	out = strconv.AppendInt(out, int64(rows), 10)
	return append(out, 'r'), true
}
