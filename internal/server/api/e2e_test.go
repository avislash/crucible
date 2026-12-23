package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/outbox"
)

// bearerHub is a test-only outbox.Hub that sends POST /v1/events with a machine
// token. The client's HTTPHub cannot set headers until the client-side pairing
// task; keeping the header here leaves internal/outbox unchanged.
type bearerHub struct {
	endpoint string
	token    string
	client   *http.Client
}

func newBearerHub(baseURL, token string) *bearerHub {
	return &bearerHub{
		endpoint: baseURL + "/v1/events",
		token:    token,
		client:   &http.Client{Timeout: 2 * time.Second},
	}
}

func (h *bearerHub) Send(ctx context.Context, body []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := h.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return "", &outbox.HubStatusError{StatusCode: resp.StatusCode, Status: resp.Status}
	}
	var reply struct {
		Acked string `json:"acked"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return "", err
	}
	return reply.Acked, nil
}

// TestEndToEndWithClientForwarder runs the real M2 client (an outbox and its
// HTTP forwarder) against this API and an in-memory store. It checks that every
// event arrives once, in order, and that the outbox empties; then it resends a
// stored batch to confirm the duplicate path is acked without storing again.
func TestEndToEndWithClientForwarder(t *testing.T) {
	store := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: store, Key: testAPIKey, Log: io.Discard}))
	t.Cleanup(srv.Close)

	ob, err := outbox.Open(outbox.Config{
		Path: filepath.Join(t.TempDir(), "state", "crucible", "outbox.db"),
		Log:  io.Discard,
	})
	if err != nil {
		t.Fatalf("outbox.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := ob.Close(); err != nil {
			t.Errorf("outbox.Close: %v", err)
		}
	})

	const count = 7
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	events := make([]event.Event, 0, count)
	for i := 0; i < count; i++ {
		events = append(events, testEvent(base.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, map[string]any{"prompt": fmt.Sprintf("p%d", i)}))
	}
	if err := ob.Store(context.Background(), events); err != nil {
		t.Fatalf("outbox.Store: %v", err)
	}

	hub := newBearerHub(srv.URL, testMachineToken)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ob.RunForwarder(ctx, hub, outbox.ForwarderConfig{
			BatchSize:      3,
			InitialBackoff: 2 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
			Rand:           func() float64 { return 0 },
			Log:            io.Discard,
		})
		close(done)
	}()

	waitFor(t, 10*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("forwarder did not stop")
	}

	got := store.ids()
	if len(got) != len(events) {
		t.Fatalf("store has %d events, want %d: %v", len(got), len(events), got)
	}
	for i, ev := range events {
		if got[i] != ev.ID {
			t.Fatalf("stored event %d = %q, want %q (events must keep client order)", i, got[i], ev.ID)
		}
	}
	wantPaired := store.machineID(testMachineName)
	if wantPaired == 0 {
		t.Fatal("the fake store has no default machine")
	}
	for _, ev := range events {
		if got := store.pairedIDOf(ev.ID); got != wantPaired {
			t.Errorf("event %s paired_machine_id = %d, want %d", ev.ID, got, wantPaired)
		}
	}

	// Resend a batch the hub already stored: the ack still names the last ID,
	// and nothing is stored twice.
	resend := marshalBatch(t, events[:2])
	acked, err := hub.Send(context.Background(), resend)
	if err != nil {
		t.Fatalf("duplicate Send: %v", err)
	}
	if acked != events[1].ID {
		t.Errorf("duplicate Send acked %q, want %q", acked, events[1].ID)
	}
	if n := store.count(); n != len(events) {
		t.Errorf("store has %d events after the duplicate resend, want %d", n, len(events))
	}
}

// TestEndToEndForwarderWithoutTokenKeepsEvents runs the M2 forwarder with no
// Authorization header. The API refuses every batch with 401, which the
// forwarder treats as a configuration error: it backs off and deletes nothing.
func TestEndToEndForwarderWithoutTokenKeepsEvents(t *testing.T) {
	store := newFakeStore()
	logOut := &syncBuffer{}
	srv := httptest.NewServer(New(Config{Store: store, Key: testAPIKey, Log: logOut}))
	t.Cleanup(srv.Close)

	ob, err := outbox.Open(outbox.Config{
		Path: filepath.Join(t.TempDir(), "state", "crucible", "outbox.db"),
		Log:  io.Discard,
	})
	if err != nil {
		t.Fatalf("outbox.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := ob.Close(); err != nil {
			t.Errorf("outbox.Close: %v", err)
		}
	})

	const count = 4
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	events := make([]event.Event, 0, count)
	for i := 0; i < count; i++ {
		events = append(events, testEvent(base.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, map[string]any{"prompt": fmt.Sprintf("p%d", i)}))
	}
	if err := ob.Store(context.Background(), events); err != nil {
		t.Fatalf("outbox.Store: %v", err)
	}

	hub, err := outbox.NewHTTPHub(srv.URL, 2*time.Second)
	if err != nil {
		t.Fatalf("outbox.NewHTTPHub(%q): %v", srv.URL, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ob.RunForwarder(ctx, hub, outbox.ForwarderConfig{
			BatchSize:      3,
			InitialBackoff: 2 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
			Rand:           func() float64 { return 0 },
			Log:            io.Discard,
		})
		close(done)
	}()

	waitFor(t, 10*time.Second, "the API to refuse the tokenless forwarder", func() bool {
		return strings.Contains(logOut.String(), "auth failed")
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("forwarder did not stop")
	}

	if n, err := ob.Count(); err != nil || n != count {
		t.Errorf("outbox count = %d (err %v), want %d: a 401 must delete nothing", n, err, count)
	}
	if got := store.insertCount(); got != 0 {
		t.Errorf("store InsertEvents was called %d times for a refused batch", got)
	}
	if got := store.count(); got != 0 {
		t.Errorf("store has %d events, want 0", got)
	}
}
