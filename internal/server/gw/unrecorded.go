package gw

import (
	"bytes"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/store"
)

// recordingCause explains why a model call was not recorded. The labels are
// short fixed strings; the machine token is never one of them.
type recordingCause string

const (
	// RecordingCauseMissingToken means the request carried no machine token.
	RecordingCauseMissingToken = "missing_token"
	// RecordingCauseInvalidToken means the token matched no machine.
	RecordingCauseInvalidToken = "invalid_token"
	// RecordingCauseRevoked means the token belonged to a revoked machine.
	RecordingCauseRevoked = "revoked"
	// RecordingCauseInternalToken means the token is an internal hub service's.
	RecordingCauseInternalToken = "internal_token"
	// RecordingCauseLookupError means the token lookup was unavailable or failed.
	RecordingCauseLookupError = "lookup_error"
)

const (
	// gapReasonUnrecorded is the gap reason for a forwarded model call the
	// gateway could not record.
	gapReasonUnrecorded = "unrecorded"

	// gapRateWindow is the shortest interval between two unrecorded gap events
	// for the same (cause, Claude session).
	gapRateWindow = 60 * time.Second
	// gapCoalesce is a short debounce that folds a burst of calls into one gap
	// event with a count, while the 60 s rate window bounds the event rate.
	gapCoalesce = 500 * time.Millisecond
	// gapLogInterval is how often the per-cause counts are logged.
	gapLogInterval = time.Minute
)

func machineName(m store.Machine) string {
	if m.Machine != "" {
		return m.Machine
	}
	return m.Name
}

// unrecordedRequest captures enough of a request body, on the side, to report
// metadata for a call the gateway forwards without recording. The forwarded
// bytes are never changed or delayed.
type unrecordedRequest struct {
	cause           recordingCause
	machine         store.Machine
	claudeSessionID string
	session         string
	capture         requestCapture
}

func newUnrecordedRequest(cause recordingCause, machine store.Machine, headerSession string) *unrecordedRequest {
	u := &unrecordedRequest{
		cause:   cause,
		machine: machine,
	}
	if id := strings.TrimSpace(headerSession); event.ValidClaudeSessionID(id) {
		u.claudeSessionID = id
		u.session = event.ClaudeSession(id)
	}
	return u
}

// captureTee copies request bytes into a bounded side buffer while returning
// every byte unchanged.
type captureTee struct {
	io.ReadCloser
	capture *requestCapture
}

func (t *captureTee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		t.capture.add(p[:n])
	}
	return n, err
}

type requestCapture struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	total     int64
	truncated bool
}

func (c *requestCapture) add(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total += int64(len(p))
	if c.truncated {
		return
	}
	remaining := maxSideBytes - c.buf.Len()
	if len(p) <= remaining {
		_, _ = c.buf.Write(p)
		return
	}
	if remaining > 0 {
		_, _ = c.buf.Write(p[:remaining])
	}
	c.truncated = true
}

func (c *requestCapture) snapshot() ([]byte, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...), c.total
}

// finish emits the gap event from a side goroutine so the forwarding path
// never waits for the body parse or the sink.
func (u *unrecordedRequest) finish(g *gapTracker) {
	go u.emit(g)
}

func (u *unrecordedRequest) emit(g *gapTracker) {
	defer func() { _ = recover() }()
	body, total := u.capture.snapshot()
	p, parsed := parseRequestBodyChecked(body)
	sample := gapSample{
		cause:           u.cause,
		machine:         machineName(u.machine),
		session:         u.session,
		claudeSessionID: u.claudeSessionID,
		requestBytes:    total,
	}
	if parsed {
		sample.hasClass = true
		sample.class = classify(p)
		if p.Model != "" {
			sample.model = p.Model
		}
	}
	g.record(sample)
}

type gapKey struct {
	cause   recordingCause
	session string
}

type gapSample struct {
	cause           recordingCause
	machine         string
	session         string
	claudeSessionID string
	model           string
	class           string
	hasClass        bool
	requestBytes    int64
}

type gapPending struct {
	sample gapSample
	count  int
}

type gapKeyState struct {
	lastEmit time.Time
	pending  *gapPending
	timer    *time.Timer
}

// gapTracker folds unrecorded calls per (cause, Claude session) into at most
// one gap event per rate window, and logs counts per cause once per minute.
type gapTracker struct {
	sink Sink
	log  io.Writer

	window      time.Duration
	coalesce    time.Duration
	logInterval time.Duration

	mu        sync.Mutex
	states    map[gapKey]*gapKeyState
	logCounts map[string]int
	logTimer  *time.Timer
}

func newGapTracker(sink Sink, log io.Writer) *gapTracker {
	if log == nil {
		log = io.Discard
	}
	return &gapTracker{
		sink:        sink,
		log:         log,
		window:      gapRateWindow,
		coalesce:    gapCoalesce,
		logInterval: gapLogInterval,
		states:      make(map[gapKey]*gapKeyState),
		logCounts:   make(map[string]int),
	}
}

func (g *gapTracker) record(sample gapSample) {
	if g == nil || g.sink == nil {
		return
	}
	now := time.Now()
	key := gapKey{cause: sample.cause, session: sample.session}

	g.mu.Lock()
	st := g.states[key]
	if st == nil {
		st = &gapKeyState{}
		g.states[key] = st
	}
	if st.pending == nil {
		st.pending = &gapPending{sample: sample, count: 1}
		target := now.Add(g.coalesce)
		if !st.lastEmit.IsZero() {
			if allowed := st.lastEmit.Add(g.window); target.Before(allowed) {
				target = allowed
			}
		}
		delay := time.Until(target)
		if delay < 0 {
			delay = 0
		}
		st.timer = time.AfterFunc(delay, func() { g.flushKey(key) })
	} else {
		st.pending.count++
	}
	g.logCounts[string(sample.cause)]++
	if g.logTimer == nil {
		g.logTimer = time.AfterFunc(g.logInterval, g.flushLog)
	}
	g.mu.Unlock()
}

func (g *gapTracker) flushKey(key gapKey) {
	g.mu.Lock()
	st := g.states[key]
	if st == nil || st.pending == nil {
		g.mu.Unlock()
		return
	}
	pending := st.pending
	st.pending = nil
	st.timer = nil
	st.lastEmit = time.Now()
	g.mu.Unlock()

	ev := buildUnrecordedGapEvent(pending.sample, pending.count)
	if ev.Validate() != nil {
		return
	}
	g.sink.Send(ev)
}

func (g *gapTracker) flushLog() {
	g.mu.Lock()
	counts := g.logCounts
	g.logCounts = make(map[string]int)
	g.logTimer = nil
	g.mu.Unlock()
	if len(counts) == 0 {
		return
	}
	causes := make([]string, 0, len(counts))
	for cause := range counts {
		causes = append(causes, cause)
	}
	sort.Strings(causes)
	var b strings.Builder
	for i, cause := range causes {
		if i > 0 {
			b.WriteByte(' ')
		}
		_, _ = fmt.Fprintf(&b, "%s=%d", cause, counts[cause])
	}
	_, _ = fmt.Fprintf(g.log, "gw: unrecorded model calls in the last minute: %s\n", b.String())
}

func buildUnrecordedGapEvent(sample gapSample, count int) event.Event {
	data := map[string]any{
		"reason":        gapReasonUnrecorded,
		"cause":         string(sample.cause),
		"count":         count,
		"request_bytes": sample.requestBytes,
	}
	if sample.model != "" {
		data["model"] = sample.model
	}
	if sample.hasClass {
		data["class"] = sample.class
	}
	if sample.claudeSessionID != "" {
		data["claude_session_id"] = sample.claudeSessionID
	}
	machine := sample.machine
	if machine == "" {
		machine = "unknown"
	}
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(time.Now()),
		Machine: machine,
		Session: sample.session,
		Harness: "claude-code",
		Kind:    event.KindGap,
		Source:  "gateway",
		Data:    data,
	}
}
