package outbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/event"
)

const (
	// DefaultInitialBackoff is the first retry delay when the hub is
	// unreachable.
	DefaultInitialBackoff = time.Second
	// DefaultMaxBackoff caps the retry delay.
	DefaultMaxBackoff = 30 * time.Second
	// DefaultMaxBodyBytes caps one request body. A single larger event is still
	// sent alone.
	DefaultMaxBodyBytes int64 = 8 << 20
	// rejectAfterAttempts is how many per-event permanent 4xx replies one event
	// may get before it is replaced with a gap.
	rejectAfterAttempts = 5
	// forwardLogInterval rate-limits persistent forwarder failures.
	forwardLogInterval = 10 * time.Second
)

// ForwarderConfig configures RunForwarder. Zero values use the defaults.
type ForwarderConfig struct {
	// BatchSize is the most events considered in one request.
	BatchSize int
	// MaxBodyBytes caps the encoded request body. Zero means 8 MiB.
	MaxBodyBytes int64
	// InitialBackoff is the first retry delay. Zero means 1s.
	InitialBackoff time.Duration
	// MaxBackoff caps the retry delay. Zero means 30s.
	MaxBackoff time.Duration
	// Log receives one line per failure. Nil discards them.
	Log io.Writer
	// Rand returns a value in [0, 1) for jitter. Nil uses the global source.
	Rand func() float64
	// Sleep waits for d or until ctx is cancelled. Nil uses a timer. Tests use
	// it to observe the backoff sequence.
	Sleep func(ctx context.Context, d time.Duration) bool
}

type sendResult struct {
	ackedSeq int64
	rejected bool
}

// statusClass groups hub replies by what the forwarder should do.
type statusClass int

const (
	// perEvent replies mean one event in the batch is bad: halve the batch to
	// isolate it, then count attempts and eventually replace it with a gap.
	perEvent statusClass = iota
	// config replies mean the hub address, credentials, or route are wrong.
	// Retry with backoff; never delete an event.
	config
	// retry replies are transient. Retry with backoff; never delete an event.
	retry
)

func classifyStatus(code int) statusClass {
	switch code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return perEvent
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
		return config
	}
	if code == http.StatusRequestTimeout || code == http.StatusTooManyRequests ||
		code >= 500 || (code >= 300 && code < 400) {
		return retry
	}
	if code >= 400 && code < 500 {
		return config
	}
	return config
}

// RunForwarder sends stored events to hub in order until ctx is cancelled.
//
// Delivery is at-least-once: an event is deleted only after the hub confirms
// it, so a crash or a timeout between Send and Ack sends it again. Events are
// never skipped or reordered. While the hub is unreachable the forwarder backs
// off from 1s, doubling, capped at 30s, with jitter.
func (o *Outbox) RunForwarder(ctx context.Context, hub Hub, cfg ForwarderConfig) {
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultForwardBatch
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	initial := cfg.InitialBackoff
	if initial <= 0 {
		initial = DefaultInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}
	if maxBackoff < initial {
		maxBackoff = initial
	}
	log := cfg.Log
	if log == nil {
		log = io.Discard
	}
	random := cfg.Rand
	if random == nil {
		random = rand.Float64
	}
	sleep := cfg.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}

	logf := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		// Errors from the outbox and HTTP hub already carry an "outbox: "
		// prefix. Strip it so the line has exactly one prefix.
		for strings.HasPrefix(msg, "outbox: ") {
			msg = strings.TrimPrefix(msg, "outbox: ")
		}
		_, _ = fmt.Fprintf(log, "outbox: forwarder: %s\n", msg)
	}
	var logMu sync.Mutex
	var lastLog time.Time
	logfLimited := func(format string, args ...any) {
		logMu.Lock()
		now := time.Now()
		if now.Sub(lastLog) < forwardLogInterval {
			logMu.Unlock()
			return
		}
		lastLog = now
		logMu.Unlock()
		logf(format, args...)
	}

	// Attempts are keyed by sequence, so trimming a row also makes its entry
	// prunable. Entries are dropped when the first remaining row passes them.
	rejectAttempts := make(map[int64]int)
	var after int64
	backoff := initial
	for {
		if ctx.Err() != nil {
			return
		}

		records, err := o.NextBatch(after, batchSize, maxBody)
		if err != nil {
			logfLimited("%v", err)
			if !sleep(ctx, jitter(backoff, random)) {
				return
			}
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}
		if len(records) == 0 {
			clear(rejectAttempts)
			select {
			case <-ctx.Done():
				return
			case <-o.notify:
			}
			continue
		}
		firstSeq := records[0].Seq
		pruneRejectAttempts(rejectAttempts, firstSeq)
		if o.onPrune != nil {
			o.onPrune(len(rejectAttempts))
		}

		// The whole fetched batch is in flight until it is acked, rejected, or
		// failed. A trim must not count these rows as lost while the hub may
		// still accept them.
		o.setInflight(firstSeq, records[len(records)-1].Seq)

		badIndex := -1
		for i, record := range records {
			if record.Err != nil {
				badIndex = i
				break
			}
		}
		if badIndex == 0 {
			// A row that cannot be decoded is replaced with a gap at its own
			// sequence. Do not advance past it: the gap is delivered next.
			err := o.Reject(ctx, records[0].Seq, records[0].Event, "corrupt")
			o.clearInflight()
			if o.onCorruptReject != nil {
				o.onCorruptReject()
			}
			if err != nil {
				logfLimited("%v", err)
				if !sleep(ctx, jitter(backoff, random)) {
					return
				}
				backoff = nextBackoff(backoff, maxBackoff)
			}
			continue
		}

		send := records
		if badIndex > 0 {
			send = records[:badIndex]
		}
		result := o.sendBatch(ctx, hub, send, rejectAttempts, logfLimited)
		o.clearInflight()
		switch {
		case result.ackedSeq > 0:
			after = result.ackedSeq
			backoff = initial
		case result.rejected:
			// The rejected event was replaced by a gap at its sequence; the gap
			// is fetched and delivered next, so after stays where it is.
		default:
			if !sleep(ctx, jitter(backoff, random)) {
				return
			}
			backoff = nextBackoff(backoff, maxBackoff)
		}
	}
}

// sendBatch sends a prefix of records. It builds the request body from the
// bytes NextBatch already encoded, halves the batch on a per-event 4xx, and
// after five per-event 4xx replies for one non-gap event replaces it with a
// gap. Configuration and transient failures back off without deleting
// anything; a gap rejected by the hub is never deleted.
func (o *Outbox) sendBatch(ctx context.Context, hub Hub, records []wireRecord, rejectAttempts map[int64]int, logf func(string, ...any)) sendResult {
	if len(records) == 0 {
		return sendResult{}
	}

	for {
		body := buildBody(records)
		seqByID := make(map[string]int64, len(records))
		for _, record := range records {
			seqByID[record.Event.ID] = record.Seq
		}

		acked, err := hub.Send(ctx, body)

		if err == nil {
			seq, ok := seqByID[acked]
			if !ok {
				// The hub named an event outside the batch. Count it as a failed
				// attempt (the caller backs off) and delete nothing.
				logf("hub acked an event not in the batch: %q", acked)
				return sendResult{}
			}
			if err := o.Ack(seq); err != nil {
				logf("%v", err)
				return sendResult{}
			}
			for eventSeq := range rejectAttempts {
				if eventSeq <= seq {
					delete(rejectAttempts, eventSeq)
				}
			}
			return sendResult{ackedSeq: seq}
		}

		var statusErr *HubStatusError
		if !errors.As(err, &statusErr) {
			logf("%v", err)
			return sendResult{}
		}
		switch classifyStatus(statusErr.StatusCode) {
		case config, retry:
			logf("%v", err)
			return sendResult{}
		}

		// Per-event 4xx: shrink until one event remains so the bad event is
		// isolated.
		if len(records) > 1 {
			records = records[:len(records)/2]
			continue
		}
		if records[0].Event.Kind == event.KindGap {
			// A gap row is the record of a loss. Never delete it because the
			// hub rejected it; keep it and retry.
			logf("%v", err)
			return sendResult{}
		}
		seq := records[0].Seq
		rejectAttempts[seq]++
		if rejectAttempts[seq] < rejectAfterAttempts {
			logf("%v", err)
			return sendResult{}
		}
		if rejectErr := o.Reject(ctx, seq, records[0].Event, "hub-rejected"); rejectErr != nil {
			logf("%v", rejectErr)
			return sendResult{}
		}
		delete(rejectAttempts, seq)
		return sendResult{rejected: true}
	}
}

// buildBody assembles the hub request from the encoded events. The records'
// Encoded bytes are copied once; NextBatch bounded them so the body fits
// maxBody unless a single event is larger.
func buildBody(records []wireRecord) []byte {
	size := len(`{"events":[]}`)
	for i, record := range records {
		size += len(record.Encoded)
		if i > 0 {
			size++ // comma
		}
	}
	body := make([]byte, 0, size)
	body = append(body, `{"events":[`...)
	for i, record := range records {
		if i > 0 {
			body = append(body, ',')
		}
		body = append(body, record.Encoded...)
	}
	body = append(body, `]}`...)
	return body
}

// pruneRejectAttempts drops counts for sequences the trim or ack has already
// removed, so a long-running forwarder does not accumulate stale entries.
func pruneRejectAttempts(attempts map[int64]int, firstSeq int64) {
	for seq := range attempts {
		if seq < firstSeq {
			delete(attempts, seq)
		}
	}
}

func nextBackoff(current, maximum time.Duration) time.Duration {
	next := current * 2
	if next > maximum || next < current {
		return maximum
	}
	return next
}

// jitter returns a delay in [0.5*base, base]. Full jitter would sometimes pick
// a near-zero delay and turn a retry loop into a busy loop.
func jitter(base time.Duration, random func() float64) time.Duration {
	r := random()
	if r < 0 {
		r = 0
	}
	if r >= 1 {
		r = 1 - 1e-9
	}
	return time.Duration(float64(base) * (0.5 + 0.5*r))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		d = time.Millisecond
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
