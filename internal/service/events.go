package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avislash/crucible/internal/adapter/claude"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
	"github.com/avislash/crucible/internal/session"
)

const (
	// eventBatchSize is the queue length that triggers an immediate drain.
	eventBatchSize = 500
	// eventBatchInterval is the longest an event waits before a drain.
	eventBatchInterval = 50 * time.Millisecond
	// A follower's queue is bounded by its byte limit, not by a frame count.
	// publish can queue several batches in microseconds without waiting for
	// the follower, so a fixed frame buffer could drop a healthy follower that
	// was simply scheduled a little late. The byte limit remains the memory
	// bound for a follower that is really stuck.
	// followerNoticeTimeout bounds writing the final notice to a slow
	// follower before its connection is closed.
	followerNoticeTimeout = 100 * time.Millisecond
	// eventsWriteTimeout bounds writing an ack or an event frame.
	eventsWriteTimeout = 5 * time.Second
	// hookNameLogLimit bounds a hook event name copied into a log line.
	hookNameLogLimit = 64
	// hookFrameBuffer bounds the raw hook frames waiting for the ordered
	// worker. The in-flight byte limiter is the real memory bound.
	hookFrameBuffer = 64
	// targetLimit bounds an event's target string.
	targetLimit = 128
	// storeTimeout bounds one sink write. The sink is never given a cancelled
	// context: a service shutdown must not lose an already-acked batch.
	storeTimeout = 30 * time.Second
	// hookTimeSkew is how far a hook-supplied time may differ from the
	// service clock before it is clamped.
	hookTimeSkew = 5 * time.Minute
	// truncatedFieldScan bounds how much of a truncated hook payload is
	// searched for its session ID and hook event name.
	truncatedFieldScan = 64 << 10
	// requestLimitThreshold exempts small frames from the in-flight limiter.
	requestLimitThreshold int64 = 1 << 20
	// requestChunkSize is how much of a large frame is reserved at a time.
	requestChunkSize = 64 << 10

	// Defaults for Config limits.
	defaultRequestByteLimit   int64 = 128 << 20
	defaultRequestReadTimeout       = 2 * time.Second
	defaultFollowerByteLimit  int64 = 16 << 20
	defaultQueueMaxEvents           = 100_000
	defaultQueueMaxBytes      int64 = 256 << 20
)

// errRequestBytes is returned when a new request would exceed the in-flight
// byte limit. The connection is closed without reading the request body.
var errRequestBytes = errors.New("events: in-flight request bytes limit exceeded")

// convertHook is a seam for tests that need to force an event that fails
// validation.
var convertHook = claude.Convert

// convertTruncatedHook is a seam for tests that need to force the truncated
// conversion to fail or to return an invalid event.
var convertTruncatedHook = claude.ConvertTruncated

// encodeQueuedEvent is a seam for the queue-lock test.
var encodeQueuedEvent = encodeEvent

// testEnqueuePanic is a seam for the enqueue-panic deadlock test. It runs while
// the queue lock is held.
var testEnqueuePanic func()

// byteLimiter bounds memory used by request bodies across all connections.
type byteLimiter struct {
	mu   sync.Mutex
	used int64
	max  int64
}

func newByteLimiter(limit int64) *byteLimiter {
	if limit <= 0 {
		limit = defaultRequestByteLimit
	}
	return &byteLimiter{max: limit}
}

func (l *byteLimiter) acquire(n int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.used+n > l.max {
		return false
	}
	l.used += n
	return true
}

func (l *byteLimiter) release(n int64) {
	if n == 0 {
		return
	}
	l.mu.Lock()
	l.used -= n
	if l.used < 0 {
		l.used = 0
	}
	l.mu.Unlock()
}

// Sink stores a batch of events. The service calls it from the queue drainer,
// outside the hook path. A later task replaces the no-op implementation with
// the SQLite outbox without changing the hook or the socket protocol.
type Sink interface {
	Store(ctx context.Context, batch []event.Event) error
}

// discardSink is the Sink used until the outbox exists.
type discardSink struct{}

// Store implements Sink.
func (discardSink) Store(context.Context, []event.Event) error { return nil }

// hookFrame is one raw hook frame waiting for the ordered worker. bytes is the
// frame payload size held against the in-flight limit until processing ends.
type hookFrame struct {
	payload []byte
	bytes   int64
}

// queuedEvent is one pending event, its encoded follower representation and
// the full encoded size used for the queue memory bound. For an oversized
// event data is the placeholder while event keeps the full payload for the
// sink.
type queuedEvent struct {
	event       event.Event
	data        []byte
	size        int64
	placeholder bool // data is a small placeholder; event is the full event
}

// gapRecord accumulates losses between drains. It is kept outside pending so
// gap events are never themselves dropped or counted as lost.
type gapRecord struct {
	reason  string
	count   int
	first   time.Time
	last    time.Time
	session string
	machine string
	harness string
	source  string
}

func (g *gapRecord) add(e event.Event) {
	if g.count == 0 {
		g.reason = "queue"
		g.session = e.Session
		g.machine = e.Machine
		g.harness = e.Harness
		g.source = e.Source
		g.first = e.TS.Time
	}
	g.count++
	g.last = e.TS.Time
}

func (g *gapRecord) addRefusal(now time.Time, machine string) {
	if g.count == 0 {
		g.reason = "limit"
		// A refused hook was never read, so there is no session to attribute
		// the loss to. Gap events are the one kind allowed to be sessionless
		// (encoded as JSON null).
		g.session = ""
		g.machine = machine
		g.harness = "crucible"
		g.source = "crucible"
		g.first = now
	}
	g.count++
	g.last = now
}

// addIncomplete counts one hook frame that started but did not arrive whole,
// usually because the hook's deadline cut the write short. The event never
// reached the queue, so it is recorded as a loss rather than vanishing.
func (g *gapRecord) addIncomplete(now time.Time, machine string) {
	g.addLoss("incomplete", now, machine, "")
}

// addLoss counts one loss that never produced an event. A late note may name a
// crucible session; a rejected or shutdown drop cannot be attributed.
//
// Losses are merged into one record, so the record can only keep a session when
// every loss names the same one. A later loss that names a different session
// (including none) makes the record machine-level. Loss times can arrive out of
// order (a late note carries the hook's time), so first is the minimum and last
// the maximum time seen, never simply the first and most recent loss.
func (g *gapRecord) addLoss(reason string, now time.Time, machine, session string) {
	if g.count == 0 {
		g.reason = reason
		g.session = session
		g.machine = machine
		g.harness = "crucible"
		g.source = "crucible"
		g.first = now
		g.last = now
	} else {
		if g.session != session {
			g.session = ""
		}
		if now.Before(g.first) {
			g.first = now
		}
		if now.After(g.last) {
			g.last = now
		}
	}
	g.count++
}

// eventQueue buffers converted events, drains them in batches, and publishes
// them to live followers.
type eventQueue struct {
	mu            sync.Mutex
	pending       []queuedEvent
	pendingBytes  int64
	queueGap      gapRecord
	limitGap      gapRecord
	incompleteGap gapRecord
	lateGap       gapRecord
	rejectedGap   gapRecord
	shutdownGap   gapRecord
	maxEvents     int
	maxBytes      int64
	followers     map[*follower]struct{}
	notify        chan struct{}
	workerDone    chan struct{}
	flushDone     chan struct{}
	log           io.Writer
	sink          Sink
}

func newEventQueue(log io.Writer, sink Sink, maxEvents int, maxBytes int64) *eventQueue {
	if maxEvents <= 0 {
		maxEvents = defaultQueueMaxEvents
	}
	if maxBytes <= 0 {
		maxBytes = defaultQueueMaxBytes
	}
	return &eventQueue{
		maxEvents:  maxEvents,
		maxBytes:   maxBytes,
		followers:  make(map[*follower]struct{}),
		notify:     make(chan struct{}, 1),
		workerDone: make(chan struct{}),
		flushDone:  make(chan struct{}),
		log:        log,
		sink:       sink,
	}
}

// enqueue assigns an ID under the queue lock, validates the event, encodes it
// once and appends it. Assigning the ID here keeps IDs in queue order even when
// callers race. It never blocks on followers or the store.
func (q *eventQueue) enqueue(e event.Event) error {
	var validateErr error
	q.withLock(func() {
		e.ID = event.NewID()
		if testEnqueuePanic != nil {
			testEnqueuePanic()
		}
		validateErr = e.Validate()
	})
	if validateErr != nil {
		return validateErr
	}

	fullData, err := encodeQueuedEvent(e)
	if err != nil {
		return err
	}
	size := int64(len(fullData))
	data := fullData
	if len(fullData) > hook.MaxHookPayload {
		placeholder := e
		placeholder.Data = map[string]any{
			"omitted": "too large",
			"bytes":   len(fullData),
		}
		data, err = encodeQueuedEvent(placeholder)
		if err != nil {
			return err
		}
		q.logf("events: event %s is too large (%d bytes); sending a placeholder", e.ID, len(fullData))
	}

	q.withLock(func() {
		q.pending = append(q.pending, queuedEvent{
			event:       e,
			data:        data,
			size:        size,
			placeholder: len(fullData) > hook.MaxHookPayload,
		})
		q.pendingBytes += size
		q.dropOldestLocked()
		if len(q.pending) >= eventBatchSize {
			q.notifyLocked()
		}
	})
	return nil
}

// withLock runs f under the queue lock and always releases the lock, including
// when f panics. The panic still propagates to the caller's recover handler,
// which is then free to take the lock itself.
func (q *eventQueue) withLock(f func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	f()
}

// dropOldestLocked discards the oldest pending events when the queue is over
// its count or byte limit and merges them into the running queue gap. The gap
// itself lives outside pending and is emitted once at the next drain.
func (q *eventQueue) dropOldestLocked() {
	dropped := 0
	for len(q.pending) > 0 && (len(q.pending) > q.maxEvents || q.pendingBytes > q.maxBytes) {
		oldest := q.pending[0]
		q.pending[0] = queuedEvent{}
		q.pending = q.pending[1:]
		q.pendingBytes -= oldest.size
		q.queueGap.add(oldest.event)
		dropped++
	}
	if dropped > 0 {
		q.logf("events: dropped %d pending events (queue limit, %d total)", dropped, q.queueGap.count)
	}
}

// addLimitRefusal counts one hook refused by the in-flight limiter. The loss
// is merged into the running limit gap and emitted at the next drain.
func (q *eventQueue) addLimitRefusal(machine string, now time.Time) {
	q.mu.Lock()
	q.limitGap.addRefusal(now, machine)
	q.mu.Unlock()
}

// addIncomplete counts one cut-off hook frame as a loss.
func (q *eventQueue) addIncomplete(machine string, now time.Time) {
	q.mu.Lock()
	q.incompleteGap.addIncomplete(now, machine)
	q.mu.Unlock()
}

// addLate counts one hook that gave up before writing any byte of its frame and
// sent a late note. when is the note's start time when it is trustworthy, and
// session is the note's crucible session when it names one.
func (q *eventQueue) addLate(when time.Time, machine, session string) {
	q.mu.Lock()
	q.lateGap.addLoss("late", when, machine, session)
	q.mu.Unlock()
}

// addRejected counts one acked or fully read hook frame the service dropped.
func (q *eventQueue) addRejected(machine string, now time.Time) {
	q.mu.Lock()
	q.rejectedGap.addLoss("rejected", now, machine, "")
	q.mu.Unlock()
}

// addShutdown counts one fully read hook frame dropped because the service was
// stopping. It is flushed by the queue's final drain.
func (q *eventQueue) addShutdown(machine string, now time.Time) {
	q.mu.Lock()
	q.shutdownGap.addLoss("shutdown", now, machine, "")
	q.mu.Unlock()
}

func gapEvent(g gapRecord) event.Event {
	return event.Event{
		V: event.Version,
		// Always a new ID: reusing a dropped event's ID would let a hub that
		// already saw that event discard the gap as a duplicate.
		ID:      event.NewID(),
		TS:      event.NewTimestamp(time.Now()),
		Machine: g.machine,
		Session: g.session,
		Harness: g.harness,
		Kind:    event.KindGap,
		Source:  g.source,
		Data: map[string]any{
			"dropped": g.count,
			"from":    event.NewTimestamp(g.first),
			"to":      event.NewTimestamp(g.last),
			"reason":  g.reason,
		},
	}
}

// repairGapEvent makes a gap event built from bad metadata valid while keeping
// its loss count and time range. It is used only after validation failed.
func repairGapEvent(ge event.Event) event.Event {
	if ge.V != event.Version {
		ge.V = event.Version
	}
	if ge.Kind != event.KindGap {
		ge.Kind = event.KindGap
	}
	if !strings.HasPrefix(ge.ID, "evt_") || len(ge.ID) != len("evt_")+26 {
		ge.ID = event.NewID()
	}
	if ge.TS.IsZero() {
		ge.TS = event.NewTimestamp(time.Now())
	}
	if ge.Machine == "" {
		ge.Machine = "unknown"
	}
	if ge.Harness == "" {
		ge.Harness = "crucible"
	}
	if ge.Source == "" {
		ge.Source = "crucible"
	}
	if ge.Session != "" && !validGapSession(ge.Session) {
		// A gap is allowed to be sessionless when the losses cannot be
		// attributed, so dropping an invalid session is safe.
		ge.Session = ""
	}
	if ge.Data == nil {
		ge.Data = map[string]any{}
	}
	if reason, ok := ge.Data["reason"].(string); !ok || !event.ValidGapReason(reason) {
		ge.Data["reason"] = "rejected"
	}
	return ge
}

// validGapSession reports whether s is a well-formed crucible or Claude
// session identifier.
func validGapSession(s string) bool {
	switch {
	case strings.HasPrefix(s, "cs_"):
		return event.ValidCrucibleID(strings.TrimPrefix(s, "cs_"))
	case strings.HasPrefix(s, "cc_"):
		return event.ValidClaudeSessionID(strings.TrimPrefix(s, "cc_"))
	default:
		return false
	}
}

// fallbackMachine keeps a repaired gap valid when the source event had no
// machine name.
func fallbackMachine(machine string) string {
	if machine == "" {
		return "unknown"
	}
	return machine
}

func (q *eventQueue) notifyLocked() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *eventQueue) addFollower(f *follower) {
	q.mu.Lock()
	q.followers[f] = struct{}{}
	q.mu.Unlock()
}

func (q *eventQueue) removeFollower(f *follower) {
	q.mu.Lock()
	delete(q.followers, f)
	q.mu.Unlock()
}

// run drains the queue until ctx is cancelled.
func (q *eventQueue) run(ctx context.Context) {
	ticker := time.NewTicker(eventBatchInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// The worker drains acked frames after the event handlers finish;
			// flush only after it has enqueued them.
			<-q.workerDone
			q.flush(context.Background())
			close(q.flushDone)
			return
		case <-ticker.C:
		case <-q.notify:
		}
		q.flush(ctx)
	}
}

// flush takes batches of up to eventBatchSize events, stores each batch and
// publishes it in order.
func (q *eventQueue) flush(ctx context.Context) {
	for {
		q.mu.Lock()
		var gaps []gapRecord
		if q.queueGap.count > 0 {
			gaps = append(gaps, q.queueGap)
			q.queueGap = gapRecord{}
		}
		if q.limitGap.count > 0 {
			gaps = append(gaps, q.limitGap)
			q.limitGap = gapRecord{}
		}
		if q.incompleteGap.count > 0 {
			gaps = append(gaps, q.incompleteGap)
			q.incompleteGap = gapRecord{}
		}
		if q.lateGap.count > 0 {
			gaps = append(gaps, q.lateGap)
			q.lateGap = gapRecord{}
		}
		if q.rejectedGap.count > 0 {
			gaps = append(gaps, q.rejectedGap)
			q.rejectedGap = gapRecord{}
		}
		if q.shutdownGap.count > 0 {
			gaps = append(gaps, q.shutdownGap)
			q.shutdownGap = gapRecord{}
		}
		if len(q.pending) == 0 && len(gaps) == 0 {
			q.mu.Unlock()
			return
		}

		maxPending := eventBatchSize - len(gaps)
		if maxPending < 0 {
			maxPending = 0
		}
		n := len(q.pending)
		if n > maxPending {
			n = maxPending
		}
		pending := make([]queuedEvent, n)
		copy(pending, q.pending[:n])
		var batchBytes int64
		for i := 0; i < n; i++ {
			batchBytes += pending[i].size
			// Clear the copied prefix so its event data can be collected; the
			// underlying array stays reachable through q.pending[n:].
			q.pending[i] = queuedEvent{}
		}
		q.pending = q.pending[n:]
		q.pendingBytes -= batchBytes
		q.mu.Unlock()

		// Encode gap events outside the queue lock, then place them ahead of
		// the surviving events.
		batch := make([]queuedEvent, 0, len(gaps)+n)
		for _, g := range gaps {
			ge := gapEvent(g)
			if err := ge.Validate(); err != nil {
				// A gap record built from bad metadata must not silently
				// vanish: repair the fields validation rejects, keeping the
				// loss count and time range.
				q.logf("events: invalid gap event: %v", err)
				ge = repairGapEvent(ge)
				if err := ge.Validate(); err != nil {
					q.logf("events: cannot repair gap event: %v", err)
					// Last resort: fold the loss into the rejected gap so it
					// is still reported on a later flush.
					q.mu.Lock()
					q.rejectedGap.addLoss("rejected", ge.TS.Time, fallbackMachine(ge.Machine), "")
					q.mu.Unlock()
					continue
				}
			}
			data, err := encodeQueuedEvent(ge)
			if err != nil {
				q.logf("events: encode gap event: %v", err)
				continue
			}
			batch = append(batch, queuedEvent{event: ge, data: data, size: int64(len(data))})
		}
		// Assign IDs at drain time, gap first and survivors after, so ID order
		// matches store order. The enqueue-time IDs are never published.
		for i := range pending {
			oldID := pending[i].event.ID
			pending[i].event.ID = event.NewID()
			display := pending[i].event
			if pending[i].placeholder {
				display.Data = map[string]any{
					"omitted": "too large",
					"bytes":   pending[i].size,
				}
			}
			data, err := encodeQueuedEvent(display)
			if err != nil {
				q.logf("events: encode event: %v", err)
				pending[i].event.ID = oldID
				continue
			}
			pending[i].data = data
			if !pending[i].placeholder {
				pending[i].size = int64(len(data))
			}
		}
		batch = append(batch, pending...)

		events := make([]event.Event, len(batch))
		for i := range batch {
			events[i] = batch[i].event
		}
		if err := storeBatch(ctx, q.sink, events); err != nil {
			q.logf("events: store batch: %v", err)
		}
		q.publish(batch)

		if len(batch) < eventBatchSize {
			return
		}
	}
}

// storeBatch writes one batch to the sink. The sink never sees a cancelled
// context: if the service is shutting down, an already-acked batch must still
// be stored. A bounded timeout keeps a stuck sink from holding shutdown forever.
func storeBatch(ctx context.Context, sink Sink, events []event.Event) error {
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	return sink.Store(storeCtx, events)
}

// publish sends each encoded event to every follower without blocking. A
// follower whose frame buffer or byte budget overflows is removed and dropped
// with a final notice.
func (q *eventQueue) publish(batch []queuedEvent) {
	for _, qe := range batch {
		q.mu.Lock()
		if len(q.followers) == 0 {
			q.mu.Unlock()
			continue
		}
		for f := range q.followers {
			if !f.trySend(hook.FrameEvent, qe.data) {
				delete(q.followers, f)
				go f.drop()
			}
		}
		q.mu.Unlock()
	}
}

func (q *eventQueue) logf(format string, args ...any) {
	if q.log == nil {
		return
	}
	_, _ = fmt.Fprintf(q.log, "service: "+format+"\n", args...)
}

func encodeEvent(e event.Event) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// followerConn is the connection operations a follower needs. It is an
// interface so tests can use a connection whose writes block.
type followerConn interface {
	SetWriteDeadline(time.Time) error
	Write([]byte) (int, error)
	Close() error
}

type frame struct {
	op      byte
	payload []byte
}

// follower is one live `crucible events --follow` connection.
type follower struct {
	conn         followerConn
	mu           sync.Mutex
	queue        []frame
	wake         chan struct{}
	writeMu      sync.Mutex
	dropped      atomic.Bool
	shuttingDown atomic.Bool
	queuedBytes  atomic.Int64
	byteLimit    int64
	closeOnce    sync.Once
	done         chan struct{}
}

func newFollower(conn followerConn, byteLimit int64) *follower {
	if byteLimit <= 0 {
		byteLimit = defaultFollowerByteLimit
	}
	// One maximum event must always fit, otherwise a single large event would
	// drop every follower as "too slow".
	if byteLimit < hook.MaxFrameSize {
		byteLimit = hook.MaxFrameSize
	}
	return &follower{
		conn:      conn,
		wake:      make(chan struct{}, 1),
		byteLimit: byteLimit,
		done:      make(chan struct{}),
	}
}

// trySend queues one frame if the follower is under its byte budget. It never
// blocks and is not limited by a frame count, so a short burst of batches
// cannot drop a follower that is keeping up.
func (f *follower) trySend(op byte, payload []byte) bool {
	n := int64(len(payload))
	if f.queuedBytes.Add(n) > f.byteLimit {
		f.queuedBytes.Add(-n)
		return false
	}
	f.mu.Lock()
	f.queue = append(f.queue, frame{op: op, payload: payload})
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
	return true
}

// run writes queued frames until the follower is stopped.
func (f *follower) run() {
	for {
		select {
		case <-f.done:
			return
		case <-f.wake:
		}

		for {
			select {
			case <-f.done:
				return
			default:
			}

			f.mu.Lock()
			if len(f.queue) == 0 {
				f.queue = nil
				f.mu.Unlock()
				break
			}
			fr := f.queue[0]
			f.queue[0] = frame{}
			f.queue = f.queue[1:]
			f.mu.Unlock()

			err := f.write(fr.op, fr.payload)
			f.queuedBytes.Add(-int64(len(fr.payload)))
			if err != nil {
				// drop and shutdown are responsible for closing when they are
				// writing a final notice through a blocked writer.
				if !f.dropped.Load() && !f.shuttingDown.Load() {
					f.stop()
				}
				return
			}
		}
	}
}

func (f *follower) write(op byte, payload []byte) error {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	return hook.WriteFrame(f.conn, op, payload)
}

// drop writes a final notice, unblocking a writer stuck on a slow client, and
// closes the connection.
func (f *follower) drop() {
	f.dropped.Store(true)
	if err := f.conn.SetWriteDeadline(time.Now().Add(followerNoticeTimeout)); err != nil {
		// Without a deadline the writer could stay blocked forever.
		f.stop()
		return
	}
	f.writeMu.Lock()
	_ = hook.WriteFrame(f.conn, hook.FrameNotice, []byte("dropped: follower is too slow"))
	f.writeMu.Unlock()
	f.stop()
}

// shutdown writes a normal service-stopped notice. The caller then stops the
// follower. The shuttingDown flag keeps a writer unblocked by the notice's
// deadline from closing the connection before the notice is written.
func (f *follower) shutdown(message string) {
	f.shuttingDown.Store(true)
	_ = f.conn.SetWriteDeadline(time.Now().Add(followerNoticeTimeout))
	f.writeMu.Lock()
	_ = hook.WriteFrame(f.conn, hook.FrameNotice, []byte(message))
	f.writeMu.Unlock()
}

func (f *follower) stop() {
	f.closeOnce.Do(func() {
		_ = f.conn.Close()
		close(f.done)
	})
}

// serveEvents accepts connections on the events socket until it is closed.
func (s *Service) serveEvents(ctx context.Context, ln *net.UnixListener, q *eventQueue) {
	s.acceptLoop(ctx, ln, "events: ", func(conn net.Conn) {
		s.handleEventsConn(ctx, conn, q)
	}, &s.eventsWG)
}

// handleEventsConn reads one request frame and dispatches it. A hook frame is
// acked as soon as it has been read and size-checked, then handed to the one
// ordered worker; conversion and redaction never delay the hook.
func (s *Service) handleEventsConn(ctx context.Context, conn net.Conn, q *eventQueue) {
	defer func() { _ = conn.Close() }()

	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}
	if err := s.checkPeer(uc); err != nil {
		s.logf("events: refused connection: %v", err)
		// Drain briefly so a client that already wrote its frame sees a clean
		// EOF instead of a reset caused by unread data. No frame is parsed.
		_ = conn.SetReadDeadline(time.Now().Add(followerNoticeTimeout))
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(s.requestReadTimeout)); err != nil {
		s.logf("events: set read deadline: %v", err)
		return
	}

	op, payload, reserved, started, err := hook.ReadFrameChunkedByOp(conn, eventsMaxPayload, requestLimitThreshold, requestChunkSize, func(n int64) error {
		if !s.requestBytes.acquire(n) {
			return errRequestBytes
		}
		return nil
	})
	if err != nil {
		if reserved > 0 {
			s.requestBytes.release(reserved)
		}
		switch {
		case errors.Is(err, errRequestBytes) && op == hook.FrameHook:
			q.addLimitRefusal(s.machine, time.Now())
			s.logf("events: refused hook over the in-flight byte limit")
		case op == hook.FrameLate && errors.Is(err, hook.ErrFrameTooLarge):
			// The frame type's cap is checked from the header, so an oversized
			// late note is refused before its body is read.
			s.logf("events: late note too large")
		case started && op == hook.FrameHook && !errors.Is(err, hook.ErrFrameTooLarge):
			// The hook started a frame but its deadline cut the write short.
			// Record one loss so it is not silent; a connection that sent no
			// bytes never starts a frame and is not counted.
			q.addIncomplete(s.machine, time.Now())
			s.logf("events: incomplete hook frame: %v", err)
		default:
			s.logf("events: read frame: %v", err)
		}
		return
	}

	switch op {
	case hook.FrameHook:
		// Put the frame in the ordered worker's channel first, then ack, so a
		// later hook cannot be acked before this frame is queued.
		//
		// Try the send without blocking first. The worker keeps draining after
		// the context is cancelled, so when the channel has room the frame can
		// still be processed. A plain select would choose at random between a
		// ready send and a done context and drop frames the worker could drain.
		select {
		case s.hookFrames <- hookFrame{payload: payload, bytes: reserved}:
			_ = writeAck(conn)
			return
		default:
		}
		select {
		case s.hookFrames <- hookFrame{payload: payload, bytes: reserved}:
			_ = writeAck(conn)
		case <-ctx.Done():
			s.requestBytes.release(reserved)
			// The channel is full and the service is stopping, so the frame
			// cannot be queued. Record it rather than losing it silently.
			q.addShutdown(s.machine, time.Now())
			s.logf("events: dropped a hook frame during shutdown")
		}
	case hook.FrameLate:
		s.requestBytes.release(reserved)
		s.handleLate(payload, q)
	case hook.FrameFollow:
		s.requestBytes.release(reserved)
		s.handleFollow(ctx, uc, q)
	default:
		s.requestBytes.release(reserved)
		s.logf("events: unknown frame op %d", op)
	}
}

// eventsMaxPayload returns the payload cap for one frame type. A late note is
// tiny, so its limit is applied from the header rather than after a full read.
func eventsMaxPayload(op byte) uint32 {
	if op == hook.FrameLate {
		return hook.MaxLatePayload
	}
	return hook.MaxHookPayload
}

// handleLate records one late note as a gap. Nothing is acked: the hook does not
// wait for a reply. An oversize or malformed note is logged without contents.
func (s *Service) handleLate(payload []byte, q *eventQueue) {
	if len(payload) > hook.MaxLatePayload {
		s.logf("events: late note too large (%d bytes)", len(payload))
		return
	}
	note, err := hook.DecodeLateNote(payload)
	if err != nil {
		s.logf("events: malformed late note")
		return
	}

	now := time.Now()
	when := now
	if note.Time != "" {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, note.Time); parseErr == nil {
			if absDuration(parsed.Sub(now)) <= hookTimeSkew {
				when = parsed
			}
		}
	}
	session := ""
	if event.ValidCrucibleID(note.CrucibleSessionID) {
		session = event.CrucibleSession(note.CrucibleSessionID)
	}
	q.addLate(when, s.machine, session)
}

// runHookWorker converts and enqueues hook frames in arrival order. It is the
// only producer of hook events, so IDs and queue order agree.
func (s *Service) runHookWorker(ctx context.Context, q *eventQueue) {
	for {
		select {
		case <-ctx.Done():
			// Keep consuming while the event handlers finish sending, then
			// drain every frame that was already accepted before the final
			// flush. Acked events must not vanish.
			for {
				select {
				case fr := <-s.hookFrames:
					s.processHookFrame(fr.payload, q)
					s.requestBytes.release(fr.bytes)
				case <-s.handlersDone:
					for {
						select {
						case fr := <-s.hookFrames:
							s.processHookFrame(fr.payload, q)
							s.requestBytes.release(fr.bytes)
						default:
							close(q.workerDone)
							return
						}
					}
				}
			}
		case fr := <-s.hookFrames:
			s.processHookFrame(fr.payload, q)
			s.requestBytes.release(fr.bytes)
		}
	}
}

// processHookFrame converts, redacts, timestamps and enqueues one hook report.
// Every failure is logged without payload contents.
func (s *Service) processHookFrame(payload []byte, q *eventQueue) {
	defer func() {
		if recover() != nil {
			s.logf("events: hook processing panicked")
			q.addRejected(s.machine, time.Now())
		}
	}()

	meta, raw, err := hook.DecodeHookPayload(payload)
	if err != nil {
		// The decoder's error can quote metadata bytes; log only the reason.
		s.logf("events: malformed hook payload")
		q.addRejected(s.machine, time.Now())
		return
	}

	now := time.Now()
	hookTime := now
	originalHookTime := ""
	clamped := false
	if meta.Time != "" {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, meta.Time); parseErr == nil {
			hookTime = parsed
			originalHookTime = meta.Time
			if absDuration(hookTime.Sub(now)) > hookTimeSkew {
				hookTime = now
				clamped = true
			}
		}
	}

	if meta.Truncated {
		s.processTruncatedHook(raw, meta, hookTime, originalHookTime, clamped, q)
		return
	}

	harnessPID := 0
	if event.ValidCrucibleID(meta.CrucibleSessionID) {
		harnessPID = s.harnessPID(meta.CrucibleSessionID)
	}

	result, err := convertHook(raw, claude.Context{
		CrucibleSessionID: meta.CrucibleSessionID,
		HarnessPID:        harnessPID,
		Ancestors:         meta.Ancestors,
		Now:               hookTime,
	})
	if err != nil {
		name := hookNameForLog(result.HookEventName)
		if name == "" {
			name = "unknown"
		}
		s.logf("events: %s hook conversion failed: %v", name, err)
		q.addRejected(s.machine, time.Now())
		return
	}
	if result.Ignored {
		// A hook type crucible deliberately does not record is not a loss.
		s.logf("events: ignored %s hook: %s", hookNameForLog(result.HookEventName), result.Reason)
		return
	}

	ev := result.Event
	event.Redact(ev.Data)
	ev.Target = capTarget(ev.Target)
	ev.TS = event.NewTimestamp(hookTime)
	ev.Machine = s.machine
	if clamped && originalHookTime != "" {
		if ev.Data == nil {
			ev.Data = map[string]any{}
		}
		ev.Data["hook_time"] = originalHookTime
	}
	if err := q.enqueue(*ev); err != nil {
		s.logf("events: invalid %s event: %v", hookNameForLog(result.HookEventName), err)
		q.addRejected(s.machine, time.Now())
	}
}

// processTruncatedHook queues a minimal event when the truncated payload's
// first bytes still contain a safe session ID and a known hook event name.
// Otherwise it logs the loss.
func (s *Service) processTruncatedHook(raw []byte, meta hook.Payload, hookTime time.Time, originalHookTime string, clamped bool, q *eventQueue) {
	claudeSessionID, hookName := extractTruncatedFields(raw)
	if claudeSessionID == "" || hookName == "" {
		s.logf("events: hook input truncated; dropping")
		q.addRejected(s.machine, time.Now())
		return
	}

	harnessPID := 0
	if event.ValidCrucibleID(meta.CrucibleSessionID) {
		harnessPID = s.harnessPID(meta.CrucibleSessionID)
	}

	result, err := convertTruncatedHook(raw, claudeSessionID, hookName, claude.Context{
		CrucibleSessionID: meta.CrucibleSessionID,
		HarnessPID:        harnessPID,
		Ancestors:         meta.Ancestors,
		Now:               hookTime,
	})
	if err != nil {
		s.logf("events: truncated %s hook conversion failed: %v", hookNameForLog(hookName), err)
		q.addRejected(s.machine, time.Now())
		return
	}
	if result.Ignored {
		s.logf("events: ignored truncated %s hook: %s", hookNameForLog(hookName), result.Reason)
		return
	}

	ev := result.Event
	event.Redact(ev.Data)
	ev.Target = capTarget(ev.Target)
	ev.TS = event.NewTimestamp(hookTime)
	ev.Machine = s.machine
	if clamped && originalHookTime != "" {
		if ev.Data == nil {
			ev.Data = map[string]any{}
		}
		ev.Data["hook_time"] = originalHookTime
	}
	if err := q.enqueue(*ev); err != nil {
		s.logf("events: invalid truncated %s event: %v", hookNameForLog(hookName), err)
		q.addRejected(s.machine, time.Now())
		return
	}
	s.logf("events: hook input truncated; queued a minimal %s event", hookNameForLog(hookName))
}

// extractTruncatedFields reads only top-level session_id and hook_event_name
// from a truncated hook payload. A streaming decoder skips nested values
// instead of regex-scanning, so a nested tool_input cannot supply the session
// or hook name. The scan is bounded; if a nested value is too large to skip
// safely, the fields found so far are returned (possibly none) and the caller
// logs the loss.
func extractTruncatedFields(raw []byte) (claudeSessionID, hookName string) {
	dec := json.NewDecoder(io.LimitReader(bytes.NewReader(raw), truncatedFieldScan))
	tok, err := dec.Token()
	if err != nil {
		return "", ""
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return "", ""
	}

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return claudeSessionID, hookName
		}
		key, ok := keyTok.(string)
		if !ok {
			return claudeSessionID, hookName
		}
		switch key {
		case "session_id":
			var value string
			if err := dec.Decode(&value); err != nil {
				return claudeSessionID, hookName
			}
			claudeSessionID = value
		case "hook_event_name":
			var value string
			if err := dec.Decode(&value); err != nil {
				return claudeSessionID, hookName
			}
			hookName = value
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return claudeSessionID, hookName
			}
		}
		if claudeSessionID != "" && hookName != "" {
			return claudeSessionID, hookName
		}
	}
	return claudeSessionID, hookName
}

// handleFollow registers a follower and streams events until the client
// disconnects or the service stops. On a normal service stop it sends one
// notice so the client can exit 0; an unexpected end has no notice.
func (s *Service) handleFollow(ctx context.Context, conn *net.UnixConn, q *eventQueue) {
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		s.logf("events: clear read deadline: %v", err)
		return
	}

	f := newFollower(conn, s.followerByteLimit)
	q.addFollower(f)
	go f.run()

	// The client sends nothing after its follow frame, so a read returning is
	// how a disconnect is noticed even when no events are flowing.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		var b [1]byte
		_, _ = conn.Read(b[:])
	}()

	select {
	case <-readDone:
	case <-f.done:
	case <-ctx.Done():
		f.shutdown("service stopped")
	}
	q.removeFollower(f)
	f.stop()
}

// hookNameForLog sanitizes and caps a hook event name, then redacts it, before
// it reaches a log line. Capping first bounds the redaction work.
func hookNameForLog(name string) string {
	return event.RedactString(sanitizeCapped(name, hookNameLogLimit))
}

// capTarget redacts and then caps an event target to targetLimit bytes without
// splitting a UTF-8 rune.
func capTarget(target string) string {
	return sanitizeCapped(event.RedactString(target), targetLimit)
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func writeAck(conn net.Conn) error {
	if err := conn.SetWriteDeadline(time.Now().Add(eventsWriteTimeout)); err != nil {
		return err
	}
	_, err := conn.Write([]byte{hook.Ack})
	return err
}

// harnessPID returns the hosted session's harness PID, reading the session
// metadata on a cache miss. Metadata may appear after the session starts, so a
// zero result is not cached.
func (s *Service) harnessPID(sessionID string) int {
	s.harnessPIDMu.Lock()
	cached := s.harnessPIDs[sessionID]
	s.harnessPIDMu.Unlock()
	if cached > 0 {
		return cached
	}

	pid := s.readHarnessPID(sessionID)
	if pid > 0 {
		s.harnessPIDMu.Lock()
		s.harnessPIDs[sessionID] = pid
		s.harnessPIDMu.Unlock()
	}
	return pid
}

func (s *Service) readHarnessPID(sessionID string) int {
	if !event.ValidCrucibleID(sessionID) {
		return 0
	}
	path := filepath.Join(s.runtimeDir, "sessions", sessionID+".json")
	data, err := os.ReadFile(path) // #nosec G304 -- sessionID is validated 16 lowercase hex
	if err != nil {
		return 0
	}
	var meta session.Meta
	if err := json.Unmarshal(data, &meta); err != nil {
		return 0
	}
	return meta.HarnessPID
}
