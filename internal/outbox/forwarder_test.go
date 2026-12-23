package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

// fakeHTTPHub is a controllable hub served by httptest on 127.0.0.1. It can be
// turned off and on, fail requests, ack only part of a batch, reject a batch
// with 413, reject one event with 4xx, and records every event it receives.
type fakeHTTPHub struct {
	server *httptest.Server

	mu          sync.Mutex
	on          bool
	fail        bool
	statusCode  int
	statusLeft  int
	rejectID    string
	fail413Over int
	ackFraction float64
	received    []event.Event
	attempts    int
	maxBody     int64
}

func newFakeHTTPHub(t *testing.T) *fakeHTTPHub {
	t.Helper()
	h := &fakeHTTPHub{on: true}
	h.server = httptest.NewServer(http.HandlerFunc(h.handle))
	t.Cleanup(h.server.Close)
	return h
}

func (h *fakeHTTPHub) handle(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.attempts++
	on, fail, code, left := h.on, h.fail, h.statusCode, h.statusLeft
	rejectID, fail413Over, fraction := h.rejectID, h.fail413Over, h.ackFraction
	if code != 0 && left > 0 {
		h.statusLeft--
	}
	h.mu.Unlock()

	if !on {
		http.Error(w, "hub is off", http.StatusServiceUnavailable)
		return
	}
	if fail {
		http.Error(w, "hub failed", http.StatusInternalServerError)
		return
	}
	if code != 0 && left > 0 {
		http.Error(w, "temporary failure", code)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/events" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var body struct {
		Events []event.Event `json:"events"`
	}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if fail413Over > 0 && len(body.Events) > fail413Over {
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		return
	}
	if rejectID != "" {
		for _, ev := range body.Events {
			if ev.ID == rejectID {
				http.Error(w, "rejected", http.StatusBadRequest)
				return
			}
		}
	}

	h.mu.Lock()
	h.received = append(h.received, body.Events...)
	if int64(len(bodyBytes)) > h.maxBody {
		h.maxBody = int64(len(bodyBytes))
	}
	h.mu.Unlock()

	if len(body.Events) == 0 {
		http.Error(w, "empty batch", http.StatusBadRequest)
		return
	}
	if fraction <= 0 || fraction > 1 {
		fraction = 1
	}
	n := int(math.Ceil(float64(len(body.Events)) * fraction))
	if n < 1 {
		n = 1
	}
	if n > len(body.Events) {
		n = len(body.Events)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"acked": body.Events[n-1].ID})
}

func (h *fakeHTTPHub) setOn(on bool) {
	h.mu.Lock()
	h.on = on
	h.mu.Unlock()
}

func (h *fakeHTTPHub) setFail(fail bool) {
	h.mu.Lock()
	h.fail = fail
	h.mu.Unlock()
}

func (h *fakeHTTPHub) setStatus(code, count int) {
	h.mu.Lock()
	h.statusCode = code
	h.statusLeft = count
	h.mu.Unlock()
}

func (h *fakeHTTPHub) setRejectID(id string) {
	h.mu.Lock()
	h.rejectID = id
	h.mu.Unlock()
}

func (h *fakeHTTPHub) setFail413Over(n int) {
	h.mu.Lock()
	h.fail413Over = n
	h.mu.Unlock()
}

func (h *fakeHTTPHub) setAckFraction(fraction float64) {
	h.mu.Lock()
	h.ackFraction = fraction
	h.mu.Unlock()
}

func (h *fakeHTTPHub) attemptCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.attempts
}

func (h *fakeHTTPHub) maxBodyBytes() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.maxBody
}

func (h *fakeHTTPHub) receivedEvents() []event.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]event.Event(nil), h.received...)
}

func (h *fakeHTTPHub) hub(t *testing.T) Hub {
	t.Helper()
	hub, err := NewHTTPHub(h.server.URL, 2*time.Second)
	if err != nil {
		t.Fatalf("NewHTTPHub(%q): %v", h.server.URL, err)
	}
	return hub
}

func startForwarder(t *testing.T, ob *Outbox, hub Hub, cfg ForwarderConfig) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ob.RunForwarder(ctx, hub, cfg)
		close(done)
	}()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("forwarder did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func dedupIDs(events []event.Event) []string {
	seen := make(map[string]struct{}, len(events))
	ids := make([]string, 0, len(events))
	for _, ev := range events {
		if _, ok := seen[ev.ID]; ok {
			continue
		}
		seen[ev.ID] = struct{}{}
		ids = append(ids, ev.ID)
	}
	return ids
}

func storeEvents(t *testing.T, ob *Outbox, events []event.Event) {
	t.Helper()
	if err := ob.Store(context.Background(), events); err != nil {
		t.Fatalf("Store: %v", err)
	}
}

func makeEvents(count int) []event.Event {
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	events := make([]event.Event, 0, count)
	for i := 0; i < count; i++ {
		events = append(events, testEvent(now.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": fmt.Sprintf("p%d", i)}))
	}
	return events
}

func TestForwarderDeliversInOrderWhenHubReturns(t *testing.T) {
	ob := newTestOutbox(t, nil)
	stored := makeEvents(5)
	storeEvents(t, ob, stored[:2])
	storeEvents(t, ob, stored[2:])

	fake := newFakeHTTPHub(t)
	fake.setOn(false)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      2,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})

	// Wait for the first attempt instead of guessing how long the forwarder
	// takes to start; a fixed sleep is too short on a loaded machine.
	waitFor(t, 5*time.Second, "the forwarder to try the hub while it is off", func() bool {
		return fake.attemptCount() > 0
	})
	if got := len(fake.receivedEvents()); got != 0 {
		t.Fatalf("hub received %d events while off", got)
	}

	fake.setOn(true)
	waitFor(t, 3*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	requireIDs(t, "forwarded", dedupIDs(fake.receivedEvents()), eventIDs(stored))
	if got := len(fake.receivedEvents()); got < len(stored) {
		t.Errorf("hub received %d events, want at least %d", got, len(stored))
	}
}

func TestForwarderResendsAfterPartialAck(t *testing.T) {
	ob := newTestOutbox(t, nil)
	stored := makeEvents(4)
	storeEvents(t, ob, stored)

	fake := newFakeHTTPHub(t)
	fake.setAckFraction(0.5)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      4,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})

	waitFor(t, 3*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	received := fake.receivedEvents()
	requireIDs(t, "forwarded", dedupIDs(received), eventIDs(stored))
	if len(received) <= len(stored) {
		t.Errorf("hub received %d events; a partial ack should have re-sent some", len(received))
	}

	counts := make(map[string]int, len(received))
	for _, ev := range received {
		counts[ev.ID]++
	}
	duplicates := 0
	for _, n := range counts {
		if n > 1 {
			duplicates += n - 1
		}
	}
	if duplicates == 0 {
		t.Error("no duplicate deliveries after a partial ack")
	}
}

func TestForwarderBacksOffOnServerErrors(t *testing.T) {
	ob := newTestOutbox(t, nil)
	stored := makeEvents(1)
	storeEvents(t, ob, stored)

	fake := newFakeHTTPHub(t)
	fake.setFail(true)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: 20 * time.Millisecond,
		MaxBackoff:     80 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})

	// Wait for the retry rather than sleeping for a fixed window: under load
	// the forwarder can need longer than 200 ms to make its second attempt.
	waitFor(t, 5*time.Second, "the forwarder to retry after a server error", func() bool {
		return fake.attemptCount() >= 2
	})
	if attempts := fake.attemptCount(); attempts > 20 {
		t.Fatalf("forwarder made %d attempts; that is a busy loop", attempts)
	}

	fake.setFail(false)
	waitFor(t, 3*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()
}

func TestForwarderExpandsCompressedPayloads(t *testing.T) {
	ob := newTestOutbox(t, nil)
	prompt := strings.Repeat("a", 100<<10)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": prompt})
	storeEvents(t, ob, []event.Event{ev})

	fake := newFakeHTTPHub(t)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 3*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	received := fake.receivedEvents()
	if len(received) != 1 {
		t.Fatalf("hub received %d events, want 1", len(received))
	}
	if got, _ := received[0].Data["prompt"].(string); got != prompt {
		t.Errorf("hub received a %d-byte prompt, want %d", len(got), len(prompt))
	}
}

func TestHTTPHubReportsServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	}))
	defer srv.Close()

	hub, err := NewHTTPHub(srv.URL, 2*time.Second)
	if err != nil {
		t.Fatalf("NewHTTPHub: %v", err)
	}
	_, err = hub.Send(context.Background(), encodeEventsBody(t, []event.Event{testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})}))
	if err == nil {
		t.Fatal("Send accepted an HTTP 500 reply")
	}
	if strings.Contains(err.Error(), "upstream failure") {
		t.Errorf("Send error quotes the response body: %v", err)
	}
}

func TestNewHTTPHubAddressRules(t *testing.T) {
	good := map[string]string{
		"http://localhost:8080":         "http://localhost:8080/v1/events",
		"http://127.0.0.1:8080":         "http://127.0.0.1:8080/v1/events",
		"http://[::1]:8080":             "http://[::1]:8080/v1/events",
		"https://hub.example.com":       "https://hub.example.com/v1/events",
		"https://hub.example.com/base/": "https://hub.example.com/base/v1/events",
	}
	for address, wantEndpoint := range good {
		hub, err := NewHTTPHub(address, time.Second)
		if err != nil {
			t.Errorf("NewHTTPHub(%q) = %v, want nil", address, err)
			continue
		}
		if hub.endpoint != wantEndpoint {
			t.Errorf("NewHTTPHub(%q) endpoint = %q, want %q", address, hub.endpoint, wantEndpoint)
		}
	}

	bad := []string{
		"http://example.com",
		"http://192.168.0.1:8080",
		"ftp://localhost",
		"localhost:8080",
		"",
		"https://",
	}
	for _, address := range bad {
		if _, err := NewHTTPHub(address, time.Second); err == nil {
			t.Errorf("NewHTTPHub(%q) accepted an unsafe or invalid address", address)
		}
	}
}

func TestHTTPHubDoesNotFollowRedirects(t *testing.T) {
	var mu sync.Mutex
	bHits := 0
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		bHits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer serverB.Close()
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, serverB.URL+"/v1/events", http.StatusTemporaryRedirect)
	}))
	defer serverA.Close()

	hub, err := NewHTTPHub(serverA.URL, 2*time.Second)
	if err != nil {
		t.Fatalf("NewHTTPHub: %v", err)
	}
	_, err = hub.Send(context.Background(), encodeEventsBody(t, []event.Event{testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})}))
	if err == nil {
		t.Fatal("Send followed a redirect and reported success")
	}
	mu.Lock()
	got := bHits
	mu.Unlock()
	if got != 0 {
		t.Errorf("redirect target received %d requests, want 0", got)
	}
}

func TestHTTPSHubDoesNotRedirectToHTTP(t *testing.T) {
	var mu sync.Mutex
	bHits := 0
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		bHits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer serverB.Close()
	serverA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, serverB.URL+"/v1/events", http.StatusTemporaryRedirect)
	}))
	defer serverA.Close()

	hub, err := NewHTTPHub(serverA.URL, 2*time.Second)
	if err != nil {
		t.Fatalf("NewHTTPHub: %v", err)
	}
	// Trust the test certificate; keep the production CheckRedirect.
	hub.client.Transport = serverA.Client().Transport
	_, err = hub.Send(context.Background(), encodeEventsBody(t, []event.Event{testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})}))
	if err == nil {
		t.Fatal("Send followed an https-to-http redirect and reported success")
	}
	mu.Lock()
	got := bHits
	mu.Unlock()
	if got != 0 {
		t.Errorf("plain-http redirect target received %d requests, want 0", got)
	}
}

func TestForwarderCapsBatchBodySize(t *testing.T) {
	ob := newTestOutbox(t, nil)
	const count = 5
	events := make([]event.Event, 0, count)
	payload := strings.Repeat("a", 1<<20)
	for i := 0; i < count; i++ {
		events = append(events, testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": payload}))
	}
	storeEvents(t, ob, events)

	fake := newFakeHTTPHub(t)
	const maxBody = int64(2 << 20)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      100,
		MaxBodyBytes:   maxBody,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	if got := fake.maxBodyBytes(); got > maxBody {
		t.Errorf("largest request body = %d bytes, want at most %d", got, maxBody)
	}
	if got := len(fake.receivedEvents()); got != count {
		t.Errorf("hub received %d events, want %d", got, count)
	}
}

func TestForwarderSendsOversizedSingleEventAlone(t *testing.T) {
	ob := newTestOutbox(t, nil)
	payload := strings.Repeat("a", 3<<20)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": payload})
	storeEvents(t, ob, []event.Event{ev})

	fake := newFakeHTTPHub(t)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      100,
		MaxBodyBytes:   1 << 20,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	if got := len(fake.receivedEvents()); got != 1 {
		t.Fatalf("hub received %d events, want the single oversized event", got)
	}
	if got := fake.maxBodyBytes(); got <= 1<<20 {
		t.Errorf("oversized event body = %d bytes, want more than the 1 MiB cap", got)
	}
}

func TestForwarderHalvesBatchOn413(t *testing.T) {
	ob := newTestOutbox(t, nil)
	const count = 4
	events := make([]event.Event, 0, count)
	payload := strings.Repeat("a", 100<<10)
	for i := 0; i < count; i++ {
		events = append(events, testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": payload}))
	}
	storeEvents(t, ob, events)

	fake := newFakeHTTPHub(t)
	fake.setFail413Over(1)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      100,
		MaxBodyBytes:   8 << 20,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	if got := len(fake.receivedEvents()); got != count {
		t.Errorf("hub received %d events, want %d", got, count)
	}
	if fake.attemptCount() <= count {
		t.Errorf("forwarder made %d attempts; a 413 should have caused halving", fake.attemptCount())
	}
}

func TestForwarderRejectsPersistent4xx(t *testing.T) {
	ob := newTestOutbox(t, nil)
	bad := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "bad"})
	good := testEvent(time.Now().Add(time.Millisecond), event.KindPrompt, testSession, map[string]any{"prompt": "good"})
	storeEvents(t, ob, []event.Event{bad, good})

	fake := newFakeHTTPHub(t)
	fake.setRejectID(bad.ID)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      100,
		MaxBodyBytes:   8 << 20,
		InitialBackoff: 2 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	var gap, goodSeen bool
	for _, ev := range fake.receivedEvents() {
		if ev.ID == bad.ID {
			t.Errorf("hub received the rejected event as a normal event")
		}
		if ev.ID == good.ID {
			goodSeen = true
		}
		if ev.Kind == event.KindGap && ev.Data["reason"] == "hub-rejected" {
			gap = true
			if got, ok := ev.Data["dropped"].(float64); !ok || int(got) != 1 {
				t.Errorf("hub-rejected gap dropped = %v, want 1", ev.Data["dropped"])
			}
		}
	}
	if !gap {
		t.Error("hub never received a hub-rejected gap")
	}
	if !goodSeen {
		t.Error("hub never received the good event")
	}
}

func TestClassifyStatus(t *testing.T) {
	cases := []struct {
		code int
		want statusClass
	}{
		{http.StatusBadRequest, perEvent},
		{http.StatusRequestEntityTooLarge, perEvent},
		{http.StatusUnprocessableEntity, perEvent},
		{http.StatusUnauthorized, config},
		{http.StatusForbidden, config},
		{http.StatusNotFound, config},
		{http.StatusMethodNotAllowed, config},
		{http.StatusConflict, config},
		{http.StatusRequestTimeout, retry},
		{http.StatusTooManyRequests, retry},
		{http.StatusInternalServerError, retry},
		{http.StatusBadGateway, retry},
		{http.StatusMovedPermanently, retry},
		{http.StatusTemporaryRedirect, retry},
	}
	for _, tc := range cases {
		if got := classifyStatus(tc.code); got != tc.want {
			t.Errorf("classifyStatus(%d) = %v, want %v", tc.code, got, tc.want)
		}
	}
}

func TestForwarderRetriesTemporaryStatuses(t *testing.T) {
	for _, code := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			ob := newTestOutbox(t, nil)
			ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})
			storeEvents(t, ob, []event.Event{ev})

			fake := newFakeHTTPHub(t)
			fake.setStatus(code, 2)
			stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
				BatchSize:      10,
				InitialBackoff: 2 * time.Millisecond,
				MaxBackoff:     10 * time.Millisecond,
				Rand:           func() float64 { return 0 },
				Log:            io.Discard,
			})
			waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
				n, err := ob.Count()
				return err == nil && n == 0
			})
			stop()

			if fake.attemptCount() < 3 {
				t.Errorf("forwarder made %d attempts, want at least 3", fake.attemptCount())
			}
			if got := len(fake.receivedEvents()); got != 1 {
				t.Errorf("hub received %d events, want 1", got)
			}
		})
	}
}

// flakyHub returns a network-shaped error for the first attempts, then
// delegates to inner.
type flakyHub struct {
	mu        sync.Mutex
	attempts  int
	failFirst int
	inner     Hub
}

func (f *flakyHub) Send(ctx context.Context, body []byte) (string, error) {
	f.mu.Lock()
	f.attempts++
	attempt := f.attempts
	f.mu.Unlock()
	if attempt <= f.failFirst {
		return "", errors.New("connection refused")
	}
	return f.inner.Send(ctx, body)
}

func TestForwarderRetriesNetworkErrors(t *testing.T) {
	ob := newTestOutbox(t, nil)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})
	storeEvents(t, ob, []event.Event{ev})

	fake := newFakeHTTPHub(t)
	flaky := &flakyHub{failFirst: 2, inner: fake.hub(t)}
	stop := startForwarder(t, ob, flaky, ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: 2 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	flaky.mu.Lock()
	attempts := flaky.attempts
	flaky.mu.Unlock()
	if attempts < 3 {
		t.Errorf("forwarder made %d attempts, want at least 3", attempts)
	}
	if got := len(fake.receivedEvents()); got != 1 {
		t.Errorf("hub received %d events, want 1", got)
	}
}

func TestForwarderBackoffDoubles(t *testing.T) {
	ob := newTestOutbox(t, nil)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})
	storeEvents(t, ob, []event.Event{ev})

	fake := newFakeHTTPHub(t)
	fake.setFail(true)

	var sleeps []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cfg := ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     160 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
		Sleep: func(_ context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			if len(sleeps) >= 5 {
				cancel()
				return false
			}
			return true
		},
	}
	go func() {
		ob.RunForwarder(ctx, fake.hub(t), cfg)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("forwarder did not stop")
	}

	want := []time.Duration{
		5 * time.Millisecond,
		10 * time.Millisecond,
		20 * time.Millisecond,
		40 * time.Millisecond,
		80 * time.Millisecond,
	}
	if len(sleeps) != len(want) {
		t.Fatalf("recorded %d sleeps, want %d: %v", len(sleeps), len(want), sleeps)
	}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Fatalf("sleep %d = %v, want %v (backoff must double): %v", i, sleeps[i], want[i], sleeps)
		}
	}
}

func TestForwarderRejectsCorruptRow(t *testing.T) {
	var log strings.Builder
	ob := newTestOutbox(t, func(cfg *Config) { cfg.Log = &log })

	good := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "good"})
	storeEvents(t, ob, []event.Event{good})

	badID := event.NewID()
	ts := time.Now().UTC().Format(tsLayout)
	if _, err := ob.db.ExecContext(context.Background(), `INSERT INTO events
		(id, ts, machine, session, parent_session, harness, kind, source, target, span, data, compressed, size_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		badID, ts, "laptop", testSession, nil, "claude-code", "prompt", "claude", "", nil,
		[]byte("not json"), 0, 100); err != nil {
		t.Fatalf("insert corrupt row: %v", err)
	}

	fake := newFakeHTTPHub(t)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: 2 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	var gap bool
	for _, ev := range fake.receivedEvents() {
		if ev.Kind == event.KindGap && ev.Data["reason"] == "corrupt" {
			gap = true
			if got, ok := ev.Data["dropped"].(float64); !ok || int(got) != 1 {
				t.Errorf("corrupt gap dropped = %v, want 1", ev.Data["dropped"])
			}
		}
	}
	if !gap {
		t.Error("hub never received a corrupt-row gap")
	}
	if got := strings.Count(log.String(), "skipping unreadable event"); got != 1 {
		t.Errorf("unreadable row was logged %d times, want once", got)
	}
}

func encodeEventsBody(t *testing.T, events []event.Event) []byte {
	t.Helper()
	body, err := marshalNoEscape(struct {
		Events []event.Event `json:"events"`
	}{Events: events})
	if err != nil {
		t.Fatalf("encode events body: %v", err)
	}
	return body
}

func runForwarderUntilSleeps(t *testing.T, ob *Outbox, hub Hub, cfg ForwarderConfig, sleeps int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var mu sync.Mutex
	count := 0
	cfg.Sleep = func(context.Context, time.Duration) bool {
		mu.Lock()
		count++
		n := count
		mu.Unlock()
		if n >= sleeps {
			cancel()
			return false
		}
		return true
	}
	go func() {
		ob.RunForwarder(ctx, hub, cfg)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("forwarder did not stop")
	}
}

func TestForwarderConfigurationErrorsRetryWithoutDeleting(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			ob := newTestOutbox(t, nil)
			events := makeEvents(5)
			storeEvents(t, ob, events)
			fake := newFakeHTTPHub(t)
			fake.setStatus(code, 1000)
			var log strings.Builder
			runForwarderUntilSleeps(t, ob, fake.hub(t), ForwarderConfig{
				BatchSize:      10,
				InitialBackoff: time.Millisecond,
				MaxBackoff:     2 * time.Millisecond,
				Rand:           func() float64 { return 0 },
				Log:            &log,
			}, 8)

			count, err := ob.Count()
			if err != nil {
				t.Fatalf("Count: %v", err)
			}
			if count != int64(len(events)) {
				t.Errorf("outbox has %d events, want all %d still stored", count, len(events))
			}
			records, err := ob.Next(0, 10)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			for _, record := range records {
				if record.Event.Kind == event.KindGap {
					t.Errorf("configuration error %d created a gap", code)
				}
			}
			if got := strings.Count(log.String(), "hub returned"); got != 1 {
				t.Errorf("configuration error logged %d times, want one rate-limited line", got)
			}
			if strings.Contains(log.String(), "outbox: forwarder: outbox:") {
				t.Errorf("log has a doubled prefix: %s", log.String())
			}
		})
	}
}

func TestForwarderPerEventErrorsReplaceWithGap(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			ob := newTestOutbox(t, nil)
			bad := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "bad"})
			good := testEvent(time.Now().Add(time.Millisecond), event.KindPrompt, testSession, map[string]any{"prompt": "good"})
			storeEvents(t, ob, []event.Event{bad, good})
			fake := newFakeHTTPHub(t)
			fake.setRejectID(bad.ID)
			stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
				BatchSize:      10,
				InitialBackoff: time.Millisecond,
				MaxBackoff:     2 * time.Millisecond,
				Rand:           func() float64 { return 0 },
				Log:            io.Discard,
			})
			waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
				n, err := ob.Count()
				return err == nil && n == 0
			})
			stop()

			if attempts := fake.attemptCount(); attempts < rejectAfterAttempts {
				t.Errorf("bad event was rejected after %d attempts, want at least %d", attempts, rejectAfterAttempts)
			}
			var gap, goodSeen bool
			for _, ev := range fake.receivedEvents() {
				if ev.ID == bad.ID {
					t.Errorf("hub received the rejected event as a normal event")
				}
				if ev.ID == good.ID {
					goodSeen = true
				}
				if ev.Kind == event.KindGap && ev.Data["reason"] == "hub-rejected" {
					gap = true
				}
			}
			if !gap {
				t.Error("hub never received a hub-rejected gap")
			}
			if !goodSeen {
				t.Error("hub never received the good event")
			}
		})
	}
}

func TestForwarderPerEventErrorsKeepEverythingStored(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			ob := newTestOutbox(t, nil)
			events := makeEvents(5)
			storeEvents(t, ob, events)
			fake := newFakeHTTPHub(t)
			fake.setStatus(code, 1000)
			runForwarderUntilSleeps(t, ob, fake.hub(t), ForwarderConfig{
				BatchSize:      10,
				InitialBackoff: time.Millisecond,
				MaxBackoff:     2 * time.Millisecond,
				Rand:           func() float64 { return 0 },
				Log:            io.Discard,
			}, 8)
			count, err := ob.Count()
			if err != nil {
				t.Fatalf("Count: %v", err)
			}
			if count != int64(len(events)) {
				t.Errorf("outbox has %d records, want %d (events or their gaps)", count, len(events))
			}
		})
	}
}

func TestForwarderRetriesRedirect(t *testing.T) {
	ob := newTestOutbox(t, nil)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})
	storeEvents(t, ob, []event.Event{ev})
	fake := newFakeHTTPHub(t)
	fake.setStatus(http.StatusFound, 2)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     2 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()
	if got := len(fake.receivedEvents()); got != 1 {
		t.Errorf("hub received %d events, want 1 after retrying the redirect", got)
	}
}

func TestForwarderKeepsGapOnRejection(t *testing.T) {
	ob := newTestOutbox(t, nil)
	ts := time.Now()
	gap := event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(ts),
		Machine: "laptop",
		Harness: "claude-code",
		Kind:    event.KindGap,
		Source:  "claude",
		Data: map[string]any{
			"dropped": 1,
			"from":    event.NewTimestamp(ts),
			"to":      event.NewTimestamp(ts),
			"reason":  "queue",
		},
	}
	storeEvents(t, ob, []event.Event{gap})
	fake := newFakeHTTPHub(t)
	fake.setRejectID(gap.ID)
	runForwarderUntilSleeps(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     2 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	}, 6)

	count, err := ob.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count != 1 {
		t.Errorf("outbox has %d records, want the rejected gap kept", count)
	}
	records, err := ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(records) != 1 || records[0].Event.Kind != event.KindGap {
		t.Errorf("gap row was deleted or replaced: %+v", records)
	}
}

// blockingHub blocks the first Send until release is closed, then acks the
// last event in the body.
type blockingHub struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *blockingHub) Send(_ context.Context, body []byte) (string, error) {
	h.once.Do(func() {
		close(h.started)
		<-h.release
	})
	var wrapper struct {
		Events []struct {
			ID string `json:"id"`
		} `json:"events"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return "", err
	}
	if len(wrapper.Events) == 0 {
		return "", errors.New("empty batch")
	}
	return wrapper.Events[len(wrapper.Events)-1].ID, nil
}

func TestSizeTrimEnforcesCapWhileBatchInFlight(t *testing.T) {
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 1000 * time.Hour
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})
	events := makeEvents(400)
	storeEvents(t, ob, events)
	ob.maxBytes = 100 << 10

	hub := &blockingHub{started: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ob.RunForwarder(ctx, hub, ForwarderConfig{
			BatchSize:      400,
			MaxBodyBytes:   8 << 20,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     2 * time.Millisecond,
			Rand:           func() float64 { return 0 },
			Log:            io.Discard,
		})
		close(done)
	}()
	select {
	case <-hub.started:
	case <-time.After(10 * time.Second):
		t.Fatal("forwarder never reached the hub")
	}

	// The whole batch is in flight. The size cap is authoritative, so the
	// trim must drop in-flight rows and count them rather than leaving the
	// outbox over the cap.
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if ob.storedBytes > ob.maxBytes {
		t.Errorf("stored bytes %d exceed the cap %d while a batch is in flight", ob.storedBytes, ob.maxBytes)
	}
	records, err := ob.Next(0, 100)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	gapDropped := 0
	for _, record := range records {
		if record.Event.Kind == event.KindGap {
			gapDropped += intFromData(record.Event.Data["dropped"])
		}
	}
	if gapDropped == 0 {
		t.Error("size trim did not count the in-flight rows it dropped")
	}

	close(hub.release)
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	cancel()
	<-done
}

func TestAgeTrimSkipsInFlightBatch(t *testing.T) {
	base := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	now := base.Add(20 * time.Second)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 10 * time.Second
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})
	var events []event.Event
	for i := 0; i < 10; i++ {
		events = append(events, testEvent(base.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": fmt.Sprintf("p%d", i)}))
	}
	storeEvents(t, ob, events)
	// The forwarder is sending sequences 6 through 10.
	ob.setInflight(6, 10)
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	ob.clearInflight()

	records, err := ob.Next(0, 20)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var gaps []Record
	survivors := 0
	for _, record := range records {
		if record.Event.Kind == event.KindGap {
			gaps = append(gaps, record)
			continue
		}
		survivors++
	}
	if len(gaps) != 1 {
		t.Fatalf("found %d age gaps, want 1", len(gaps))
	}
	if got := intFromData(gaps[0].Event.Data["dropped"]); got != 5 {
		t.Errorf("gap dropped = %d, want the 5 rows before the in-flight range", got)
	}
	if survivors != 5 {
		t.Errorf("survivors = %d, want the 5 in-flight rows", survivors)
	}
}

func TestInflightClearedAfterSend(t *testing.T) {
	ob := newTestOutbox(t, nil)
	storeEvents(t, ob, makeEvents(3))
	fake := newFakeHTTPHub(t)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     2 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()
	from, to := ob.inflightRange()
	if from != 0 || to != 0 {
		t.Errorf("in-flight range after send = [%d, %d], want cleared", from, to)
	}
}

// TestForwarderClearsInflightAfterCorruptReject checks that replacing a corrupt
// row clears the in-flight range before the next fetch. A stale range would
// only delay one age trim, so no end-to-end assertion catches it; the test hook
// observes the range at the moment the replacement finishes.
func TestForwarderClearsInflightAfterCorruptReject(t *testing.T) {
	ob := newTestOutbox(t, nil)

	badID := event.NewID()
	ts := time.Now().UTC().Format(tsLayout)
	if _, err := ob.db.ExecContext(context.Background(), `INSERT INTO events
		(id, ts, machine, session, parent_session, harness, kind, source, target, span, data, compressed, size_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		badID, ts, "laptop", testSession, nil, "claude-code", "prompt", "claude", "", nil,
		[]byte("not json"), 0, 100); err != nil {
		t.Fatalf("insert corrupt row: %v", err)
	}
	good := testEvent(time.Now().Add(time.Millisecond), event.KindPrompt, testSession, map[string]any{"prompt": "good"})
	storeEvents(t, ob, []event.Event{good})

	observed := make(chan [2]int64, 1)
	ob.onCorruptReject = func() {
		from, to := ob.inflightRange()
		observed <- [2]int64{from, to}
	}

	fake := newFakeHTTPHub(t)
	stop := startForwarder(t, ob, fake.hub(t), ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     2 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            io.Discard,
	})
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	stop()

	select {
	case got := <-observed:
		if got[0] != 0 || got[1] != 0 {
			t.Errorf("in-flight range after replacing a corrupt row = [%d, %d], want cleared", got[0], got[1])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("forwarder never replaced the corrupt row")
	}
}

type badAckHub struct{}

func (badAckHub) Send(context.Context, []byte) (string, error) {
	return event.NewID(), nil
}

func TestForwarderBadAckDoesNotDelete(t *testing.T) {
	ob := newTestOutbox(t, nil)
	events := makeEvents(3)
	storeEvents(t, ob, events)
	var log strings.Builder
	runForwarderUntilSleeps(t, ob, badAckHub{}, ForwarderConfig{
		BatchSize:      10,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     2 * time.Millisecond,
		Rand:           func() float64 { return 0 },
		Log:            &log,
	}, 3)

	count, err := ob.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count != int64(len(events)) {
		t.Errorf("outbox has %d events, want all %d still stored", count, len(events))
	}
	if got := strings.Count(log.String(), "hub acked an event not in the batch"); got != 1 {
		t.Errorf("bad ack was logged %d times, want one rate-limited line", got)
	}
	if strings.Contains(log.String(), "outbox: forwarder: outbox:") {
		t.Errorf("log has a doubled prefix: %s", log.String())
	}
}

type fixedErrorHub struct{ err error }

func (h fixedErrorHub) Send(context.Context, []byte) (string, error) {
	return "", h.err
}

func TestForwarderLogPrefixIsSingle(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"prefixed", errors.New("outbox: decode hub reply: EOF"), "outbox: forwarder: decode hub reply: EOF"},
		{"doubled", errors.New("outbox: outbox: boom"), "outbox: forwarder: boom"},
		{"plain", errors.New("connection refused"), "outbox: forwarder: connection refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ob := newTestOutbox(t, nil)
			storeEvents(t, ob, makeEvents(1))
			var log strings.Builder
			runForwarderUntilSleeps(t, ob, fixedErrorHub{err: tc.err}, ForwarderConfig{
				BatchSize:      10,
				InitialBackoff: time.Millisecond,
				MaxBackoff:     2 * time.Millisecond,
				Rand:           func() float64 { return 0 },
				Log:            &log,
			}, 1)
			got := log.String()
			if !strings.Contains(got, tc.want) {
				t.Errorf("log = %q, want it to contain %q", got, tc.want)
			}
			if strings.Contains(got, "outbox: forwarder: outbox:") {
				t.Errorf("log has a doubled prefix: %q", got)
			}
		})
	}
}

func TestPruneRejectAttempts(t *testing.T) {
	attempts := map[int64]int{1: 1, 2: 2, 5: 1}
	pruneRejectAttempts(attempts, 5)
	if _, ok := attempts[1]; ok {
		t.Error("attempt for trimmed sequence 1 was not pruned")
	}
	if _, ok := attempts[2]; ok {
		t.Error("attempt for trimmed sequence 2 was not pruned")
	}
	if attempts[5] != 1 {
		t.Error("attempt for the first remaining sequence was pruned")
	}
}

type rejectFirstHub struct {
	mu    sync.Mutex
	sends int
	fail  int
}

func (h *rejectFirstHub) Send(_ context.Context, body []byte) (string, error) {
	h.mu.Lock()
	h.sends++
	n := h.sends
	h.mu.Unlock()
	if n <= h.fail {
		return "", &HubStatusError{StatusCode: http.StatusBadRequest, Status: "400 Bad Request"}
	}
	var wrapper struct {
		Events []struct {
			ID string `json:"id"`
		} `json:"events"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return "", err
	}
	if len(wrapper.Events) == 0 {
		return "", errors.New("empty batch")
	}
	return wrapper.Events[len(wrapper.Events)-1].ID, nil
}

// TestForwarderPrunesStaleRejectAttempts rejects the first event once, deletes
// that row while the forwarder backs off, then lets the next batch succeed.
// The stale attempt for the deleted sequence must be pruned when the batch's
// first sequence moves past it.
func TestForwarderPrunesStaleRejectAttempts(t *testing.T) {
	ob := newTestOutbox(t, nil)
	storeEvents(t, ob, makeEvents(3))
	hub := &rejectFirstHub{fail: 2}

	var mu sync.Mutex
	var remaining []int
	ob.onPrune = func(n int) {
		mu.Lock()
		remaining = append(remaining, n)
		mu.Unlock()
	}

	var acked bool
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ob.RunForwarder(ctx, hub, ForwarderConfig{
			BatchSize:      10,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     2 * time.Millisecond,
			Rand:           func() float64 { return 0 },
			Log:            io.Discard,
			Sleep: func(context.Context, time.Duration) bool {
				if !acked {
					acked = true
					if err := ob.Ack(1); err != nil {
						t.Errorf("Ack(1): %v", err)
					}
				}
				return true
			},
		})
		close(done)
	}()
	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	cancel()
	<-done

	mu.Lock()
	got := append([]int(nil), remaining...)
	mu.Unlock()
	for _, n := range got {
		if n != 0 {
			t.Errorf("prune left %d stale reject attempts; want 0", n)
		}
	}
}
