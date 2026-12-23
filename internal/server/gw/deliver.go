package gw

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/event"
)

const (
	// DefaultAPIURL is where the gateway sends events inside the Compose stack.
	DefaultAPIURL = "http://api:8800"
	// DefaultQueueSize bounds the events held in memory for delivery. Forwarding
	// never waits for the queue: on overflow the oldest event is dropped.
	DefaultQueueSize = 10000
	// DefaultBatchSize is the most events sent in one POST.
	DefaultBatchSize = 200
	// DefaultMinBackoff is the first delivery retry wait.
	DefaultMinBackoff = 500 * time.Millisecond
	// DefaultMaxBackoff caps delivery retry waits.
	DefaultMaxBackoff = 30 * time.Second
	// deliveryTimeout bounds one POST attempt.
	deliveryTimeout = 10 * time.Second
)

// DeliveryConfig configures a Delivery. Zero values use the defaults.
type DeliveryConfig struct {
	// APIURL is the hub API base URL, for example http://api:8800.
	APIURL string
	// Token is the gateway's own machine token. It is sent only to APIURL and
	// is never logged.
	Token string
	// Log receives failure lines without event content. Nil discards them.
	Log io.Writer
	// Client is the HTTP client. Nil uses a client with a timeout that does not
	// follow redirects and does not use environment proxies.
	Client *http.Client
	// QueueSize is the in-memory event cap. Zero means DefaultQueueSize.
	QueueSize int
	// BatchSize is the most events per POST. Zero means DefaultBatchSize.
	BatchSize int
	// MinBackoff and MaxBackoff bound retry waits. Zero uses the defaults.
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// Delivery is a bounded, asynchronous event queue that posts to /v1/events.
// Send never blocks the forwarding path. Dropped events are reported by gap
// events, one per reason: queue overflow uses "queue", and a batch the API
// refuses with a per-batch status uses "hub-rejected". Gaps are sent when
// delivery next succeeds.
type Delivery struct {
	apiURL     string
	token      string
	log        io.Writer
	client     *http.Client
	queueSize  int
	batchSize  int
	minBackoff time.Duration
	maxBackoff time.Duration
	now        func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	done   chan struct{}

	mu sync.Mutex
	// pending holds events not yet sent. dropped counts data events lost since
	// the last successful delivery, keyed by the gap reason that explains them.
	// gaps caches the gap event for each reason so a retry of a batch that may
	// already have been stored keeps the same event ID.
	pending []event.Event
	dropped map[string]int
	gaps    map[string]*event.Event
	// refusalStatus is the last non-success status reported to the log. It
	// makes a persistent configuration refusal log once per change of state.
	refusalStatus int
	backoff       time.Duration
}

// NewDelivery starts the delivery worker.
func NewDelivery(cfg DeliveryConfig) *Delivery {
	apiURL := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	queueSize := cfg.QueueSize
	if queueSize <= 0 {
		queueSize = DefaultQueueSize
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	minBackoff := cfg.MinBackoff
	if minBackoff <= 0 {
		minBackoff = DefaultMinBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff < minBackoff {
		maxBackoff = DefaultMaxBackoff
	}
	logOut := cfg.Log
	if logOut == nil {
		logOut = io.Discard
	}
	client := cfg.Client
	if client == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		client = &http.Client{
			Timeout:   deliveryTimeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	d := &Delivery{
		apiURL:     apiURL,
		token:      strings.TrimSpace(cfg.Token),
		log:        logOut,
		client:     client,
		queueSize:  queueSize,
		batchSize:  batchSize,
		minBackoff: minBackoff,
		maxBackoff: maxBackoff,
		now:        now,
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
		dropped:    make(map[string]int),
		gaps:       make(map[string]*event.Event),
		backoff:    minBackoff,
	}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	go d.run()
	return d
}

// Send queues one event. It never blocks; when the queue is full it drops the
// oldest event and counts it for the next gap.
func (d *Delivery) Send(ev event.Event) {
	d.mu.Lock()
	if len(d.pending) >= d.queueSize {
		d.pending = d.pending[1:]
		d.dropped["queue"]++
	}
	d.pending = append(d.pending, ev)
	d.mu.Unlock()

	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Close stops the worker and waits for it. It is safe to call once.
func (d *Delivery) Close() {
	d.cancel()
	<-d.done
}

func (d *Delivery) run() {
	defer close(d.done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-d.wake:
		case <-timer.C:
		}

		var retryAfter time.Duration
		for {
			delivered, wait, more := d.deliverOnce()
			if wait > 0 {
				retryAfter = wait
				break
			}
			if !delivered || !more {
				break
			}
		}
		if retryAfter > 0 {
			resetTimer(timer, retryAfter)
		} else {
			stopTimer(timer)
		}
	}
}

// resetTimer resets t, draining a value that already fired so the next wait is
// exactly d.
func resetTimer(t *time.Timer, d time.Duration) {
	stopTimer(t)
	t.Reset(d)
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

// deliverOnce attempts one batch. It returns whether anything was delivered,
// how long to wait before retrying (0 when there is nothing to retry), and
// whether more events remain.
func (d *Delivery) deliverOnce() (delivered bool, wait time.Duration, more bool) {
	d.mu.Lock()
	if len(d.pending) == 0 && len(d.dropped) == 0 {
		d.mu.Unlock()
		return false, 0, false
	}

	// Report every outstanding loss reason. The snapshot counts are the ones
	// this batch's gaps report; events can still be dropped while the batch is
	// in flight, so on success only this much may be cleared.
	reasons := make([]string, 0, len(d.dropped))
	for reason := range d.dropped {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	if len(reasons) > d.batchSize {
		reasons = reasons[:d.batchSize]
	}
	gapCounts := make(map[string]int, len(reasons))
	gaps := make([]event.Event, 0, len(reasons))
	for _, reason := range reasons {
		count := d.dropped[reason]
		gapCounts[reason] = count
		gaps = append(gaps, d.gapEventLocked(reason, count))
	}

	take := d.batchSize - len(gaps)
	if take < 0 {
		take = 0
	}
	if take > len(d.pending) {
		take = len(d.pending)
	}
	taken := append([]event.Event(nil), d.pending[:take]...)
	d.pending = d.pending[take:]
	d.mu.Unlock()

	batch := append(gaps, taken...)

	status, err := d.post(batch)
	switch {
	case err == nil && status >= 200 && status < 300:
		d.mu.Lock()
		for reason, count := range gapCounts {
			// Clear only the drops this gap reported; drops that happened
			// while the batch was in flight are still unreported. The gap
			// event itself was stored, so any remaining count needs a new
			// event with a new ID.
			d.dropped[reason] -= count
			delete(d.gaps, reason)
			if d.dropped[reason] <= 0 {
				delete(d.dropped, reason)
			}
		}
		d.refusalStatus = 0
		more = len(d.pending) > 0 || len(d.dropped) > 0
		d.backoff = d.minBackoff
		d.mu.Unlock()
		return true, 0, more

	case err != nil:
		// The request did not complete: keep the events and retry. Reinsert
		// the taken events at the front so order is preserved; the gaps are
		// regenerated from the still-pending counts.
		d.mu.Lock()
		d.pending = append(taken, d.pending...)
		d.refusalStatus = 0
		d.mu.Unlock()
		return false, d.nextBackoff(), true

	case configStatus(status):
		// The API will keep refusing every batch until it is configured to
		// accept this gateway (for example --allowed-host for the Host the
		// gateway sends). Keep the events and retry, and log the status once
		// per change of state so a persistent misconfiguration is visible
		// without flooding the log.
		d.mu.Lock()
		changed := d.refusalStatus != status
		d.refusalStatus = status
		d.pending = append(taken, d.pending...)
		d.mu.Unlock()
		if changed {
			d.logf("API refused the gateway's events: status %d; keeping them", status)
		}
		return false, d.nextBackoff(), true

	case dropStatus(status):
		// A 400/413/422 is specific to this batch (for example an event the
		// API cannot validate). Drop it and record the loss as a gap so the
		// hub still learns how many events were missing.
		d.mu.Lock()
		refused := len(taken)
		if refused > 0 {
			d.dropped["hub-rejected"] += refused
		}
		changed := d.refusalStatus != status
		d.refusalStatus = status
		more = len(d.pending) > 0 || len(d.dropped) > 0
		d.mu.Unlock()

		if refused > 0 || changed {
			d.logf("event batch dropped: status %d", status)
		}
		if refused == 0 && more {
			// Only gap events were refused. Keep their counts and retry later
			// rather than spinning on a batch that cannot shrink further.
			return false, d.nextBackoff(), true
		}
		return true, 0, more

	default:
		// Transport-independent transient failures (5xx, 408, 429, 3xx, and
		// anything else): keep the events and retry with backoff.
		d.mu.Lock()
		d.pending = append(taken, d.pending...)
		d.refusalStatus = 0
		d.mu.Unlock()
		return false, d.nextBackoff(), true
	}
}

// configStatus reports whether a status means the API is misconfigured for
// this gateway rather than a problem with one batch. These statuses are kept
// and retried until the configuration changes.
func configStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusMisdirectedRequest:
		return true
	}
	return false
}

// dropStatus reports whether a status is specific to one batch, so the batch
// is dropped and its loss recorded instead of retried forever.
func dropStatus(status int) bool {
	switch status {
	case http.StatusBadRequest,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// gapEventLocked returns the cached gap event for reason, updating its count.
func (d *Delivery) gapEventLocked(reason string, count int) event.Event {
	ev := d.gaps[reason]
	if ev == nil {
		ev = &event.Event{
			V:       event.Version,
			ID:      event.NewID(),
			TS:      event.NewTimestamp(d.now()),
			Machine: "hub",
			Harness: "claude-code",
			Kind:    event.KindGap,
			Source:  "gateway",
			Data:    map[string]any{"reason": reason, "count": count},
		}
		d.gaps[reason] = ev
	}
	ev.Data["count"] = count
	return *ev
}

func (d *Delivery) nextBackoff() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.backoff < d.minBackoff {
		d.backoff = d.minBackoff
	}
	wait := d.backoff
	d.backoff *= 2
	if d.backoff > d.maxBackoff {
		d.backoff = d.maxBackoff
	}
	return wait
}

// post sends one batch. A non-2xx status is returned with a nil error; a
// transport failure is returned as an error with status 0.
func (d *Delivery) post(batch []event.Event) (int, error) {
	body, err := json.Marshal(map[string]any{"events": batch})
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(d.ctx, deliveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.apiURL+"/v1/events", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.token)

	resp, err := d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func (d *Delivery) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(d.log, "gw: "+format+"\n", args...)
}
