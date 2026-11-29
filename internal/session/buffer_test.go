package session

import "testing"

func TestReplayBufferTrimsAtLineStart(t *testing.T) {
	b := newReplayBuffer(10)
	b.append([]byte("aaaa\nbbbb\ncccc"))

	if got, want := string(b.snapshot()), "bbbb\ncccc"; got != want {
		t.Errorf("snapshot = %q, want %q", got, want)
	}
}

func TestReplayBufferKeepsNewestBytesAcrossAppends(t *testing.T) {
	b := newReplayBuffer(8)
	b.append([]byte("ab\ncd\n"))
	b.append([]byte("ef\ngh\nij"))

	if got, want := string(b.snapshot()), "ef\ngh\nij"; got != want {
		t.Errorf("snapshot = %q, want %q", got, want)
	}
}

func TestReplayBufferCutsAnywhereWithoutNewline(t *testing.T) {
	b := newReplayBuffer(5)
	b.append([]byte("abcdefgh"))

	if got, want := string(b.snapshot()), "defgh"; got != want {
		t.Errorf("snapshot = %q, want %q", got, want)
	}
}

func TestReplayBufferKeepsDataAtOrBelowMax(t *testing.T) {
	b := newReplayBuffer(10)
	b.append([]byte("0123456789"))

	if got, want := string(b.snapshot()), "0123456789"; got != want {
		t.Errorf("snapshot = %q, want %q", got, want)
	}
}

func TestReplayBufferAmortizesTrim(t *testing.T) {
	b := newReplayBuffer(10) // trims above 1.25x the limit, i.e. above 12

	b.append([]byte("0123456789a")) // 11 bytes, no trim
	if got := len(b.snapshot()); got != 11 {
		t.Fatalf("length after 11 bytes = %d, want 11", got)
	}

	b.append([]byte("b")) // 12 bytes, still no trim
	if got := len(b.snapshot()); got != 12 {
		t.Fatalf("length after 12 bytes = %d, want 12", got)
	}

	b.append([]byte("c")) // 13 bytes, trimmed back to 10
	if got, want := string(b.snapshot()), "3456789abc"; got != want {
		t.Errorf("snapshot after trim = %q, want %q", got, want)
	}
}

func TestReplayBufferUsesDefaultForZeroMax(t *testing.T) {
	b := newReplayBuffer(0)
	if b.limit != defaultReplayBytes {
		t.Errorf("limit = %d, want %d", b.limit, defaultReplayBytes)
	}
	if got, want := b.highWater(), defaultReplayBytes+defaultReplayBytes/4; got != want {
		t.Errorf("highWater = %d, want %d", got, want)
	}
}

func TestReplayBufferSnapshotIsCopy(t *testing.T) {
	b := newReplayBuffer(64)
	b.append([]byte("abc"))

	snap := b.snapshot()
	snap[0] = 'z'

	if got, want := string(b.snapshot()), "abc"; got != want {
		t.Errorf("snapshot after mutating copy = %q, want %q", got, want)
	}
}
