package session

// replayBuffer keeps the most recent output for replay on attach.
//
// It is not safe for concurrent use; the holder guards it with its mutex. The
// buffer may grow to 1.25 times its limit before it is trimmed back to at most
// the limit, which amortizes the copy that trimming costs.
type replayBuffer struct {
	data  []byte
	limit int
}

func newReplayBuffer(limit int) *replayBuffer {
	if limit <= 0 {
		limit = defaultReplayBytes
	}
	return &replayBuffer{limit: limit}
}

// highWater is the length at which append trims the buffer.
func (b *replayBuffer) highWater() int {
	return b.limit + b.limit/4
}

// append adds p and trims the buffer when it has grown past 1.25x the limit.
func (b *replayBuffer) append(p []byte) {
	b.data = append(b.data, p...)
	if len(b.data) > b.highWater() {
		b.trim()
	}
}

// trim drops old bytes until at most limit remain, preferring to start the kept
// data just after a newline. If there is no newline in the kept window, it cuts
// at an arbitrary byte.
func (b *replayBuffer) trim() {
	if len(b.data) <= b.limit {
		return
	}
	drop := len(b.data) - b.limit
	cut := drop
	for i := drop - 1; i < len(b.data); i++ {
		if b.data[i] == '\n' {
			cut = i + 1
			break
		}
	}
	copy(b.data, b.data[cut:])
	b.data = b.data[:len(b.data)-cut]
}

// snapshot returns a copy of the retained bytes.
func (b *replayBuffer) snapshot() []byte {
	return append([]byte(nil), b.data...)
}
