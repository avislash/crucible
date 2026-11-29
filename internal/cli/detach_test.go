package cli

import (
	"errors"
	"io"
	"testing"
	"time"
)

// chunkReader returns each chunk as a separate Read, so tests can control how
// the input is split across reads.
type chunkReader struct {
	chunks [][]byte
	i      int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.i >= len(r.chunks) {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[r.i])
	r.i++
	return n, nil
}

func chunksOf(values ...string) [][]byte {
	chunks := make([][]byte, len(values))
	for i, value := range values {
		chunks[i] = []byte(value)
	}
	return chunks
}

// delayedReader returns its chunks with a pause between them.
type delayedReader struct {
	chunks [][]byte
	delay  time.Duration
	i      int
}

func (r *delayedReader) Read(p []byte) (int, error) {
	if r.i >= len(r.chunks) {
		return 0, io.EOF
	}
	if r.i > 0 && r.delay > 0 {
		time.Sleep(r.delay)
	}
	n := copy(p, r.chunks[r.i])
	r.i++
	return n, nil
}

// blockingReader returns first and then blocks until released, so a test can
// see whether the filter waited for more input.
type blockingReader struct {
	first   []byte
	release chan struct{}
	read    int
}

func newBlockingReader(first string) *blockingReader {
	return &blockingReader{first: []byte(first), release: make(chan struct{})}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	r.read++
	if r.read == 1 {
		return copy(p, r.first), nil
	}
	<-r.release
	return 0, io.EOF
}

func (r *blockingReader) close() { close(r.release) }

func TestDetachFilter(t *testing.T) {
	cases := []struct {
		name     string
		chunks   []string
		want     string
		detached bool
	}{
		// Legacy Ctrl+].
		{"ctrl-] alone", []string{"\x1d"}, "", true},
		{"ctrl-] after bytes same read", []string{"abc\x1d"}, "abc", true},
		{"ctrl-] after bytes split", []string{"abc", "\x1d"}, "abc", true},
		{"ctrl-] discards following bytes", []string{"a\x1dbc"}, "a", true},
		{"alt-ctrl-] swallows ESC", []string{"\x1b\x1d"}, "", true},
		{"alt-ctrl-] after bytes", []string{"abc\x1b\x1d"}, "abc", true},
		{"ctrl-] before paste", []string{"\x1d\x1b[200~"}, "", true},
		{"ctrl-] after incomplete paste start", []string{"\x1b[200", "\x1d"}, "\x1b[200", true},
		{"ctrl-] in paste", []string{"\x1b[200~a\x1db\x1b[201~"}, "\x1b[200~a\x1db\x1b[201~", false},

		// Kitty keyboard protocol.
		{"kitty press no event", []string{"\x1b[93;5u"}, "", true},
		{"kitty press event 1", []string{"\x1b[93;5:1u"}, "", true},
		{"kitty repeat event 2", []string{"\x1b[93;5:2u"}, "", true},
		{"kitty caps", []string{"\x1b[93;69u"}, "", true},
		{"kitty num", []string{"\x1b[93;133u"}, "", true},
		{"kitty caps+num", []string{"\x1b[93;197u"}, "", true},
		{"kitty caps event 2", []string{"\x1b[93;69:2u"}, "", true},
		{"kitty num event 1", []string{"\x1b[93;133:1u"}, "", true},
		{"kitty alt key", []string{"\x1b[93:1:33;5u"}, "", true},
		{"kitty alt key event 1", []string{"\x1b[93:1:33;5:1u"}, "", true},
		{"kitty alt caps", []string{"\x1b[93:1:33;69u"}, "", true},
		{"kitty base-layout", []string{"\x1b[1098::93;5u"}, "", true},
		{"kitty base-layout event 1", []string{"\x1b[1098::93;5:1u"}, "", true},
		{"kitty base-layout split", []string{"\x1b[1098::9", "3;5u"}, "", true},
		{"kitty after bytes", []string{"abc\x1b[93;5u"}, "abc", true},
		{"kitty split after ESC [", []string{"\x1b[9", "3;5u"}, "", true},
		{"kitty split before final", []string{"\x1b[93;5", "u"}, "", true},
		{"kitty split alt key", []string{"\x1b[93:1", ":33;5u"}, "", true},
		{"kitty split event", []string{"\x1b[93;5:", "1u"}, "", true},
		{"press then release same read", []string{"\x1b[93;5u\x1b[93;5:3u"}, "", true},
		{"release before press", []string{"\x1b[93;5:3u\x1b[93;5u"}, "\x1b[93;5:3u", true},
		{"press then legacy", []string{"\x1b[93;5u\x1d"}, "", true},
		{"partial CSI then legacy", []string{"\x1b[93", "\x1d"}, "\x1b[93", true},

		// xterm modifyOtherKeys.
		{"modifyOtherKeys", []string{"\x1b[27;5;93~"}, "", true},
		{"modifyOtherKeys caps", []string{"\x1b[27;69;93~"}, "", true},
		{"modifyOtherKeys num", []string{"\x1b[27;133;93~"}, "", true},
		{"modifyOtherKeys caps+num", []string{"\x1b[27;197;93~"}, "", true},
		{"modifyOtherKeys split", []string{"\x1b[27;5;9", "3~"}, "", true},

		// Releases and other keys pass through.
		{"release alone", []string{"\x1b[93;5:3u"}, "\x1b[93;5:3u", false},
		{"release caps alone", []string{"\x1b[93;69:3u"}, "\x1b[93;69:3u", false},
		{"release alt alone", []string{"\x1b[93:1:33;5:3u"}, "\x1b[93:1:33;5:3u", false},
		{"other key kitty", []string{"\x1b[91;5u"}, "\x1b[91;5u", false},
		{"other key alt", []string{"\x1b[91:1:33;5u"}, "\x1b[91:1:33;5u", false},
		{"other base-layout", []string{"\x1b[1098::91;5u"}, "\x1b[1098::91;5u", false},
		{"shifted base-layout", []string{"\x1b[1098:93:33;5u"}, "\x1b[1098:93:33;5u", false},
		{"other key modifyOtherKeys", []string{"\x1b[27;5;91~"}, "\x1b[27;5;91~", false},
		{"other modifier kitty", []string{"\x1b[93;6u"}, "\x1b[93;6u", false},
		{"other modifier kitty alt", []string{"\x1b[93;3u"}, "\x1b[93;3u", false},
		{"other modifier modifyOtherKeys", []string{"\x1b[27;6;93~"}, "\x1b[27;6;93~", false},
		{"unknown event", []string{"\x1b[93;5:4u"}, "\x1b[93;5:4u", false},
		{"partial other key split", []string{"\x1b[91", ";5u"}, "\x1b[91;5u", false},

		// Bracketed paste.
		{"kitty in paste", []string{"\x1b[200~\x1b[93;5u\x1b[201~"}, "\x1b[200~\x1b[93;5u\x1b[201~", false},
		{"modifyOtherKeys in paste", []string{"\x1b[200~\x1b[27;5;93~\x1b[201~"}, "\x1b[200~\x1b[27;5;93~\x1b[201~", false},
		{"paste split with kitty", []string{"\x1b[20", "0~\x1b[93;5u\x1b[20", "1~"}, "\x1b[200~\x1b[93;5u\x1b[201~", false},
		{"paste split then detach", []string{"\x1b[20", "0~x\x1b[201~", "\x1b[93;5u"}, "\x1b[200~x\x1b[201~", true},

		// Ordinary bytes.
		{"tilde-dot passes through", []string{"~."}, "~.", false},
		{"tilde passes through split", []string{"~", "."}, "~.", false},
		{"plain text", []string{"hello"}, "hello", false},
		{"ESC alone", []string{"\x1b"}, "\x1b", false},
		{"ESC split", []string{"\x1b", "[A"}, "\x1b[A", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newDetachFilter(&chunkReader{chunks: chunksOf(tc.chunks...)})
			got, err := io.ReadAll(f)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("filter output = %q, want %q", got, tc.want)
			}
			if got := f.wasDetached(); got != tc.detached {
				t.Errorf("wasDetached = %v, want %v", got, tc.detached)
			}
		})
	}
}

func TestDetachFilterBytesBeforeCtrlAreReturnedFirst(t *testing.T) {
	f := newDetachFilter(&chunkReader{chunks: chunksOf("abc\x1dbc")})
	buf := make([]byte, 16)
	n, err := f.Read(buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if n != 3 || string(buf[:n]) != "abc" {
		t.Errorf("Read returned (%d, %q), want (3, %q)", n, buf[:n], "abc")
	}
	if !f.wasDetached() {
		t.Error("Ctrl+] did not set detached")
	}
	if n, err := f.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("next Read = (%d, %v), want (0, EOF)", n, err)
	}
}

func TestDetachFilterLoneESCDoesNotWait(t *testing.T) {
	// Use a long hold so the distinction is unambiguous: a lone ESC must not
	// wait for the hold at all. Production uses the 20 ms default.
	old := detachHoldTimeout
	detachHoldTimeout = 500 * time.Millisecond
	t.Cleanup(func() { detachHoldTimeout = old })

	r := newBlockingReader("\x1b")
	t.Cleanup(r.close)
	f := newDetachFilter(r)

	buf := make([]byte, 16)
	start := time.Now()
	n, err := f.Read(buf)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if n != 1 || string(buf[:n]) != "\x1b" {
		t.Errorf("Read returned (%d, %q), want (1, ESC)", n, buf[:n])
	}
	if elapsed > 100*time.Millisecond {
		t.Errorf("lone ESC took %s; it must not wait for the %s hold", elapsed, detachHoldTimeout)
	}
}

func TestDetachFilterHoldsPartialCSIForTimeout(t *testing.T) {
	old := detachHoldTimeout
	detachHoldTimeout = 100 * time.Millisecond
	t.Cleanup(func() { detachHoldTimeout = old })

	r := newBlockingReader("\x1b[")
	t.Cleanup(r.close)
	f := newDetachFilter(r)

	buf := make([]byte, 16)
	start := time.Now()
	n, err := f.Read(buf)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if n != 2 || string(buf[:n]) != "\x1b[" {
		t.Errorf("Read returned (%d, %q), want (2, %q)", n, buf[:n], "\x1b[")
	}
	if elapsed < 80*time.Millisecond {
		t.Errorf("partial CSI returned after %s, want at least most of the %s hold", elapsed, detachHoldTimeout)
	}
}

func TestDetachFilterSplitSequenceWithinHold(t *testing.T) {
	old := detachHoldTimeout
	detachHoldTimeout = 200 * time.Millisecond
	t.Cleanup(func() { detachHoldTimeout = old })

	r := &delayedReader{chunks: chunksOf("\x1b[93;5", "u"), delay: 20 * time.Millisecond}
	f := newDetachFilter(r)
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "" {
		t.Errorf("filter output = %q, want empty", got)
	}
	if !f.wasDetached() {
		t.Error("split kitty sequence did not detach")
	}
}

func TestDetachFilterSplitSequenceAfterHold(t *testing.T) {
	old := detachHoldTimeout
	detachHoldTimeout = 20 * time.Millisecond
	t.Cleanup(func() { detachHoldTimeout = old })

	r := &delayedReader{chunks: chunksOf("\x1b[93;5", "u"), delay: 50 * time.Millisecond}
	f := newDetachFilter(r)
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "\x1b[93;5u" {
		t.Errorf("filter output = %q, want the prefix sent as typed", got)
	}
	if f.wasDetached() {
		t.Error("a sequence split past the hold timeout must not detach")
	}
}
