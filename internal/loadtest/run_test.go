package loadtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestRestartVerdictsUsesMissingDuring checks the restart wiring in run.go: the
// loss assessment must be given the number of markers missing during the
// service-down window, not the number sent during it. A regression to
// SentDuring would accept more expected gaps than there were missing markers.
func TestRestartVerdictsUsesMissingDuring(t *testing.T) {
	const session = "cc_s"
	start := time.Now()
	end := start.Add(time.Second)

	// seq 1 was sent before the signal, seq 2-6 during the window and seq 7
	// after the new service was ready. seq 3 and 4 are the only missing ones.
	sent := map[string][]sentMarker{session: {
		{session: session, seq: 1, sentAt: start.Add(-2 * time.Second), wall: time.Millisecond, exit: "ok"},
		{session: session, seq: 2, sentAt: start.Add(100 * time.Millisecond), wall: time.Millisecond, exit: "ok"},
		{session: session, seq: 3, sentAt: start.Add(200 * time.Millisecond), wall: time.Millisecond, exit: "ok"},
		{session: session, seq: 4, sentAt: start.Add(300 * time.Millisecond), wall: time.Millisecond, exit: "ok"},
		{session: session, seq: 5, sentAt: start.Add(400 * time.Millisecond), wall: time.Millisecond, exit: "ok"},
		{session: session, seq: 6, sentAt: start.Add(500 * time.Millisecond), wall: time.Millisecond, exit: "ok"},
		{session: session, seq: 7, sentAt: end.Add(100 * time.Millisecond), wall: time.Millisecond, exit: "ok"},
	}}
	hs := hubStats{
		Gaps:       3,
		GapDropped: map[string]int64{"shutdown": 2, "late": 1},
		Delivered: map[string][]deliveredMarker{session: {
			{seq: 1}, {seq: 2}, {seq: 5}, {seq: 6}, {seq: 7},
		}},
	}
	fs := followerStats{Delivered: map[string][]int64{session: {1, 2, 5, 6, 7}}}
	opts := Options{NoLoss: true, Signal: "TERM"}

	window, loss, missingFollower := restartVerdicts(opts, "TERM",
		driverResult{markers: sent}, fs, hs, start, end)

	if window.SentDuring != 5 || window.MissingDuring != 2 {
		t.Fatalf("window = sent during %d, missing during %d, want 5 and 2",
			window.SentDuring, window.MissingDuring)
	}
	if len(missingFollower) != 2 {
		t.Fatalf("follower-missing markers = %d, want 2", len(missingFollower))
	}
	if len(loss.GapFailures) == 0 {
		t.Fatal("3 expected shutdown/late gaps did not exceed the 2 markers missing during the window")
	}
	joined := strings.Join(loss.GapFailures, " ")
	if !strings.Contains(joined, "exceed the 2 events missing") {
		t.Errorf("failure does not name the missing-during count: %v", loss.GapFailures)
	}
}

// wireNonGap builds the subset of a non-gap event the hub records.
func wireNonGap(session string, seq int64, ts time.Time) wireEvent {
	ev := wireEvent{
		ID:      fmt.Sprintf("%s-%d", session, seq),
		Session: session,
		Kind:    "tool.start",
		TS:      ts,
	}
	ev.Data.TranscriptPath = fmt.Sprintf("/x/%s/%d.jsonl", session, seq)
	return ev
}

// wireGap builds the subset of a gap event the hub records.
func wireGap(id, reason string, dropped float64, from, to time.Time) wireEvent {
	ev := wireEvent{ID: id, Session: "cc_s", Kind: "gap"}
	ev.Data.Reason = reason
	ev.Data.Dropped = dropped
	ev.Data.From = from
	ev.Data.To = to
	return ev
}

// postWireEvents sends one batch to the fake hub.
func postWireEvents(t *testing.T, hub *fakeHub, events []wireEvent) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"events": events})
	if err != nil {
		t.Fatalf("encode events: %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		hub.URL()+"/v1/events", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build hub request: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST to fake hub: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fake hub status = %d, want 200", resp.StatusCode)
	}
}

// TestBuildReportHubRejectedNotFollowerVisible checks the run.go accounting
// path for a hub outage: a hub-rejected gap must not excuse a sent event the
// follower never saw. Those events were published before the hub refused them,
// so the gap cannot account for a follower-side silent loss.
func TestBuildReportHubRejectedNotFollowerVisible(t *testing.T) {
	const session = "cc_s"
	base := time.Now()

	hub, err := newFakeHub()
	if err != nil {
		t.Fatalf("newFakeHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	// The hub received seq 1-4. A size trim accounts for four events (one more
	// than the single missing marker, a surplus) and one hub-rejected gap says
	// the hub refused an event that had already been published.
	events := []wireEvent{
		wireNonGap(session, 1, base.Add(-5*time.Second)),
		wireNonGap(session, 2, base.Add(-4*time.Second)),
		wireNonGap(session, 3, base.Add(-3*time.Second)),
		wireNonGap(session, 4, base.Add(-2*time.Second)),
		wireGap("gap-size", "size", 4, base, base.Add(time.Second)),
		wireGap("gap-hub-rejected", "hub-rejected", 1, time.Time{}, time.Time{}),
	}
	postWireEvents(t, hub, events)

	// The follower published seq 1-4 but never saw seq 5.
	stats := newStreamStats()
	for seq := int64(1); seq <= 4; seq++ {
		stats.addEvent(wireNonGap(session, seq, base.Add(-5*time.Second)))
	}

	d := newDriver(context.Background(), "", newRateLimiter(0), 0)
	for seq := int64(1); seq <= 5; seq++ {
		d.record(hookResult{duration: time.Millisecond}, 0, sentMarker{
			session: session,
			seq:     seq,
			sentAt:  base.Add(-5 * time.Second),
			wall:    time.Millisecond,
			exit:    "ok",
		})
	}

	opts := Options{
		Hub:          true,
		Service:      true,
		HubOffAfter:  time.Second,
		HubOutage:    time.Second,
		NoLoss:       true,
		DrainTimeout: time.Second,
	}
	rep := buildReport(opts, d, stats, hub, nil, nil, nil, time.Second, nil)

	if rep.MissingFollower != 1 {
		t.Fatalf("follower-missing = %d, want 1 (seq 5)", rep.MissingFollower)
	}
	if rep.GapDropped["hub-rejected"] != 1 {
		t.Fatalf("hub-rejected dropped = %d, want 1", rep.GapDropped["hub-rejected"])
	}
	joined := strings.Join(rep.Failures, " ")
	if !strings.Contains(joined, "never published by the service and no gap records them") {
		t.Fatalf("a hub-rejected gap excused a follower-missing event: %v", rep.Failures)
	}
}
