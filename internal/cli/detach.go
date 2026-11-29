package cli

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	escByte          = 0x1b
	ctrlCloseBracket = 0x1d
)

var (
	bracketedPasteStart = []byte("\x1b[200~")
	bracketedPasteEnd   = []byte("\x1b[201~")
	// detachHoldTimeout bounds how long a trailing partial ESC [ sequence is
	// held while waiting for the rest of a possible detach encoding.
	detachHoldTimeout = 20 * time.Millisecond
)

// readResult is one chunk from the terminal reader. The reader runs in its own
// goroutine so a partial CSI can be held for a bounded time without blocking
// the rest of the input path.
type readResult struct {
	data []byte
	err  error
}

// detachFilter is the input filter between the terminal and session.Attach.
// Ctrl+] detaches the view in every encoding a terminal may use: legacy 0x1d,
// kitty keyboard CSI u, and xterm modifyOtherKeys. A detach sequence is never
// sent to the harness. Inside a bracketed paste none of it is interpreted.
// Every other byte is passed through.
//
// A trailing partial CSI (starting with ESC [) is held for at most
// detachHoldTimeout so a sequence split across reads is still recognised. A
// lone ESC is sent immediately unless another read is already buffered.
//
// Two bracketed-paste edge cases are deliberately not handled. If the paste
// start marker is split with a gap longer than detachHoldTimeout, the held
// prefix is passed through as typed and the paste is not recognised, so a
// Ctrl+] inside the pasted text would detach. If the paste end marker never
// arrives, the filter stays in paste mode for the rest of the view and ignores
// detach sequences. Both are unlikely: a terminal writes a paste marker in one
// piece, and a well-formed paste always ends.
type detachFilter struct {
	r         io.Reader
	chunks    chan readResult
	startOnce sync.Once

	inPaste  bool
	endMatch int

	pending         []byte
	pendingDeadline time.Time

	out        []byte
	pendingErr error

	detached atomic.Bool
}

func newDetachFilter(r io.Reader) *detachFilter {
	// The reader goroutine starts on the first Read, not here: Attach may fail
	// before it ever reads (for example a dial failure followed by run's
	// fallback), and consuming stdin in that case would swallow the user's
	// input before the fallback harness starts.
	return &detachFilter{r: r, chunks: make(chan readResult, 8)}
}

func (f *detachFilter) readLoop() {
	buf := make([]byte, 4096)
	for {
		n, err := f.r.Read(buf)
		switch {
		case n > 0:
			data := make([]byte, n)
			copy(data, buf[:n])
			f.chunks <- readResult{data: data, err: err}
		case err != nil:
			f.chunks <- readResult{err: err}
		default:
			// A reader returning (0, nil) would otherwise spin.
			time.Sleep(time.Millisecond)
			continue
		}
		if err != nil {
			return
		}
	}
}

// wasDetached reports whether the user pressed Ctrl+] in any recognised
// encoding.
func (f *detachFilter) wasDetached() bool {
	return f.detached.Load()
}

func (f *detachFilter) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	f.startOnce.Do(func() { go f.readLoop() })
	for {
		if len(f.out) > 0 {
			n := copy(p, f.out)
			f.out = f.out[n:]
			return n, nil
		}
		if f.detached.Load() {
			return 0, io.EOF
		}
		if f.pendingErr != nil {
			err := f.pendingErr
			f.pendingErr = nil
			return 0, err
		}

		if len(f.pending) > 0 {
			remaining := time.Until(f.pendingDeadline)
			if remaining > 0 {
				if res, ok := f.nextChunk(remaining); ok {
					f.handleChunk(res, nil, f.pendingDeadline)
					continue
				}
			}
			// The hold expired (or no reader result arrived): send the prefix
			// as typed.
			f.out = append(f.out, f.pending...)
			f.pending = nil
			continue
		}

		res, ok := f.nextChunk(0)
		if !ok {
			return 0, io.EOF
		}
		f.handleChunk(res, nil, time.Time{})
	}
}

// nextChunk waits for one reader result. A non-positive timeout blocks.
func (f *detachFilter) nextChunk(timeout time.Duration) (readResult, bool) {
	if timeout <= 0 {
		res, ok := <-f.chunks
		return res, ok
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res, ok := <-f.chunks:
		return res, ok
	case <-timer.C:
		return readResult{}, false
	}
}

// tryChunk returns a buffered reader result without waiting.
func (f *detachFilter) tryChunk() (readResult, bool) {
	select {
	case res, ok := <-f.chunks:
		return res, ok
	default:
		return readResult{}, false
	}
}

// handleChunk processes one reader result, optionally continuing a held
// partial. deadline is the existing hold deadline when prefix is a continuation;
// otherwise a new hold deadline starts.
func (f *detachFilter) handleChunk(res readResult, prefix []byte, deadline time.Time) {
	hadPending := len(f.pending) > 0
	if hadPending {
		prefix = f.pending
		f.pending = nil
	}
	for {
		data := append(append([]byte(nil), prefix...), res.data...)
		final := res.err != nil
		partial, loneESC := f.process(data, final)
		if final {
			f.pendingErr = res.err
			return
		}
		if loneESC {
			// A lone ESC is sent immediately unless the next read is already
			// buffered. Holding it for the full timeout would add latency to
			// every Escape key press.
			next, ok := f.tryChunk()
			if !ok {
				f.out = append(f.out, escByte)
				return
			}
			prefix = []byte{escByte}
			res = next
			continue
		}
		if len(partial) > 0 {
			f.pending = partial
			if hadPending {
				f.pendingDeadline = deadline
			} else {
				f.pendingDeadline = time.Now().Add(detachHoldTimeout)
			}
		}
		return
	}
}

// process consumes complete input. It returns a trailing partial CSI and
// whether that partial is a lone ESC. On detach it stops and discards the rest
// of data.
func (f *detachFilter) process(data []byte, final bool) (partial []byte, loneESC bool) {
	for i := 0; i < len(data); {
		if f.inPaste {
			b := data[i]
			f.endMatch = advanceMatch(bracketedPasteEnd, f.endMatch, b)
			if f.endMatch == len(bracketedPasteEnd) {
				f.inPaste = false
				f.endMatch = 0
			}
			f.out = append(f.out, b)
			i++
			continue
		}

		b := data[i]
		if b == ctrlCloseBracket {
			f.detached.Store(true)
			return nil, false
		}
		if b != escByte {
			f.out = append(f.out, b)
			i++
			continue
		}

		// ESC
		if i+1 >= len(data) {
			if final {
				f.out = append(f.out, escByte)
				return nil, false
			}
			return data[i:], true
		}
		if data[i+1] == ctrlCloseBracket {
			// Alt+Ctrl+] arrives as ESC 0x1d. Swallow the ESC: sending it would
			// interrupt the harness (Claude Code treats a lone ESC as an
			// interrupt) before the view detaches.
			f.detached.Store(true)
			return nil, false
		}
		if data[i+1] != '[' {
			f.out = append(f.out, escByte)
			i++
			continue
		}

		// CSI: find the final byte, or a byte that cannot belong to one.
		j := i + 2
		for j < len(data) {
			c := data[j]
			if c >= 0x40 && c <= 0x7e {
				break
			}
			if c >= 0x20 && c <= 0x3f {
				j++
				continue
			}
			break
		}
		if j >= len(data) {
			if final {
				f.out = append(f.out, data[i:]...)
				return nil, false
			}
			return data[i:], false
		}

		c := data[j]
		if c < 0x40 || c > 0x7e {
			// The sequence is malformed. Keep the prefix as typed and process
			// the offending byte normally; it may be legacy Ctrl+].
			f.out = append(f.out, data[i:j]...)
			i = j
			continue
		}

		seq := data[i : j+1]
		if bytes.Equal(seq, bracketedPasteStart) {
			f.inPaste = true
			f.out = append(f.out, seq...)
			i = j + 1
			continue
		}
		if detach, _ := classifyDetach(seq); detach {
			f.detached.Store(true)
			return nil, false
		}
		f.out = append(f.out, seq...)
		i = j + 1
	}
	return nil, false
}

// classifyDetach reports whether seq is Ctrl+] in a kitty keyboard or xterm
// modifyOtherKeys encoding. A kitty release (event type 3) is reported as
// release rather than detach; it is passed through unless a detach already
// stopped processing the same read.
func classifyDetach(seq []byte) (detach, release bool) {
	if len(seq) < 3 || seq[0] != escByte || seq[1] != '[' {
		return false, false
	}
	body := string(seq[2 : len(seq)-1])
	switch seq[len(seq)-1] {
	case 'u':
		fields := strings.Split(body, ";")
		if len(fields) != 2 {
			return false, false
		}
		keyParts := strings.Split(fields[0], ":")
		if len(keyParts) == 0 {
			return false, false
		}
		// The key code is the first sub-field. On a non-Latin layout the
		// terminal reports the base-layout key as the third sub-field:
		// CSI 1098::93;5u. Accept either.
		base := keyParts[0] == "93"
		if len(keyParts) >= 3 && keyParts[2] == "93" {
			base = true
		}
		if !base {
			return false, false
		}
		modParts := strings.Split(fields[1], ":")
		if len(modParts) == 0 || len(modParts) > 2 {
			return false, false
		}
		m, err := strconv.Atoi(modParts[0])
		if err != nil || !ctrlModifier(m) {
			return false, false
		}
		if len(modParts) == 1 {
			return true, false
		}
		event, err := strconv.Atoi(modParts[1])
		if err != nil {
			return false, false
		}
		switch event {
		case 1, 2:
			return true, false
		case 3:
			return false, true
		}
		return false, false
	case '~':
		fields := strings.Split(body, ";")
		if len(fields) != 3 || fields[0] != "27" || fields[2] != "93" {
			return false, false
		}
		m, err := strconv.Atoi(fields[1])
		if err != nil || !ctrlModifier(m) {
			return false, false
		}
		return true, false
	}
	return false, false
}

// ctrlModifier reports whether a kitty/xterm modifier value has the Ctrl bit
// set and no modifiers other than Caps Lock and Num Lock. The value is 1 plus
// the bit set: Ctrl is 4, Caps Lock 64 and Num Lock 128.
func ctrlModifier(m int) bool {
	switch m {
	case 5, 69, 133, 197:
		return true
	}
	return false
}

// advanceMatch advances a partial match of seq by b, restarting at seq's first
// byte when b is that byte.
func advanceMatch(seq []byte, idx int, b byte) int {
	if idx < len(seq) && b == seq[idx] {
		return idx + 1
	}
	if b == seq[0] {
		return 1
	}
	return 0
}
