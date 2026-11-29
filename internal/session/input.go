package session

import "unicode/utf8"

// mouseEncoding identifies the mouse report encoding the harness enabled.
type mouseEncoding int

const (
	mouseX10 mouseEncoding = iota
	mouseUTF8
	mouseSGR
	mouseURXVT
)

// isReportFrame reports whether p consists only of complete terminal-generated
// reports. The frame is classified as received, never buffered: a partial
// report, a lone ESC or any byte that is not part of a recognised report makes
// the whole frame user input.
//
// A report split across input frames is therefore not recognised; each
// fragment is user input. Terminals write a report in one piece, and buffering
// input to reassemble it would delay every keystroke.
func isReportFrame(p []byte, mouse mouseEncoding) bool {
	if len(p) == 0 {
		// No user bytes, so this frame carries no keystroke.
		return true
	}
	for i := 0; i < len(p); {
		n, ok := inputSequenceLen(p[i:], mouse)
		if !ok || n <= 0 {
			return false
		}
		i += n
	}
	return true
}

// inputSequenceLen returns the length of one recognised report sequence at the
// start of p, which must begin with ESC.
func inputSequenceLen(p []byte, mouse mouseEncoding) (int, bool) {
	if len(p) < 2 || p[0] != escByte {
		return 0, false
	}
	switch p[1] {
	case '[':
		return inputCSILen(p, mouse)
	case ']':
		// Any complete OSC reply, terminated by BEL or ST.
		return scanReportString(p, true, 0)
	case 'P':
		// Any complete DCS reply, terminated by ST.
		return scanReportString(p, false, 0)
	case '_':
		// A kitty graphics APC reply starts with "G".
		return scanReportString(p, false, 'G')
	default:
		return 0, false
	}
}

// scanReportString returns the length of a complete OSC, DCS or APC string at
// the start of p. allowBEL permits BEL as an OSC terminator. When firstContent
// is not zero, the first content byte must equal it.
func scanReportString(p []byte, allowBEL bool, firstContent byte) (int, bool) {
	if len(p) < 3 || p[0] != escByte {
		return 0, false
	}
	if firstContent != 0 && p[2] != firstContent {
		return 0, false
	}
	for j := 2; j < len(p); j++ {
		switch b := p[j]; {
		case allowBEL && b == belByte:
			return j + 1, true
		case b == escByte:
			if j+1 < len(p) && p[j+1] == '\\' {
				return j + 2, true
			}
			// ESC cancels the string and starts another sequence; the aborted
			// string is not a complete report.
			return 0, false
		case b == canByte || b == subByte:
			return 0, false
		}
	}
	return 0, false
}

// inputCSILen classifies one complete CSI sequence at the start of p.
func inputCSILen(p []byte, mouse mouseEncoding) (int, bool) {
	n, info, final, ok := scanInputCSI(p)
	if !ok {
		return 0, false
	}
	switch final {
	case 'R': // cursor position report, also DECXCPR
		if info.hasIntermediate {
			return 0, false
		}
		if info.priv == '?' {
			// DECXCPR, optionally with a page number.
			return n, len(info.params) == 2 || len(info.params) == 3
		}
		if info.priv != 0 || len(info.params) != 2 {
			return 0, false
		}
		// Legacy modified F3 is CSI 1 ; m R with m in 2..8. Treat it as a key
		// rather than a CPR. A genuine cursor report at row 1, column 2..8 is
		// therefore misclassified as input; that is the accepted trade-off.
		if info.params[0] == 1 && info.params[1] >= 2 && info.params[1] <= 8 {
			return 0, false
		}
		return n, true
	case 'c': // device attributes reply
		return n, !info.hasIntermediate &&
			(info.priv == '?' || info.priv == '>' || info.priv == '=') && len(info.params) >= 1
	case 'n': // DSR status or private DSR reply
		if info.hasIntermediate {
			return 0, false
		}
		if info.priv == '?' {
			// Private DSR replies carry one or more parameters, for example
			// CSI ?997;1n (colour scheme) or CSI ?13n.
			return n, len(info.params) >= 1
		}
		return n, info.priv == 0 && len(info.params) == 1 &&
			(info.params[0] == 0 || info.params[0] == 3)
	case 'y': // DECRPM reply
		return n, info.hasDollar && (info.priv == 0 || info.priv == '?') && len(info.params) == 2
	case 'u': // kitty keyboard flags reply
		return n, !info.hasIntermediate && info.priv == '?' && len(info.params) == 1
	case 'S': // XTSMGRAPHICS reply
		return n, !info.hasIntermediate && info.priv == '?' && len(info.params) >= 2
	case 't': // window report reply
		return n, !info.hasIntermediate && windowReportReply(info)
	case 'm': // modifyOtherKeys reply
		return n, !info.hasIntermediate && info.priv == '>' &&
			len(info.params) == 2 && info.params[0] == 4
	case 'I', 'O': // focus in / focus out
		return n, !info.hasIntermediate && info.priv == 0 && len(info.params) == 0
	case 'M':
		return inputMouseLen(p, n, info, mouse)
	default:
		return 0, false
	}
}

// windowReportReply reports whether info is one of the reply shapes xterm
// sends for window reports.
func windowReportReply(info csiInfo) bool {
	if info.priv != 0 {
		return false
	}
	switch {
	case len(info.params) == 1:
		return info.params[0] == 1 || info.params[0] == 2
	case len(info.params) == 3:
		if info.params[0] == 48 {
			// In-band resize report: CSI 48 ; rows ; cols t.
			return true
		}
		switch info.params[0] {
		case 3, 4, 5, 6, 8, 9:
			return true
		}
	case len(info.params) == 5:
		// In-band resize report with pixel dimensions:
		// CSI 48 ; rows ; cols ; height ; width t.
		return info.params[0] == 48
	}
	return false
}

// inputMouseLen classifies the mouse report forms. Only pure motion with no
// button held is a report; presses, releases and wheel events are user input.
func inputMouseLen(p []byte, n int, info csiInfo, mouse mouseEncoding) (int, bool) {
	if info.hasIntermediate {
		return 0, false
	}
	switch info.priv {
	case '<': // SGR
		if len(info.params) != 3 || !motionOnly(info.params[0]) {
			return 0, false
		}
		return n, true
	case 0:
		if len(info.params) == 3 { // 1015 decimal encoding
			cb := info.params[0]
			if cb < 32 || !motionOnly(cb-32) {
				return 0, false
			}
			return n, true
		}
		if len(info.params) != 0 {
			return 0, false
		}
		return x10MouseLen(p, n, mouse)
	default:
		return 0, false
	}
}

// x10MouseLen classifies an X10 or 1005 report: CSI M, a button byte and two
// coordinates. In 1005 mode the coordinates are UTF-8 encoded; in X10 mode they
// are raw bytes.
func x10MouseLen(p []byte, n int, mouse mouseEncoding) (int, bool) {
	if len(p) < n+1 {
		return 0, false
	}
	cb := int(p[n])
	if cb < 32 || !motionOnly(cb-32) {
		return 0, false
	}
	k := n + 1
	if mouse == mouseUTF8 {
		for i := 0; i < 2; i++ {
			if k >= len(p) {
				return 0, false
			}
			r, size := utf8.DecodeRune(p[k:])
			if r == utf8.RuneError && size <= 1 {
				return 0, false
			}
			k += size
		}
		return k, true
	}
	if len(p) < k+2 {
		return 0, false
	}
	return k + 2, true
}

// motionOnly reports whether a mouse button code is motion with no button
// held: the motion bit (32) is set, the button bits are 3 (none), and the
// wheel bits (64/128) are clear. A button 11 drag carries 64 or 128 and is not
// hover motion.
func motionOnly(b int) bool {
	return b&32 != 0 && b&3 == 3 && b&(64|128) == 0
}

// lastFocusReport returns the last focus-in ('I') or focus-out ('O') report in
// p. It is used to remember a view's focus state even when the report frame is
// dropped because that view is not active.
func lastFocusReport(p []byte) (byte, bool) {
	var focus byte
	found := false
	for i := 0; i < len(p); {
		if p[i] != escByte || i+1 >= len(p) || p[i+1] != '[' {
			i++
			continue
		}
		n, info, final, ok := scanInputCSI(p[i:])
		if !ok {
			// Incomplete or malformed: skip this ESC and keep looking.
			i++
			continue
		}
		if (final == 'I' || final == 'O') && !info.hasIntermediate &&
			info.priv == 0 && len(info.params) == 0 {
			focus = final
			found = true
		}
		i += n
	}
	return focus, found
}

// scanInputCSI finds the end of a complete CSI at the start of p and parses its
// body. A C0 control, DEL or any byte that cannot belong to a CSI makes it
// invalid, so an incomplete sequence is not a report.
func scanInputCSI(p []byte) (int, csiInfo, byte, bool) {
	if len(p) < 3 || p[0] != escByte || p[1] != '[' {
		return 0, csiInfo{}, 0, false
	}
	for j := 2; j < len(p); j++ {
		b := p[j]
		switch {
		case b >= 0x40 && b <= 0x7e:
			return j + 1, parseCSIBody(p[2:j]), b, true
		case b >= 0x20 && b <= 0x3f:
			// Parameter or intermediate byte.
		default:
			return 0, csiInfo{}, 0, false
		}
	}
	return 0, csiInfo{}, 0, false
}
