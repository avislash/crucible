package gw

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

// deliveryAPI is a fake /v1/events endpoint. It can fail requests, block
// individual requests behind gates, and records delivered events.
type deliveryAPI struct {
	mu       sync.Mutex
	requests int
	events   []event.Event
	batches  []int
	status   func(requestNumber int) int
	// gate, when non-nil, returns the channel request n waits on before
	// responding. A nil channel responds immediately.
	gate func(requestNumber int) <-chan struct{}
	// entered, when non-nil, receives each request number as the handler
	// starts, before the request waits on its gate.
	entered chan int
	// notify is signalled after events are recorded so waiters can wake
	// without polling.
	notify chan struct{}
}

func newDeliveryAPI() *deliveryAPI {
	return &deliveryAPI{notify: make(chan struct{}, 1)}
}

func (a *deliveryAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	a.mu.Lock()
	a.requests++
	n := a.requests
	a.mu.Unlock()

	if a.entered != nil {
		select {
		case a.entered <- n:
		default:
		}
	}
	if a.gate != nil {
		if ch := a.gate(n); ch != nil {
			<-ch
		}
	}

	status := http.StatusOK
	if a.status != nil {
		status = a.status(n)
	}
	if status == http.StatusOK {
		var batch struct {
			Events []event.Event `json:"events"`
		}
		if json.Unmarshal(body, &batch) == nil {
			a.mu.Lock()
			a.events = append(a.events, batch.Events...)
			a.batches = append(a.batches, len(batch.Events))
			a.mu.Unlock()
			select {
			case a.notify <- struct{}{}:
			default:
			}
		}
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{}`)
}

func (a *deliveryAPI) requestCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests
}

func (a *deliveryAPI) snapshot() []event.Event {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]event.Event(nil), a.events...)
}

func (a *deliveryAPI) waitForCount(t *testing.T, n int, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if len(a.snapshot()) >= n {
			return
		}
		select {
		case <-a.notify:
		case <-timer.C:
			a.mu.Lock()
			kinds := make([]string, 0, len(a.events))
			nums := make([]any, 0, len(a.events))
			for _, ev := range a.events {
				kinds = append(kinds, string(ev.Kind))
				if ev.Kind == event.KindGap {
					nums = append(nums, "gap:"+fmt.Sprint(ev.Data["count"]))
				} else {
					nums = append(nums, ev.Data["n"])
				}
			}
			batches := append([]int(nil), a.batches...)
			a.mu.Unlock()
			t.Fatalf("timed out waiting for %d delivered events; got %d kinds=%v numbers=%v batchSizes=%v", n, len(kinds), kinds, nums, batches)
		}
	}
}

// waitEntered waits until request want has reached the handler and signalled
// entered. Earlier request numbers are consumed and ignored.
func waitEntered(t *testing.T, entered <-chan int, want int, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case n := <-entered:
			if n == want {
				return
			}
		case <-timer.C:
			t.Fatalf("delivery worker did not start request %d", want)
		}
	}
}

func deliveryTestEvent(n int) event.Event {
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(time.Now()),
		Machine: "hub",
		Session: "cc_test-session",
		Harness: "claude-code",
		Kind:    event.KindModelRequest,
		Source:  "gateway",
		Target:  "model",
		Data:    map[string]any{"n": n},
	}
}

func deliveredNumber(t *testing.T, ev event.Event) int {
	t.Helper()
	switch v := ev.Data["n"].(type) {
	case int:
		return v
	case float64:
		return int(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			t.Fatalf("event n = %v, want a number", v)
		}
		return int(n)
	default:
		t.Fatalf("event n = %v (%T), want a number", v, v)
		return 0
	}
}

func TestDeliveryRetriesInOrder(t *testing.T) {
	api := newDeliveryAPI()
	api.status = func(n int) int {
		if n <= 2 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	d := NewDelivery(DeliveryConfig{
		APIURL:     srv.URL,
		Token:      "test-machine-token",
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
	})
	t.Cleanup(d.Close)

	for i := 0; i < 5; i++ {
		d.Send(deliveryTestEvent(i))
	}
	api.waitForCount(t, 5, 2*time.Second)

	if got := api.requestCount(); got < 3 {
		t.Errorf("requests = %d, want at least 3 retries", got)
	}
	events := api.snapshot()
	if len(events) != 5 {
		t.Fatalf("delivered %d events, want 5", len(events))
	}
	for i, ev := range events {
		if got := deliveredNumber(t, ev); got != i {
			t.Errorf("event %d has n = %d; events arrived out of order", i, got)
		}
	}
}

func TestDeliveryOverflowSendsQueueGap(t *testing.T) {
	firstGate := make(chan struct{})
	secondGate := make(chan struct{})
	entered := make(chan int, 8)
	api := newDeliveryAPI()
	api.entered = entered
	api.gate = func(n int) <-chan struct{} {
		switch n {
		case 1:
			return firstGate
		case 2:
			return secondGate
		default:
			return nil
		}
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	d := NewDelivery(DeliveryConfig{
		APIURL:     srv.URL,
		Token:      "test-machine-token",
		QueueSize:  10,
		BatchSize:  4,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
	})
	t.Cleanup(d.Close)

	// Send is asynchronous, so the worker can take its first batch before all
	// four initial events are queued. Prime the worker with one event and let
	// it block on that POST while the four initial events are enqueued. The
	// next batch is then guaranteed to be exactly those four events.
	d.Send(deliveryTestEvent(-1))
	waitEntered(t, entered, 1, 10*time.Second)
	for i := 0; i < 4; i++ {
		d.Send(deliveryTestEvent(i))
	}
	close(firstGate)
	waitEntered(t, entered, 2, 10*time.Second)

	// The four initial events are in flight. Twenty more into a 10-event
	// queue leave the last ten queued and drop ten.
	for i := 0; i < 20; i++ {
		d.Send(deliveryTestEvent(100 + i))
	}
	close(secondGate)

	api.waitForCount(t, 16, 10*time.Second)
	events := api.snapshot()
	if len(events) != 16 {
		t.Fatalf("delivered %d events, want 16", len(events))
	}

	// Expect the priming event, the four in-flight events, one gap counting
	// ten drops, then the newest ten queued events in order.
	if got := deliveredNumber(t, events[0]); got != -1 {
		t.Errorf("events[0].n = %d, want the priming event -1", got)
	}
	for i := 0; i < 4; i++ {
		if got := deliveredNumber(t, events[1+i]); got != i {
			t.Errorf("events[%d].n = %d, want %d", 1+i, got, i)
		}
	}
	gap := events[5]
	if gap.Kind != event.KindGap {
		t.Fatalf("events[5] = %s, want a gap", gap.Kind)
	}
	if got := gap.Data["reason"]; got != "queue" {
		t.Errorf("gap reason = %v, want queue", got)
	}
	if got := eventNumber(t, gap.Data, "count"); got != 10 {
		t.Errorf("gap count = %d, want 10", got)
	}
	for i := 0; i < 10; i++ {
		if got := deliveredNumber(t, events[6+i]); got != 110+i {
			t.Errorf("events[%d].n = %d, want %d", 6+i, got, 110+i)
		}
	}
}

// TestDeliveryOverflowPartialBatchReportsAllDrops forces the interleaving
// that used to make TestDeliveryOverflowSendsQueueGap flaky: the worker takes
// a partial batch while more events are still being queued. Those extra events
// overflow the queue too, so the gap must report the true total, not just the
// drops counted before the partial batch started.
func TestDeliveryOverflowPartialBatchReportsAllDrops(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan int, 8)
	api := newDeliveryAPI()
	api.entered = entered
	api.gate = func(n int) <-chan struct{} {
		if n == 1 {
			return gate
		}
		return nil
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	d := NewDelivery(DeliveryConfig{
		APIURL:     srv.URL,
		Token:      "test-machine-token",
		QueueSize:  10,
		BatchSize:  4,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
	})
	t.Cleanup(d.Close)

	// The worker takes exactly this one event before the remaining sends; the
	// entered signal proves the first batch is already in flight.
	d.Send(deliveryTestEvent(0))
	waitEntered(t, entered, 1, 10*time.Second)

	// Twenty-three more events into a 10-event queue drop 13 and leave the
	// newest ten (110-119) queued.
	for i := 0; i < 3; i++ {
		d.Send(deliveryTestEvent(1 + i))
	}
	for i := 0; i < 20; i++ {
		d.Send(deliveryTestEvent(100 + i))
	}
	close(gate)

	api.waitForCount(t, 12, 10*time.Second)
	events := api.snapshot()
	if len(events) != 12 {
		t.Fatalf("delivered %d events, want 12", len(events))
	}

	if got := deliveredNumber(t, events[0]); got != 0 {
		t.Errorf("events[0].n = %d, want the in-flight event 0", got)
	}
	gap := events[1]
	if gap.Kind != event.KindGap {
		t.Fatalf("events[1] = %s, want a gap", gap.Kind)
	}
	if got := eventNumber(t, gap.Data, "count"); got != 13 {
		t.Errorf("gap count = %d, want 13", got)
	}
	for i := 0; i < 10; i++ {
		if got := deliveredNumber(t, events[2+i]); got != 110+i {
			t.Errorf("events[%d].n = %d, want %d", 2+i, got, 110+i)
		}
	}
}

// TestDeliveryGapCountsDropsDuringInFlightBatch covers drops that happen
// while a gap-carrying batch is on the wire. The gap already built reports
// the drops counted when it was taken; the new drops must be reported by a
// following gap instead of being cleared with the first one.
func TestDeliveryGapCountsDropsDuringInFlightBatch(t *testing.T) {
	firstGate := make(chan struct{})
	secondGate := make(chan struct{})
	entered := make(chan int, 8)
	api := newDeliveryAPI()
	api.entered = entered
	api.gate = func(n int) <-chan struct{} {
		switch n {
		case 1:
			return firstGate
		case 2:
			return secondGate
		default:
			return nil
		}
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	d := NewDelivery(DeliveryConfig{
		APIURL:     srv.URL,
		Token:      "test-machine-token",
		QueueSize:  10,
		BatchSize:  4,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
	})
	t.Cleanup(d.Close)

	// Prime the worker so the queue is frozen while the overflow is built.
	d.Send(deliveryTestEvent(-1))
	waitEntered(t, entered, 1, 10*time.Second)

	// Fifteen events into a 10-event queue drop 5; the newest ten (105-114)
	// remain.
	for i := 0; i < 15; i++ {
		d.Send(deliveryTestEvent(100 + i))
	}
	close(firstGate)
	// The next batch carries the gap for those five drops plus three events.
	waitEntered(t, entered, 2, 10*time.Second)

	// While that gap batch is in flight, five more events arrive. The queue
	// holds 108-114, so 108 and 109 are dropped (two more drops).
	for i := 0; i < 5; i++ {
		d.Send(deliveryTestEvent(115 + i))
	}
	close(secondGate)

	api.waitForCount(t, 16, 10*time.Second)
	events := api.snapshot()
	if len(events) != 16 {
		t.Fatalf("delivered %d events, want 16", len(events))
	}

	want := []any{
		-1,
		"gap:5", 105, 106, 107,
		"gap:2", 110, 111, 112,
		113, 114, 115, 116,
		117, 118, 119,
	}
	for i, w := range want {
		if s, ok := w.(string); ok {
			if events[i].Kind != event.KindGap {
				t.Errorf("events[%d] = %s, want a gap", i, events[i].Kind)
				continue
			}
			if got := fmt.Sprint("gap:", eventNumber(t, events[i].Data, "count")); got != s {
				t.Errorf("events[%d].gap count = %s, want %s", i, got, s)
			}
			continue
		}
		if got := deliveredNumber(t, events[i]); got != w.(int) {
			t.Errorf("events[%d].n = %d, want %d", i, got, w.(int))
		}
	}
}

// TestDeliveryConfigurationStatusKeepsAndRetries covers the statuses that mean
// the API is misconfigured for this gateway, notably 421 for a Host the API
// does not accept. Every event must be kept and retried, and the refusal must
// be logged once per change of state rather than once per attempt.
func TestDeliveryConfigurationStatusKeepsAndRetries(t *testing.T) {
	for _, status := range []int{
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusMisdirectedRequest,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			api := newDeliveryAPI()
			api.status = func(n int) int {
				if n <= 3 {
					return status
				}
				return http.StatusOK
			}
			srv := httptest.NewServer(api)
			t.Cleanup(srv.Close)

			logOut := &syncBuffer{}
			d := NewDelivery(DeliveryConfig{
				APIURL:     srv.URL,
				Token:      "test-machine-token",
				Log:        logOut,
				MinBackoff: 5 * time.Millisecond,
				MaxBackoff: 10 * time.Millisecond,
			})
			t.Cleanup(d.Close)

			d.Send(deliveryTestEvent(0))
			api.waitForCount(t, 1, 2*time.Second)
			if got := api.requestCount(); got < 4 {
				t.Errorf("requests = %d, want at least 4; status %d must keep retrying", got, status)
			}
			want := fmt.Sprintf("API refused the gateway's events: status %d; keeping them", status)
			if got := strings.Count(logOut.String(), want); got != 1 {
				t.Errorf("log has the refusal %d times, want once: %q", got, logOut.String())
			}
		})
	}
}

// TestDeliveryDropEmitsGap covers the per-batch statuses. The refused batch is
// dropped, but its loss is recorded as a gap event with the reason that fits
// ("hub-rejected") and the number of events that were lost.
func TestDeliveryDropEmitsGap(t *testing.T) {
	for _, status := range []int{
		http.StatusBadRequest,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			firstGate := make(chan struct{})
			entered := make(chan int, 8)
			api := newDeliveryAPI()
			api.entered = entered
			api.gate = func(n int) <-chan struct{} {
				if n == 1 {
					return firstGate
				}
				return nil
			}
			// The priming request succeeds; the request carrying the two events
			// under test is refused; the gap-only request succeeds.
			api.status = func(n int) int {
				if n == 2 {
					return status
				}
				return http.StatusOK
			}
			srv := httptest.NewServer(api)
			t.Cleanup(srv.Close)

			logOut := &syncBuffer{}
			d := NewDelivery(DeliveryConfig{
				APIURL:     srv.URL,
				Token:      "test-machine-token",
				Log:        logOut,
				MinBackoff: 5 * time.Millisecond,
				MaxBackoff: 10 * time.Millisecond,
			})
			t.Cleanup(d.Close)

			// Send is asynchronous, so the worker can take a batch before both
			// events are queued. If it did, the second event would not be in
			// the refused batch and would legitimately be delivered. Prime the
			// worker with one event and hold its POST in flight so both events
			// are queued before the refused batch is taken.
			d.Send(deliveryTestEvent(-1))
			waitEntered(t, entered, 1, 10*time.Second)
			d.Send(deliveryTestEvent(0))
			d.Send(deliveryTestEvent(1))
			close(firstGate)

			// The priming event is stored; the two-event batch is refused and
			// dropped; the next batch carries only the gap, which is stored.
			api.waitForCount(t, 2, 2*time.Second)
			events := api.snapshot()
			if len(events) != 2 {
				t.Fatalf("delivered %d events, want the priming event and the gap", len(events))
			}
			if got := deliveredNumber(t, events[0]); got != -1 {
				t.Errorf("events[0].n = %d, want the priming event -1", got)
			}
			gap := events[1]
			if gap.Kind != event.KindGap {
				t.Fatalf("delivered event kind = %s, want a gap", gap.Kind)
			}
			if got := gap.Data["reason"]; got != "hub-rejected" {
				t.Errorf("gap reason = %v, want hub-rejected", got)
			}
			if got := eventNumber(t, gap.Data, "count"); got != 2 {
				t.Errorf("gap count = %d, want 2", got)
			}
			want := fmt.Sprintf("event batch dropped: status %d", status)
			if !strings.Contains(logOut.String(), want) {
				t.Errorf("log = %q, want %q", logOut.String(), want)
			}
		})
	}
}

// TestDeliveryDropDoesNotTightLoop covers an API that refuses even a gap-only
// batch. The worker must keep the gap counts and back off instead of spinning
// on a batch it cannot deliver.
func TestDeliveryDropDoesNotTightLoop(t *testing.T) {
	api := newDeliveryAPI()
	api.status = func(int) int { return http.StatusBadRequest }
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	d := NewDelivery(DeliveryConfig{
		APIURL:     srv.URL,
		Token:      "test-machine-token",
		MinBackoff: 20 * time.Millisecond,
		MaxBackoff: 40 * time.Millisecond,
	})
	t.Cleanup(d.Close)

	d.Send(deliveryTestEvent(0))
	// Wait for the retry rather than measuring a fixed window. With a 20ms
	// first backoff, a tight loop would have issued hundreds of requests by the
	// time the second attempt is observed.
	deadline := time.Now().Add(2 * time.Second)
	for api.requestCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("delivery worker made %d request(s), want at least 2", api.requestCount())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := api.requestCount(); got > 8 {
		t.Errorf("requests = %d, want the worker to back off after a refused gap-only batch", got)
	}
	if got := len(api.snapshot()); got != 0 {
		t.Errorf("delivered %d events, want 0", got)
	}
}

// TestDeliveryClientIgnoresProxyEnvironment verifies that the default
// delivery client does not route events through HTTP_PROXY/HTTPS_PROXY.
func TestDeliveryClientIgnoresProxyEnvironment(t *testing.T) {
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(proxy.Close)

	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	d := NewDelivery(DeliveryConfig{
		APIURL:     "http://192.0.2.1:9",
		Token:      "test-machine-token",
		MinBackoff: 10 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
	})
	t.Cleanup(d.Close)

	transport, ok := d.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("delivery client transport = %T, want an *http.Transport with Proxy disabled", d.client.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("delivery client follows proxy environment variables; Proxy must be nil")
	}

	d.Send(deliveryTestEvent(0))
	time.Sleep(200 * time.Millisecond)
	if got := proxyHits.Load(); got != 0 {
		t.Fatalf("delivery sent %d request(s) through the environment proxy, want 0", got)
	}
}
