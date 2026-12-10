package loadtest

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/hook"
)

func sentMarkers(session string, seqs ...int64) map[string][]sentMarker {
	markers := make([]sentMarker, 0, len(seqs))
	for _, seq := range seqs {
		markers = append(markers, sentMarker{session: session, seq: seq, exit: "ok"})
	}
	return map[string][]sentMarker{session: markers}
}

func deliveredSeqs(session string, seqs ...int64) map[string][]int64 {
	return map[string][]int64{session: seqs}
}

func deliveredMarkers(session string, seqs ...int64) map[string][]deliveredMarker {
	markers := make([]deliveredMarker, 0, len(seqs))
	for _, seq := range seqs {
		markers = append(markers, deliveredMarker{seq: seq})
	}
	return map[string][]deliveredMarker{session: markers}
}

// TestGapReasonsFolded checks that a trim gap's folded reasons are counted
// separately from its primary dropped count. Without this, a queue loss folded
// into a size gap would be invisible and could pass no-loss.
func TestGapReasonsFolded(t *testing.T) {
	var ev wireEvent
	ev.Data.Reason = "size"
	ev.Data.Dropped = 10
	ev.Data.Reasons = map[string]float64{"queue": 3, "limit": 2}

	dropped := make(map[string]int64)
	addGapDropped(dropped, ev)

	if dropped["size"] != 10 {
		t.Errorf("size = %d, want 10", dropped["size"])
	}
	if dropped["queue"] != 3 {
		t.Errorf("queue = %d, want 3", dropped["queue"])
	}
	if dropped["limit"] != 2 {
		t.Errorf("limit = %d, want 2", dropped["limit"])
	}
	if got := gapTotal(dropped); got != 15 {
		t.Errorf("gapTotal = %d, want 15", got)
	}
}

// TestFindMissingPrefixAndHole checks the missing-set shape: a prefix of
// missing markers is the oldest end, an interleaved one is a hole.
func TestFindMissingPrefixAndHole(t *testing.T) {
	prefix := findMissingMarkers(sentMarkers("cc_s", 1, 2, 3, 4, 5), deliveredMarkers("cc_s", 4, 5), time.Time{}, time.Time{})
	if len(prefix.Missing) != 3 || prefix.Holes != 0 || prefix.AfterNewest != 0 {
		t.Errorf("prefix loss: missing %d holes %d afterNewest %d, want 3/0/0",
			len(prefix.Missing), prefix.Holes, prefix.AfterNewest)
	}

	hole := findMissingMarkers(sentMarkers("cc_s", 1, 2, 3, 4, 5), deliveredMarkers("cc_s", 1, 3, 5), time.Time{}, time.Time{})
	if len(hole.Missing) != 2 || hole.Holes != 2 {
		t.Errorf("hole loss: missing %d holes %d, want 2/2", len(hole.Missing), hole.Holes)
	}

	tail := findMissingMarkers(sentMarkers("cc_s", 1, 2, 3), deliveredMarkers("cc_s", 1, 2), time.Time{}, time.Time{})
	if len(tail.Missing) != 1 || tail.AfterNewest != 1 {
		t.Errorf("tail loss: missing %d afterNewest %d, want 1/1", len(tail.Missing), tail.AfterNewest)
	}
}

// TestFindMissingSeqs checks the follower-side missing set, which only has
// sequence numbers (the follower stream carries no hub trim window).
func TestFindMissingSeqs(t *testing.T) {
	got := findMissingSeqs(sentMarkers("cc_s", 1, 2, 3), deliveredSeqs("cc_s", 1, 3))
	if len(got) != 1 || got[0].seq != 2 {
		t.Errorf("missing = %+v, want seq 2 only", got)
	}
}

// TestFindMissingTrimWindow checks that a size/age trim block is not mistaken
// for a hole: deliveries before the trim and deliveries that survived it are
// both considered, so the missing block is recognised as the oldest end. This
// failed with the pre-window logic, which measured holes against the oldest
// delivered sequence and saw the pre-outage prefix as recent data.
func TestFindMissingTrimWindow(t *testing.T) {
	base := time.Now()
	trimFrom := base.Add(10 * time.Second)
	trimTo := base.Add(20 * time.Second)

	delivered := map[string][]deliveredMarker{"cc_s": {
		{seq: 1, ts: base.Add(-5 * time.Second)},
		{seq: 2, ts: base.Add(-4 * time.Second)},
		{seq: 3, ts: base.Add(-3 * time.Second)},
		{seq: 7, ts: trimTo},
		{seq: 8, ts: trimTo.Add(time.Second)},
	}}
	sent := sentMarkers("cc_s", 1, 2, 3, 4, 5, 6, 7, 8)

	got := findMissingMarkers(sent, delivered, trimFrom, trimTo)
	if len(got.Missing) != 3 {
		t.Errorf("missing = %d, want 3 (seq 4-6)", len(got.Missing))
	}
	if got.Holes != 0 {
		t.Errorf("holes = %d, want 0: a trim block is the oldest end", got.Holes)
	}

	// A genuine hole after the trim still counts: seq 9 is missing while 10
	// was delivered after the trim block.
	holeDelivered := map[string][]deliveredMarker{"cc_s": {
		{seq: 1, ts: base.Add(-5 * time.Second)},
		{seq: 7, ts: trimTo},
		{seq: 8, ts: trimTo.Add(time.Second)},
		{seq: 10, ts: trimTo.Add(3 * time.Second)},
	}}
	holeSent := sentMarkers("cc_s", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
	hole := findMissingMarkers(holeSent, holeDelivered, trimFrom, trimTo)
	if hole.Holes == 0 {
		t.Error("a missing marker after a survivor was not counted as a hole")
	}

	// A hole before the trim still counts: seq 2 was sent before the trim and
	// seq 3 was delivered before it, while seq 4 is part of the trim block.
	preTrimDelivered := map[string][]deliveredMarker{"cc_s": {
		{seq: 1, ts: base.Add(-5 * time.Second)},
		{seq: 3, ts: base.Add(-3 * time.Second)},
		{seq: 5, ts: trimTo},
		{seq: 6, ts: trimTo.Add(time.Second)},
	}}
	preTrimSent := sentMarkers("cc_s", 1, 2, 3, 4, 5, 6)
	preTrim := findMissingMarkers(preTrimSent, preTrimDelivered, trimFrom, trimTo)
	if preTrim.Holes != 1 {
		t.Errorf("pre-trim holes = %d, want 1 (seq 2 after seq 3)", preTrim.Holes)
	}
}

// TestMinuteLatency checks the per-minute p99/slow-share series.
func TestMinuteLatency(t *testing.T) {
	base := time.Now()
	markers := map[string][]sentMarker{"cc_a": {
		{session: "cc_a", seq: 1, sentAt: base, wall: time.Millisecond},
		{session: "cc_a", seq: 2, sentAt: base.Add(10 * time.Millisecond), wall: 30 * time.Millisecond},
		{session: "cc_a", seq: 3, sentAt: base.Add(61 * time.Second), wall: 2 * time.Millisecond},
	}}
	series := minuteLatency(markers)
	if len(series) != 2 {
		t.Fatalf("minutes = %d, want 2", len(series))
	}
	if series[0].Minute != 0 || series[0].Count != 2 || series[0].SlowHooks != 1 || series[0].SlowShare != 50 {
		t.Errorf("minute 0 = %+v, want count 2 slow 1 share 50", series[0])
	}
	if series[1].Minute != 1 || series[1].Count != 1 || series[1].SlowHooks != 0 {
		t.Errorf("minute 1 = %+v, want count 1 slow 0", series[1])
	}
}

// deadline, the service's incomplete-frame gaps and its late notes. Both gap
// counts are real records, not estimates.
func TestFollowerHookAccounting(t *testing.T) {
	missing := []sentMarker{
		{session: "cc_s", seq: 1, wall: 30 * time.Millisecond},
		{session: "cc_s", seq: 2, wall: 2 * time.Millisecond},
	}
	over, fast, late, incomplete := followerHookAccounting(missing, map[string]int64{"incomplete": 1})
	if over != 1 || fast != 1 || late != 0 || incomplete != 1 {
		t.Errorf("accounting = over %d fast %d late %d incomplete %d, want 1/1/0/1", over, fast, late, incomplete)
	}

	over, fast, late, incomplete = followerHookAccounting(missing, nil)
	if over != 1 || fast != 1 || late != 0 || incomplete != 0 {
		t.Errorf("no gaps = over %d fast %d late %d incomplete %d, want 1/1/0/0", over, fast, late, incomplete)
	}

	over, fast, late, incomplete = followerHookAccounting(missing, map[string]int64{"incomplete": 3})
	if over != 1 || fast != 1 || late != 0 || incomplete != 3 {
		t.Errorf("more gaps than slow missing = over %d fast %d late %d incomplete %d, want 1/1/0/3", over, fast, late, incomplete)
	}

	over, fast, late, incomplete = followerHookAccounting(missing, map[string]int64{"late": 2})
	if over != 1 || fast != 1 || late != 2 || incomplete != 0 {
		t.Errorf("late notes = over %d fast %d late %d incomplete %d, want 1/1/2/0", over, fast, late, incomplete)
	}

	// Exactly the deadline is not over it: the same strict comparison is used
	// by minuteLatency and the driver.
	atDeadline := []sentMarker{{session: "cc_s", seq: 3, wall: hook.Deadline}}
	over, fast, late, incomplete = followerHookAccounting(atDeadline, nil)
	if over != 0 || fast != 1 || late != 0 || incomplete != 0 {
		t.Errorf("wall at the deadline = over %d fast %d late %d incomplete %d, want 0/1/0/0",
			over, fast, late, incomplete)
	}
}

// TestMinuteLatencyExactlyDeadlineNotSlow checks that a hook at exactly the
// deadline is not counted as slow, matching the driver and follower accounting.
func TestMinuteLatencyExactlyDeadlineNotSlow(t *testing.T) {
	base := time.Now()
	markers := map[string][]sentMarker{"cc_a": {
		{session: "cc_a", seq: 1, sentAt: base, wall: hook.Deadline},
	}}
	series := minuteLatency(markers)
	if len(series) != 1 {
		t.Fatalf("minutes = %d, want 1", len(series))
	}
	if series[0].SlowHooks != 0 || series[0].SlowShare != 0 {
		t.Errorf("wall at the deadline counted as slow: %+v", series[0])
	}
}

// TestAssessLossSteadyAnyGapFails checks that any gap reason fails no-loss in
// steady, even when every sent marker was delivered.
func TestAssessLossSteadyAnyGapFails(t *testing.T) {
	v := assessLoss(lossInput{
		noLoss:     true,
		sent:       sentMarkers("cc_s", 1, 2, 3),
		delivered:  deliveredMarkers("cc_s", 1, 2, 3),
		gaps:       1,
		gapDropped: map[string]int64{"queue": 1},
	})
	if len(v.GapFailures) == 0 {
		t.Fatal("a queue gap passed steady no-loss")
	}
	if len(v.MissingFailures) != 0 {
		t.Errorf("unexpected missing failures: %v", v.MissingFailures)
	}
}

// TestAssessLossSteadyMissingFails checks that marker-level loss fails even
// when the totals would have matched.
func TestAssessLossSteadyMissingFails(t *testing.T) {
	v := assessLoss(lossInput{
		noLoss:    true,
		sent:      sentMarkers("cc_s", 1, 2, 3),
		delivered: deliveredMarkers("cc_s", 1, 2),
	})
	if len(v.MissingFailures) == 0 {
		t.Fatal("a missing marker passed steady no-loss")
	}
	if v.Surplus != -1 {
		t.Errorf("surplus = %d, want -1 (no gaps, one missing)", v.Surplus)
	}
}

// TestSlowHookDoesNotExcuseMissingEvent checks that a missing event whose hook
// ran over the 25ms deadline still fails no-loss. The hook's wall time is
// reported with the missing marker, not used to excuse it.
func TestSlowHookDoesNotExcuseMissingEvent(t *testing.T) {
	sent := sentMarkers("cc_s", 1, 2)
	sent["cc_s"][1].wall = 30 * time.Millisecond

	v := assessLoss(lossInput{
		noLoss:    true,
		sent:      sent,
		delivered: deliveredMarkers("cc_s", 1),
	})
	if len(v.MissingFailures) == 0 {
		t.Fatal("a missing event was excused because its hook was slow")
	}
	if len(v.Missing) != 1 || v.Missing[0].wall <= hook.Deadline {
		t.Fatalf("missing detail does not carry the slow hook's wall time: %+v", v.Missing)
	}
}

// TestAssessLossHubOutageSizeGap checks that a size trim may account for a
// missing prefix, and that the over-count is reported as surplus, not failed.
func TestAssessLossHubOutageSizeGap(t *testing.T) {
	v := assessLoss(lossInput{
		hubOutage:  true,
		noLoss:     true,
		sent:       sentMarkers("cc_s", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10),
		delivered:  deliveredMarkers("cc_s", 4, 5, 6, 7, 8, 9, 10),
		gaps:       1,
		gapDropped: map[string]int64{"size": 5},
	})
	if len(v.GapFailures)+len(v.MissingFailures) != 0 {
		t.Fatalf("size gap failed: %v %v", v.GapFailures, v.MissingFailures)
	}
	if len(v.Missing) != 3 {
		t.Errorf("missing = %d, want 3", len(v.Missing))
	}
	if v.Holes != 0 {
		t.Errorf("holes = %d, want 0", v.Holes)
	}
	if v.Surplus != 2 {
		t.Errorf("surplus = %d, want 2", v.Surplus)
	}
}

// TestAssessLossHubOutageRejects checks that non-size/age reasons and too-small
// trim counts fail, and that a hole fails.
func TestAssessLossHubOutageRejects(t *testing.T) {
	base := lossInput{
		hubOutage: true,
		noLoss:    true,
		sent:      sentMarkers("cc_s", 1, 2, 3, 4, 5),
		delivered: deliveredMarkers("cc_s", 4, 5),
		gaps:      1,
	}

	queue := base
	queue.gapDropped = map[string]int64{"size": 2, "queue": 1}
	if v := assessLoss(queue); len(v.GapFailures) == 0 {
		t.Error("a folded queue reason passed hub-outage no-loss")
	}

	tooSmall := base
	tooSmall.gapDropped = map[string]int64{"size": 2}
	if v := assessLoss(tooSmall); len(v.MissingFailures) == 0 {
		t.Error("3 missing events passed with only 2 size-dropped")
	}

	hole := lossInput{
		hubOutage:  true,
		noLoss:     true,
		sent:       sentMarkers("cc_s", 1, 2, 3, 4, 5),
		delivered:  deliveredMarkers("cc_s", 1, 3, 5),
		gaps:       1,
		gapDropped: map[string]int64{"size": 2},
	}
	if v := assessLoss(hole); len(v.MissingFailures) == 0 {
		t.Error("interleaved missing events passed as the oldest end")
	}
}

// TestAssessLossHubOutageFollowerSilentLoss checks the follower-side rule that
// closes the hole left by a size-gap surplus: a hook that gave up before
// reaching the socket leaves no gap record, so the surplus must not hide it.
func TestAssessLossHubOutageFollowerSilentLoss(t *testing.T) {
	// A size trim accounts for 4 events while only 3 markers are missing, so
	// the surplus is +1.
	base := lossInput{
		hubOutage:  true,
		noLoss:     true,
		sent:       sentMarkers("cc_s", 1, 2, 3, 4, 5),
		delivered:  deliveredMarkers("cc_s", 4, 5),
		gaps:       1,
		gapDropped: map[string]int64{"size": 4},
	}

	withMissing := base
	withMissing.followerMissing = 1
	v := assessLoss(withMissing)
	if len(v.MissingFailures) == 0 {
		t.Fatal("one follower-missing event passed behind a size-gap surplus")
	}
	joined := strings.Join(v.MissingFailures, " ")
	if !strings.Contains(joined, "1 sent events were never published by the service and no gap records them") {
		t.Errorf("failure does not say the service never saw the event: %v", v.MissingFailures)
	}

	// With no follower-missing markers the surplus is harmless.
	zero := base
	zero.followerMissing = 0
	if v := assessLoss(zero); len(v.GapFailures)+len(v.MissingFailures) != 0 {
		t.Fatalf("a clean follower failed: %v %v", v.GapFailures, v.MissingFailures)
	}

	// A dropped follower already fails as "counts are incomplete", so the new
	// rule is not applied to it.
	dropped := withMissing
	dropped.followerDropped = true
	if v := assessLoss(dropped); len(v.MissingFailures) != 0 {
		t.Errorf("the follower rule applied to a dropped follower: %v", v.MissingFailures)
	}

	// Follower-visible gaps account for the missing markers.
	accounted := base
	accounted.followerMissing = 2
	accounted.gapDropped = map[string]int64{"size": 4, "incomplete": 2}
	if v := assessLoss(accounted); len(v.MissingFailures) != 0 {
		t.Errorf("incomplete gaps did not account for follower-missing events: %v", v.MissingFailures)
	}
}

// TestAssessLossHubOutageLateRejectedAccountedButDisallowed checks that late and
// rejected gaps are follower-visible (so they satisfy the follower check) but
// still fail --no-loss, because they are recorded losses rather than trims.
func TestAssessLossHubOutageLateRejectedAccountedButDisallowed(t *testing.T) {
	v := assessLoss(lossInput{
		hubOutage:       true,
		noLoss:          true,
		sent:            sentMarkers("cc_s", 1, 2, 3, 4),
		delivered:       deliveredMarkers("cc_s", 3, 4),
		gaps:            2,
		gapDropped:      map[string]int64{"size": 4, "late": 1, "rejected": 1},
		followerMissing: 2,
	})
	if len(v.MissingFailures) != 0 {
		t.Fatalf("late and rejected gaps did not account for follower-missing events: %v", v.MissingFailures)
	}
	if len(v.GapFailures) == 0 {
		t.Fatal("late and rejected gaps passed --no-loss")
	}
	joined := strings.Join(v.GapFailures, " ")
	for _, want := range []string{"late=1", "rejected=1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("failure does not name %s: %v", want, v.GapFailures)
		}
	}
}

// TestAssessLossRestartAllowsExpectedGaps checks that a restart run accepts
// shutdown, incomplete and late gaps up to the number of markers missing
// during the service-down window.
func TestAssessLossRestartAllowsExpectedGaps(t *testing.T) {
	v := assessLoss(lossInput{
		restart:       true,
		missingDuring: 3,
		noLoss:        true,
		sent:          sentMarkers("cc_s", 1, 2, 3, 4, 5, 6),
		delivered:     deliveredMarkers("cc_s", 1, 2, 3),
		gaps:          3,
		gapDropped:    map[string]int64{"shutdown": 1, "incomplete": 1, "late": 1},
	})
	if len(v.GapFailures) != 0 {
		t.Fatalf("expected restart gaps failed: %v", v.GapFailures)
	}
}

// TestAssessLossRestartRejectsTooManyExpectedGaps checks that one more
// shutdown/incomplete/late gap than markers missing during the window fails.
func TestAssessLossRestartRejectsTooManyExpectedGaps(t *testing.T) {
	v := assessLoss(lossInput{
		restart:       true,
		missingDuring: 2,
		noLoss:        true,
		sent:          sentMarkers("cc_s", 1, 2, 3, 4, 5),
		delivered:     deliveredMarkers("cc_s", 1, 2, 3),
		gaps:          3,
		gapDropped:    map[string]int64{"shutdown": 2, "late": 1},
	})
	if len(v.GapFailures) == 0 {
		t.Fatal("more shutdown/late gaps than missing-during markers passed")
	}
	if joined := strings.Join(v.GapFailures, " "); !strings.Contains(joined, "exceed the 2 events missing") {
		t.Errorf("failure does not name the missing-during count: %v", v.GapFailures)
	}
}

// TestAssessLossRestartRejectsOtherGapReasons checks that a size gap still
// fails a restart run.
func TestAssessLossRestartRejectsOtherGapReasons(t *testing.T) {
	v := assessLoss(lossInput{
		restart:       true,
		missingDuring: 5,
		noLoss:        true,
		sent:          sentMarkers("cc_s", 1, 2, 3),
		delivered:     deliveredMarkers("cc_s", 1, 2, 3),
		gaps:          1,
		gapDropped:    map[string]int64{"size": 1},
	})
	if len(v.GapFailures) == 0 {
		t.Fatal("a size gap passed a restart run")
	}
	if joined := strings.Join(v.GapFailures, " "); !strings.Contains(joined, "size=1") {
		t.Errorf("failure does not name size: %v", v.GapFailures)
	}
}

// TestAssessLossHubRejectedNotFollowerVisible checks that a hub-rejected gap is
// not treated as a follower-visible loss: those events were published before
// the hub refused them.
func TestAssessLossHubRejectedNotFollowerVisible(t *testing.T) {
	v := assessLoss(lossInput{
		hubOutage:       true,
		noLoss:          true,
		sent:            sentMarkers("cc_s", 1, 2, 3, 4, 5),
		delivered:       deliveredMarkers("cc_s", 4, 5),
		gaps:            2,
		gapDropped:      map[string]int64{"size": 4, "hub-rejected": 1},
		followerMissing: 1,
	})
	if len(v.MissingFailures) == 0 {
		t.Fatal("a hub-rejected gap accounted for a follower-missing event")
	}
}

func windowMarkers(start time.Time) map[string][]sentMarker {
	return map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(-2 * time.Second), wall: time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 2, sentAt: start.Add(-20 * time.Millisecond), wall: time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 3, sentAt: start.Add(100 * time.Millisecond), wall: time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 4, sentAt: start.Add(2 * time.Second), wall: time.Millisecond, exit: "ok"},
	}}
}

func markerBySeq(sent map[string][]sentMarker, seq int64) sentMarker {
	for _, list := range sent {
		for _, m := range list {
			if m.seq == seq {
				return m
			}
		}
	}
	return sentMarker{}
}

// TestAssessWindowTERM checks the SIGTERM window rule: before and after must be
// delivered, during may be lost, and window hooks must keep the fail-open
// contract.
func TestAssessWindowTERM(t *testing.T) {
	start := time.Now()
	end := start.Add(time.Second)
	sent := windowMarkers(start)

	before := assessWindow(windowInput{
		signal: "TERM", windowStart: start, windowEnd: end, noLoss: true,
		sent: sent, missing: []sentMarker{markerBySeq(sent, 1)},
	})
	if len(before.Failures) == 0 {
		t.Error("missing an event sent before SIGTERM passed")
	}

	during := assessWindow(windowInput{
		signal: "TERM", windowStart: start, windowEnd: end, noLoss: true,
		sent: sent, missing: []sentMarker{markerBySeq(sent, 3)},
	})
	if len(during.Failures) != 0 {
		t.Errorf("an event lost inside the window failed: %v", during.Failures)
	}
	if during.MissingDuring != 1 || during.SentDuring != 1 {
		t.Errorf("window counts = sent %d missing %d, want 1/1", during.SentDuring, during.MissingDuring)
	}

	after := assessWindow(windowInput{
		signal: "TERM", windowStart: start, windowEnd: end, noLoss: true,
		sent: sent, missing: []sentMarker{markerBySeq(sent, 4)},
	})
	if len(after.Failures) == 0 {
		t.Error("missing an event sent after the service was ready passed")
	}
}

// TestAssessWindowTERMBoundary checks that a hook spawned just before the
// signal but still running when it arrives is part of the window, not a
// pre-signal event that must be delivered. Without this, a graceful shutdown
// that stops accepting connections before the hook connects would fail the
// pass on a boundary race.
func TestAssessWindowTERMBoundary(t *testing.T) {
	start := time.Now()
	sent := map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(-time.Millisecond), wall: 5 * time.Millisecond, exit: "ok"},
	}}
	v := assessWindow(windowInput{
		signal: "TERM", windowStart: start, windowEnd: start.Add(time.Second), noLoss: true,
		sent: sent, missing: sent["cc_s"],
	})
	if v.SentBefore != 0 || v.SentDuring != 1 {
		t.Errorf("boundary event classified before=%d during=%d, want 0/1", v.SentBefore, v.SentDuring)
	}
	if len(v.Failures) != 0 {
		t.Errorf("boundary event failed SIGTERM: %v", v.Failures)
	}
}

// hasFailure reports whether v carries a failure containing sub.
func hasFailure(v windowVerdict, sub string) bool {
	for _, f := range v.Failures {
		if strings.Contains(f, sub) {
			return true
		}
	}
	return false
}

// TestAssessWindowKILL checks the SIGKILL rule: the missing events must be the
// most recent contiguous run sent before the signal, and the oldest must have
// completed within 100ms of it. Each case asserts which rule fired.
func TestAssessWindowKILL(t *testing.T) {
	start := time.Now()
	end := start.Add(time.Second)

	// Contiguous most-recent run within the bound: seq 3 and 4 are missing;
	// seq 2 was delivered before them. Every marker has a non-zero wall time,
	// so completions are not simply the send times.
	sent := map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(-200 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 2, sentAt: start.Add(-80 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 3, sentAt: start.Add(-60 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 4, sentAt: start.Add(-40 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
	}}
	allowed := assessWindow(windowInput{
		signal: "KILL", windowStart: start, windowEnd: end, noLoss: true,
		sent: sent, missing: []sentMarker{sent["cc_s"][2], sent["cc_s"][3]},
	})
	if len(allowed.Failures) != 0 {
		t.Errorf("contiguous loss within 100ms failed SIGKILL: %v", allowed.Failures)
	}
	if allowed.KillLossCount != 2 || allowed.KillLossSpanMs != 58 {
		t.Errorf("kill loss = count %d span %.1fms, want 2/58ms", allowed.KillLossCount, allowed.KillLossSpanMs)
	}

	// Exactly 100ms before the signal, with a delivered event exactly at the
	// 5ms tolerance: both limits pass.
	exact := map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(-100 * time.Millisecond), wall: 0, exit: "ok"},
		{session: "cc_s", seq: 2, sentAt: start.Add(-95 * time.Millisecond), wall: 0, exit: "ok"},
	}}
	v := assessWindow(windowInput{
		signal: "KILL", windowStart: start, windowEnd: end, noLoss: true,
		sent: exact, missing: []sentMarker{exact["cc_s"][0]},
	})
	if len(v.Failures) != 0 {
		t.Errorf("exactly 100ms and exactly 5ms order tolerance failed SIGKILL: %v", v.Failures)
	}
	if v.KillLossSpanMs != 100 {
		t.Errorf("kill loss span = %.1fms, want 100ms", v.KillLossSpanMs)
	}

	// 101ms before the signal fails the span limit, even though the delivered
	// event is within the order tolerance.
	over := map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(-101 * time.Millisecond), wall: 0, exit: "ok"},
		{session: "cc_s", seq: 2, sentAt: start.Add(-96 * time.Millisecond), wall: 0, exit: "ok"},
	}}
	v = assessWindow(windowInput{
		signal: "KILL", windowStart: start, windowEnd: end, noLoss: true,
		sent: over, missing: []sentMarker{over["cc_s"][0]},
	})
	if !hasFailure(v, "over the 100ms limit") {
		t.Errorf("a 101ms loss span did not fire the span rule: %v", v.Failures)
	}
	if hasFailure(v, "not the most recent run") {
		t.Errorf("a 101ms loss span also fired the order rule: %v", v.Failures)
	}

	// A delivered event 6ms after the oldest missing one exceeds the 5ms
	// tolerance and fires the order rule (the span is fine).
	late := map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(-50 * time.Millisecond), wall: 0, exit: "ok"},
		{session: "cc_s", seq: 2, sentAt: start.Add(-44 * time.Millisecond), wall: 0, exit: "ok"},
	}}
	v = assessWindow(windowInput{
		signal: "KILL", windowStart: start, windowEnd: end, noLoss: true,
		sent: late, missing: []sentMarker{late["cc_s"][0]},
	})
	if !hasFailure(v, "not the most recent run") {
		t.Errorf("a delivered event 6ms after the oldest missing one did not fire the order rule: %v", v.Failures)
	}
	if hasFailure(v, "over the 100ms limit") {
		t.Errorf("the 6ms order case also fired the span rule: %v", v.Failures)
	}

	// Contiguous, but the oldest missing completed 150ms before the signal.
	tooEarly := map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(-300 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 2, sentAt: start.Add(-150 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 3, sentAt: start.Add(-140 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
	}}
	v = assessWindow(windowInput{
		signal: "KILL", windowStart: start, windowEnd: end, noLoss: true,
		sent: tooEarly, missing: []sentMarker{tooEarly["cc_s"][1], tooEarly["cc_s"][2]},
	})
	if !hasFailure(v, "over the 100ms limit") {
		t.Errorf("a contiguous loss with the oldest 150ms before the signal did not fire the span rule: %v", v.Failures)
	}

	// A delivered event in the middle of the missing run fails the order rule.
	hole := map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(-200 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 2, sentAt: start.Add(-50 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 3, sentAt: start.Add(-40 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
		{session: "cc_s", seq: 4, sentAt: start.Add(-30 * time.Millisecond), wall: 2 * time.Millisecond, exit: "ok"},
	}}
	v = assessWindow(windowInput{
		signal: "KILL", windowStart: start, windowEnd: end, noLoss: true,
		sent: hole, missing: []sentMarker{hole["cc_s"][1], hole["cc_s"][3]},
	})
	if !hasFailure(v, "not the most recent run") {
		t.Errorf("a delivered event between two missing events did not fire the order rule: %v", v.Failures)
	}

	// A loss after the new service is ready still fails.
	after := map[string][]sentMarker{"cc_s": {
		{session: "cc_s", seq: 1, sentAt: start.Add(2 * time.Second), wall: 2 * time.Millisecond, exit: "ok"},
	}}
	v = assessWindow(windowInput{
		signal: "KILL", windowStart: start, windowEnd: end, noLoss: true,
		sent: after, missing: after["cc_s"],
	})
	if !hasFailure(v, "after the new service was ready") {
		t.Errorf("a loss after the service was ready did not fire the after-ready rule: %v", v.Failures)
	}
}

// TestAssessWindowFailOpen checks the hook contract while the service is down.
func TestAssessWindowFailOpen(t *testing.T) {
	start := time.Now()
	end := start.Add(time.Second)

	slow := windowMarkers(start)
	slow["cc_s"][2].wall = 60 * time.Millisecond
	if v := assessWindow(windowInput{signal: "TERM", windowStart: start, windowEnd: end, noLoss: true, sent: slow}); len(v.Failures) == 0 {
		t.Error("a 60ms hook inside the window passed")
	}

	badExit := windowMarkers(start)
	badExit["cc_s"][2].exit = "exit status 1"
	if v := assessWindow(windowInput{signal: "TERM", windowStart: start, windowEnd: end, noLoss: true, sent: badExit}); len(v.Failures) == 0 {
		t.Error("a failing hook inside the window passed")
	}

	output := windowMarkers(start)
	output["cc_s"][2].wroteOutput = true
	if v := assessWindow(windowInput{signal: "TERM", windowStart: start, windowEnd: end, noLoss: true, sent: output}); len(v.Failures) == 0 {
		t.Error("a hook that wrote output inside the window passed")
	}
}

// TestHubOutageDurationPreset checks that the preset and --hub-outage alone
// make the load run for the whole outage plus a minute.
func TestHubOutageDurationPreset(t *testing.T) {
	opts, err := ScenarioOptions("hub-outage")
	if err != nil {
		t.Fatalf("ScenarioOptions: %v", err)
	}
	if want := opts.HubOffAfter + opts.HubOutage + time.Minute; opts.Duration != want {
		t.Errorf("preset duration = %s, want %s", opts.Duration, want)
	}

	opts, _ = ScenarioOptions("hub-outage")
	opts.Crucible = "crucible"
	opts.HubOutage = 5 * time.Minute
	opts.DurationSet = false
	if err := opts.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if want := opts.HubOffAfter + 5*time.Minute + time.Minute; opts.Duration != want {
		t.Errorf("--hub-outage 5m duration = %s, want %s", opts.Duration, want)
	}

	opts, _ = ScenarioOptions("hub-outage")
	opts.Crucible = "crucible"
	opts.Duration = 10 * time.Minute
	opts.DurationSet = true
	if err := opts.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if opts.Duration != 10*time.Minute {
		t.Errorf("explicit duration = %s, want 10m", opts.Duration)
	}
}

// TestServiceSettingsDiffers checks that the child service's non-default
// settings are reported against the shipped defaults.
func TestServiceSettingsDiffers(t *testing.T) {
	shipped := serviceSettings(DefaultOptions())
	if len(shipped.DiffersFromShipped) != 0 {
		t.Errorf("shipped service reports differences: %v", shipped.DiffersFromShipped)
	}

	child := DefaultOptions()
	child.ChildService = true
	child.CapBytes = 64 << 20
	settings := serviceSettings(child)
	if len(settings.DiffersFromShipped) == 0 {
		t.Fatal("child service reports no differences")
	}
	joined := strings.Join(settings.DiffersFromShipped, " ")
	if !strings.Contains(joined, "outbox cap") || !strings.Contains(joined, "forwarder backoff") {
		t.Errorf("differences do not mention cap and backoff: %v", settings.DiffersFromShipped)
	}
}

func TestMergeOrderSumsSessions(t *testing.T) {
	got := mergeOrder(
		OrderResult{Sessions: 2, Checked: 10, OK: true},
		OrderResult{Sessions: 3, Checked: 20, OK: true},
	)
	if got.Sessions != 5 {
		t.Errorf("sessions = %d, want 5", got.Sessions)
	}
	if got.Checked != 30 {
		t.Errorf("checked = %d, want 30", got.Checked)
	}
	if !got.OK {
		t.Error("OK = false, want true")
	}
}

func TestBaseEnvSetsPrivateHome(t *testing.T) {
	t.Setenv("HOME", "/real-home")
	env := baseEnv("/run", "/state", "/config", "/tmp", "/load-home")
	var homes, runtimes int
	for _, entry := range env {
		switch {
		case strings.HasPrefix(entry, "HOME="):
			homes++
			if entry != "HOME=/load-home" {
				t.Errorf("HOME = %q, want /load-home", entry)
			}
		case strings.HasPrefix(entry, "XDG_RUNTIME_DIR="):
			runtimes++
			if entry != "XDG_RUNTIME_DIR=/run" {
				t.Errorf("XDG_RUNTIME_DIR = %q, want /run", entry)
			}
		}
	}
	if homes != 1 {
		t.Errorf("HOME entries = %d, want 1", homes)
	}
	if runtimes != 1 {
		t.Errorf("XDG_RUNTIME_DIR entries = %d, want 1", runtimes)
	}
}

func TestSupportedPlatform(t *testing.T) {
	if !supportedPlatform("linux") {
		t.Error("linux should be supported")
	}
	if supportedPlatform("darwin") || supportedPlatform("windows") {
		t.Error("non-Linux should be refused")
	}
}

// writeTail writes s into a fresh log tail and returns the last n collapsed
// lines.
func writeTail(s string, byteLimit, n int) []string {
	buf := newTailBuffer(byteLimit)
	_, _ = buf.Write([]byte(s))
	return buf.LogTail(n)
}

func TestTailLines(t *testing.T) {
	lines := tailLines("a\nb\nc\nd\n", 2)
	if len(lines) != 2 || lines[0] != "c" || lines[1] != "d" {
		t.Errorf("tailLines = %v, want [c d]", lines)
	}

	collapsed := writeTail("same\nsame\nsame\nother\nother\nlast\n", serviceLogLimit, 200)
	want := []string{"same (repeated 3 times)", "other (repeated 2 times)", "last"}
	if len(collapsed) != len(want) {
		t.Fatalf("log tail = %v, want %v", collapsed, want)
	}
	for i := range want {
		if collapsed[i] != want[i] {
			t.Errorf("log tail[%d] = %q, want %q", i, collapsed[i], want[i])
		}
	}

	bounded := writeTail("one\ntwo\nthree\nfour\n", serviceLogLimit, 2)
	if len(bounded) != 2 || bounded[0] != "three" || bounded[1] != "four" {
		t.Errorf("bounded tail = %v, want [three four]", bounded)
	}
}

// TestTailBufferKeepsDistinctLinesAroundRepeats checks the reason for
// collapsing at write time: 10 000 identical lines must not push the distinct
// lines before and after them out of the byte cap.
func TestTailBufferKeepsDistinctLinesAroundRepeats(t *testing.T) {
	var b strings.Builder
	b.WriteString("first\n")
	for i := 0; i < 10_000; i++ {
		b.WriteString("same\n")
	}
	b.WriteString("last\n")

	got := writeTail(b.String(), serviceLogLimit, 200)
	want := []string{"first", "same (repeated 10000 times)", "last"}
	if len(got) != len(want) {
		t.Fatalf("tail = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("tail[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestTailBufferDropsLeadingFragment checks that a line cut at the front by the
// byte cap is dropped instead of reported as a fragment.
func TestTailBufferDropsLeadingFragment(t *testing.T) {
	buf := newTailBuffer(10)
	_, _ = buf.Write([]byte("0123456789ABCDEF")) // over the cap, no newline yet
	_, _ = buf.Write([]byte("\nreal\n"))

	got := buf.LogTail(200)
	if len(got) != 1 || got[0] != "real" {
		t.Errorf("tail = %v, want [real] (the leading fragment is dropped)", got)
	}
}

// TestCombineTailsMergesSpanningRepeat checks that a repeat spanning two tails
// is reported once with the total count.
func TestCombineTailsMergesSpanningRepeat(t *testing.T) {
	got := combineTails(
		[]string{"first", "same (repeated 2 times)"},
		[]string{"same (repeated 3 times)", "last"},
		200,
	)
	want := []string{"first", "same (repeated 5 times)", "last"}
	if len(got) != len(want) {
		t.Fatalf("combined = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("combined[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Different lines at the boundary stay separate.
	got = combineTails([]string{"a"}, []string{"b"}, 200)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("combined different tails = %v, want [a b]", got)
	}
}

func TestSamplerAverages(t *testing.T) {
	proc := newProcSampler(0)
	base := time.Now()
	for i := 0; i < 19; i++ {
		proc.addSample(base.Add(time.Duration(i)*10*time.Second), int64(10*(i+1)), float64(i))
	}
	firstRSS, lastRSS, firstCPU, lastCPU := proc.rssAverages()
	if firstRSS != 40 {
		t.Errorf("first-minute RSS = %d, want 40", firstRSS)
	}
	if lastRSS != 160 {
		t.Errorf("last-minute RSS = %d, want 160", lastRSS)
	}
	if firstCPU != 10 || lastCPU != 10 {
		t.Errorf("CPU averages = %v/%v, want 10/10", firstCPU, lastCPU)
	}

	ob := newOutboxSampler("unused")
	for i := 0; i < 19; i++ {
		ob.addSample(base.Add(time.Duration(i)*10*time.Second), int64(100*(i+1)))
	}
	firstOutbox, lastOutbox := ob.outboxAverages()
	if firstOutbox != 400 {
		t.Errorf("first-minute outbox = %d, want 400", firstOutbox)
	}
	if lastOutbox != 1600 {
		t.Errorf("last-minute outbox = %d, want 1600", lastOutbox)
	}
}

// TestPublishedCountExcludesGapFrames checks that a gap frame is not counted
// as a sent event: only its dropped count stands for sent events.
func TestPublishedCountExcludesGapFrames(t *testing.T) {
	stats := newStreamStats()
	ev := wireEvent{Kind: "tool.start", Session: "cc_s"}
	ev.Data.TranscriptPath = "/x/cc_s/1.jsonl"
	stats.addEvent(ev)
	gap := wireEvent{Kind: "gap"}
	gap.Data.Reason = "size"
	gap.Data.Dropped = 5
	stats.addEvent(gap)

	if got := publishedCount(stats); got != 6 {
		t.Errorf("publishedCount = %d, want 6 (1 event + 5 dropped, not the gap frame)", got)
	}
}

// TestProgressUsesCurrentValue checks that progress reads the latest sample,
// not the peak, while peaks are still available for the report.
func TestProgressUsesCurrentValue(t *testing.T) {
	base := time.Now()
	proc := newProcSampler(0)
	proc.addSample(base, 100, 0)
	proc.addSample(base.Add(time.Second), 200, 1)
	proc.addSample(base.Add(2*time.Second), 150, 2)
	rss, _, ok := proc.currentValue()
	if !ok || rss != 150 {
		t.Errorf("current RSS = %d (ok %t), want the latest 150", rss, ok)
	}
	if peak, _ := proc.peaks(); peak != 200 {
		t.Errorf("peak RSS = %d, want 200", peak)
	}

	ob := newOutboxSampler("unused")
	ob.addSample(base, 100)
	ob.addSample(base.Add(time.Second), 200)
	ob.addSample(base.Add(2*time.Second), 150)
	if got := ob.lastValue(); got != 150 {
		t.Errorf("current outbox = %d, want the latest 150", got)
	}
	if peak, _ := ob.peaks(); peak != 200 {
		t.Errorf("peak outbox = %d, want 200", peak)
	}
}

func TestMissingDetailsTextAndJSON(t *testing.T) {
	missing := make([]sentMarker, 0, 25)
	base := time.Now()
	for i := 1; i <= 25; i++ {
		missing = append(missing, sentMarker{
			session: "cc_s",
			seq:     int64(i),
			sentAt:  base.Add(time.Duration(i) * time.Millisecond),
			wall:    2 * time.Millisecond,
			exit:    "ok",
		})
	}
	details := missingDetails(missing, "")
	if len(details) != 25 {
		t.Fatalf("details = %d, want 25", len(details))
	}

	var text bytes.Buffer
	WriteReport(&text, Report{Missing: 25, MissingDetails: details})
	if !strings.Contains(text.String(), "first 20 of 25") {
		t.Errorf("text report does not cap the missing list:\n%s", text.String())
	}
	if strings.Contains(text.String(), "seq 21 ") {
		t.Error("text report printed the 21st missing event")
	}

	var jsonOut bytes.Buffer
	if err := WriteJSON(&jsonOut, Report{Missing: 25, MissingDetails: details}); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(decoded.MissingDetails) != 25 {
		t.Errorf("JSON missing details = %d, want 25", len(decoded.MissingDetails))
	}
}

// TestReportJSONFieldNames checks the renamed service-side counts: the JSON
// must expose published/published_non_gap and must not claim the tool saw acks
// or stores.
func TestReportJSONFieldNames(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteJSON(&buf, Report{
		Sent: 1, Published: 1, PublishedNonGap: 1,
		MissingFollowerDetails: []MissingDetail{{Session: "cc_s", Seq: 1}},
		IncompleteGaps:         1,
		LateGaps:               1,
		RejectedGaps:           1,
		HubRejectedGaps:        1,
		ShutdownGaps:           1,
		LatencyByMinute:        []LatencyMinute{{Minute: 0}},
		Phases: []PhaseReport{{
			Signal:         "KILL",
			KillLossSpanMs: 42,
			KillLossCount:  1,
		}},
	}); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{
		"published", "published_non_gap",
		"missing_follower_events", "incomplete_gaps", "late_gaps", "rejected_gaps", "hub_rejected_gaps", "shutdown_gaps",
		"latency_by_minute",
	} {
		if _, ok := raw[key]; !ok {
			t.Errorf("JSON is missing %q", key)
		}
	}
	for _, key := range []string{"acked", "stored", "missing_follower_before_socket_est"} {
		if _, ok := raw[key]; ok {
			t.Errorf("JSON still has %q", key)
		}
	}

	var phases []map[string]json.RawMessage
	if err := json.Unmarshal(raw["phases"], &phases); err != nil {
		t.Fatalf("decode phases: %v", err)
	}
	if len(phases) != 1 {
		t.Fatalf("phases = %d, want 1", len(phases))
	}
	for _, key := range []string{"kill_loss_span_ms", "kill_loss_count"} {
		if _, ok := phases[0][key]; !ok {
			t.Errorf("phase JSON is missing %q", key)
		}
	}
}

func TestReportTextListsNewGapCounts(t *testing.T) {
	var buf bytes.Buffer
	WriteReport(&buf, Report{
		LateGaps:        2,
		RejectedGaps:    3,
		HubRejectedGaps: 5,
		ShutdownGaps:    4,
		GapDropped:      map[string]int64{"late": 2, "rejected": 3, "hub-rejected": 5, "shutdown": 4},
	})
	text := buf.String()
	for _, want := range []string{
		"late gaps 2", "rejected gaps 3", "hub-rejected gaps 5", "shutdown gaps 4",
		"late=2", "rejected=3", "hub-rejected=5", "shutdown=4",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report text does not contain %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "likely before-socket") {
		t.Errorf("report still mentions the removed before-socket estimate:\n%s", text)
	}
}

func TestLatencyLargePrintedNextToOverall(t *testing.T) {
	var text bytes.Buffer
	WriteReport(&text, Report{
		Latency:      Latency{Count: 100, P99Ms: 5},
		LatencyLarge: Latency{Count: 4, P99Ms: 9},
	})
	if !strings.Contains(text.String(), "large-payload p99 9.00ms") {
		t.Errorf("large-payload p99 is not next to the overall p99:\n%s", text.String())
	}
}
