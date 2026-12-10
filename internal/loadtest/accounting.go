package loadtest

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/avislash/crucible/internal/hook"
)

// sentMarker identifies one event the tool sent, with the hook's outcome so a
// missing event can be reported with its wall time and exit.
type sentMarker struct {
	session     string
	seq         int64
	sentAt      time.Time
	wall        time.Duration
	exit        string // "ok" or the hook's error
	wroteOutput bool
}

type markerKey struct {
	session string
	seq     int64
}

func markerSetFromList(markers []sentMarker) map[markerKey]struct{} {
	set := make(map[markerKey]struct{}, len(markers))
	for _, m := range markers {
		set[markerKey{session: m.session, seq: m.seq}] = struct{}{}
	}
	return set
}

// missingResult is the sent markers that did not arrive, plus the shape of the
// loss: holes are missing markers that a delivered marker preceded (not the
// oldest end), and AfterNewest counts missing markers newer than every
// delivered marker of their session.
type missingResult struct {
	Missing     []sentMarker
	Holes       int64
	AfterNewest int64
}

// findMissingMarkers compares the sent markers with the hub's delivered
// markers. When a size/age trim happened, trimFrom and trimTo bound the dropped
// block; deliveries before trimFrom were already acknowledged before the trim,
// and deliveries after trimTo survived it. A missing marker newer than the
// oldest survivor is a hole in recent data; a missing marker sent before the
// trim that a delivered pre-trim marker followed is a hole too. Missing markers
// inside the trim block are the oldest end and are not holes.
func findMissingMarkers(sent map[string][]sentMarker, delivered map[string][]deliveredMarker, trimFrom, trimTo time.Time) missingResult {
	var res missingResult
	for session, markers := range sent {
		deliveredMarkers := delivered[session]
		seqs := make([]int64, 0, len(deliveredMarkers))
		var minSurvivor, maxDelivered, preTrimMax int64
		haveSurvivor, havePreTrim := false, false
		for _, dm := range deliveredMarkers {
			seqs = append(seqs, dm.seq)
			if dm.seq > maxDelivered {
				maxDelivered = dm.seq
			}
			if !trimFrom.IsZero() && dm.ts.Before(trimFrom) {
				if !havePreTrim || dm.seq > preTrimMax {
					preTrimMax = dm.seq
					havePreTrim = true
				}
			}
			survivedTrim := trimTo.IsZero() || !dm.ts.Before(trimTo)
			if survivedTrim && (!haveSurvivor || dm.seq < minSurvivor) {
				minSurvivor = dm.seq
				haveSurvivor = true
			}
		}
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })

		for _, m := range markers {
			if containsSeq(seqs, m.seq) {
				continue
			}
			res.Missing = append(res.Missing, m)
			hole := haveSurvivor && m.seq > minSurvivor
			if !hole && havePreTrim && !trimFrom.IsZero() && m.sentAt.Before(trimFrom) && m.seq < preTrimMax {
				hole = true
			}
			if hole {
				res.Holes++
			}
			if len(seqs) > 0 && m.seq > maxDelivered {
				res.AfterNewest++
			}
		}
	}
	sortMissing(res.Missing)
	return res
}

// deliveredMarkersFromSeqs adapts the follower's sequence-only view for a run
// with no hub (a custom scenario). There are no timestamps and no trim window,
// so holes are measured against the oldest delivered sequence.
func deliveredMarkersFromSeqs(delivered map[string][]int64) map[string][]deliveredMarker {
	out := make(map[string][]deliveredMarker, len(delivered))
	for session, seqs := range delivered {
		markers := make([]deliveredMarker, 0, len(seqs))
		for _, seq := range seqs {
			markers = append(markers, deliveredMarker{seq: seq})
		}
		out[session] = markers
	}
	return out
}

// findMissingSeqs compares the sent markers with delivered sequence numbers. It
// is used for the follower stream, where only the count matters.
func findMissingSeqs(sent map[string][]sentMarker, delivered map[string][]int64) []sentMarker {
	var missing []sentMarker
	for session, markers := range sent {
		seqs := append([]int64(nil), delivered[session]...)
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
		for _, m := range markers {
			if !containsSeq(seqs, m.seq) {
				missing = append(missing, m)
			}
		}
	}
	sortMissing(missing)
	return missing
}

func sortMissing(missing []sentMarker) {
	sort.Slice(missing, func(i, j int) bool {
		if !missing[i].sentAt.Equal(missing[j].sentAt) {
			return missing[i].sentAt.Before(missing[j].sentAt)
		}
		if missing[i].session != missing[j].session {
			return missing[i].session < missing[j].session
		}
		return missing[i].seq < missing[j].seq
	})
}

func containsSeq(sorted []int64, seq int64) bool {
	i := sort.Search(len(sorted), func(i int) bool { return sorted[i] >= seq })
	return i < len(sorted) && sorted[i] == seq
}

// gapTotal is the number of events a set of gaps stands for: the primary
// dropped count plus every folded reason.
func gapTotal(dropped map[string]int64) int64 {
	var total int64
	for _, n := range dropped {
		total += n
	}
	return total
}

func sortedReasons(dropped map[string]int64) string {
	parts := make([]string, 0, len(dropped))
	for reason, n := range dropped {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, n))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

func disallowedGapDropped(dropped map[string]int64) map[string]int64 {
	out := make(map[string]int64)
	for reason, n := range dropped {
		switch reason {
		case "size", "age":
			continue
		default:
			out[reason] += n
		}
	}
	return out
}

// lossInput is everything needed to judge event loss for one run.
type lossInput struct {
	// hubOutage allows size and age trim gaps to account for missing events.
	hubOutage bool
	// restart marks a restart pass. Shutdown, incomplete and late gaps are
	// expected losses while the service is down, so they are accepted up to
	// missingDuring, the number of sent markers missing in the service-down
	// window. Every recorded loss is also a missing marker, so a larger gap
	// count is over-counting.
	restart       bool
	missingDuring int64
	noLoss        bool
	sent          map[string][]sentMarker
	delivered     map[string][]deliveredMarker
	trimFrom      time.Time
	trimTo        time.Time
	gaps          int64
	gapDropped    map[string]int64
	// followerMissing is the number of sent markers the follower stream never
	// saw, and followerDropped says that stream was dropped as too slow. A
	// dropped follower's counts are already incomplete, so the follower check
	// is skipped for it.
	followerMissing int64
	followerDropped bool
}

// lossVerdict is the marker-based loss accounting.
type lossVerdict struct {
	Missing           []sentMarker
	Holes             int64
	AfterNewest       int64
	AllowedDropped    int64
	DisallowedDropped int64
	// Surplus is the accounted gap count minus the missing markers. A trim that
	// lands on an in-flight batch over-counts, so a positive surplus is
	// reported, not failed.
	Surplus int64
	// GapFailures are failures about gap reasons; MissingFailures are failures
	// about the missing set. Restart uses only GapFailures because its window
	// rule judges the missing set separately.
	GapFailures     []string
	MissingFailures []string
}

// assessLoss finds the missing markers and applies the no-loss rule:
//   - steady, overhead and custom runs: any gap fails, and every sent marker
//     must be delivered.
//   - restart: shutdown, incomplete and late gaps are expected while the
//     service is down, up to the number of markers missing during the window;
//     any other reason fails, and every other sent marker must be delivered.
//   - hub-outage: only size and age gaps may account for events; the missing
//     count must not exceed their dropped total, and the missing markers must
//     be the oldest end of each session (no holes).
func assessLoss(in lossInput) lossVerdict {
	found := findMissingMarkers(in.sent, in.delivered, in.trimFrom, in.trimTo)
	total := gapTotal(in.gapDropped)

	allowed := int64(0)
	if in.hubOutage {
		allowed = in.gapDropped["size"] + in.gapDropped["age"]
	}
	accounted := total
	if in.hubOutage {
		accounted = allowed
	}
	disallowed := total - allowed

	v := lossVerdict{
		Missing:           found.Missing,
		Holes:             found.Holes,
		AfterNewest:       found.AfterNewest,
		AllowedDropped:    allowed,
		DisallowedDropped: disallowed,
		Surplus:           accounted - int64(len(found.Missing)),
	}
	if !in.noLoss {
		return v
	}

	if in.hubOutage {
		if disallowed > 0 {
			v.GapFailures = append(v.GapFailures, fmt.Sprintf(
				"gap reasons other than size/age account for %d events (%s)",
				disallowed, sortedReasons(disallowedGapDropped(in.gapDropped))))
		}
		if int64(len(found.Missing)) > allowed {
			v.MissingFailures = append(v.MissingFailures, fmt.Sprintf(
				"%d sent events are missing but size/age gaps account for only %d",
				len(found.Missing), allowed))
		}
		if found.Holes > 0 {
			v.MissingFailures = append(v.MissingFailures, fmt.Sprintf(
				"%d missing events are not at the oldest end of their session (holes in recent data)",
				found.Holes))
		}
		// The size/age gap total can over-count by a few events when a trim
		// lands on an in-flight batch, and that surplus can hide a silent loss:
		// a hook that gave up before reaching the socket leaves no gap record.
		// So check the follower directly: every sent event it never saw must be
		// accounted for by a follower-visible gap (a cut-off frame, a late note,
		// a rejected or shutdown drop, or a queue or limit drop). A hub-rejected
		// gap is not counted here: the event was published before the hub
		// refused it. Anything beyond that the service never saw at all.
		if !in.followerDropped {
			followerVisible := in.gapDropped["incomplete"] + in.gapDropped["late"] +
				in.gapDropped["rejected"] + in.gapDropped["shutdown"] +
				in.gapDropped["queue"] + in.gapDropped["limit"]
			if unaccounted := in.followerMissing - followerVisible; unaccounted > 0 {
				v.MissingFailures = append(v.MissingFailures, fmt.Sprintf(
					"%d sent events were never published by the service and no gap records them", unaccounted))
			}
		}
		return v
	}

	if in.restart {
		// Hooks still running when the signal arrives are expected to fail
		// open; their losses are the "during" markers assessWindow counts. The
		// service can record them as shutdown, incomplete or late gaps, but
		// each such gap stands for a missing marker, so the gaps cannot exceed
		// the number of markers missing during the window.
		expected := in.gapDropped["shutdown"] + in.gapDropped["incomplete"] + in.gapDropped["late"]
		other := total - expected
		switch {
		case other > 0 || (in.gaps > 0 && total == 0):
			v.GapFailures = append(v.GapFailures, fmt.Sprintf(
				"gap reasons other than shutdown/incomplete/late are not allowed in a restart run (%d gaps: %s)",
				in.gaps, sortedReasons(in.gapDropped)))
		case expected > in.missingDuring:
			v.GapFailures = append(v.GapFailures, fmt.Sprintf(
				"%d shutdown/incomplete/late gaps exceed the %d events missing during the service-down window",
				expected, in.missingDuring))
		}
	} else if in.gaps > 0 || total > 0 {
		v.GapFailures = append(v.GapFailures, fmt.Sprintf(
			"gap events are not allowed in this scenario (%d gaps: %s)",
			in.gaps, sortedReasons(in.gapDropped)))
	}
	if len(found.Missing) > 0 {
		v.MissingFailures = append(v.MissingFailures, fmt.Sprintf(
			"%d sent events were not delivered", len(found.Missing)))
	}
	return v
}

// followerHookAccounting splits the follower-missing markers by the hook's
// budget. A marker whose hook ran over its 25ms deadline may have given up;
// the service's incomplete-frame gaps tell which of those it saw cut off, and
// its late gaps count the hooks that gave up before writing any frame byte and
// still managed to send a late note. Neither number is an estimate: both come
// from gap records the service stored.
func followerHookAccounting(missing []sentMarker, gapDropped map[string]int64) (overDeadline, fast, late, incomplete int64) {
	incomplete = gapDropped["incomplete"]
	late = gapDropped["late"]
	for _, m := range missing {
		if m.wall > hook.Deadline {
			overDeadline++
		} else {
			fast++
		}
	}
	return overDeadline, fast, late, incomplete
}

// minuteLatency groups hook wall times by minute from the first send, with the
// p99 and the share of hooks over the 25ms deadline. It lets a latency failure
// be tied to a period.
func minuteLatency(markers map[string][]sentMarker) []LatencyMinute {
	var all []sentMarker
	var first time.Time
	haveFirst := false
	for _, list := range markers {
		for _, m := range list {
			all = append(all, m)
			if !haveFirst || m.sentAt.Before(first) {
				first = m.sentAt
				haveFirst = true
			}
		}
	}
	if len(all) == 0 {
		return nil
	}

	type bucket struct {
		walls []time.Duration
		slow  int64
	}
	buckets := make(map[int]*bucket)
	maxMinute := 0
	for _, m := range all {
		minute := int(m.sentAt.Sub(first) / time.Minute)
		b := buckets[minute]
		if b == nil {
			b = &bucket{}
			buckets[minute] = b
		}
		b.walls = append(b.walls, m.wall)
		if m.wall > hook.Deadline {
			b.slow++
		}
		if minute > maxMinute {
			maxMinute = minute
		}
	}

	out := make([]LatencyMinute, 0, maxMinute+1)
	for minute := 0; minute <= maxMinute; minute++ {
		b := buckets[minute]
		if b == nil {
			continue
		}
		lat := percentiles(b.walls)
		count := int64(len(b.walls))
		share := 0.0
		if count > 0 {
			share = float64(b.slow) / float64(count) * 100
		}
		out = append(out, LatencyMinute{
			Minute:    minute,
			Count:     count,
			P99Ms:     lat.P99Ms,
			SlowHooks: b.slow,
			SlowShare: share,
		})
	}
	return out
}

// MissingDetail is one missing event with the hook's outcome.
type MissingDetail struct {
	Session     string  `json:"session"`
	Seq         int64   `json:"seq"`
	SentAt      string  `json:"sent_at"`
	WallMs      float64 `json:"wall_ms"`
	Exit        string  `json:"exit"`
	WroteOutput bool    `json:"wrote_output"`
	Phase       string  `json:"phase,omitempty"`
}

func missingDetails(missing []sentMarker, phase string) []MissingDetail {
	details := make([]MissingDetail, 0, len(missing))
	for _, m := range missing {
		details = append(details, MissingDetail{
			Session:     m.session,
			Seq:         m.seq,
			SentAt:      m.sentAt.UTC().Format(time.RFC3339Nano),
			WallMs:      float64(m.wall) / float64(time.Millisecond),
			Exit:        m.exit,
			WroteOutput: m.wroteOutput,
			Phase:       phase,
		})
	}
	return details
}

const (
	// killLossLimit is how long before the signal the oldest missing event may
	// have completed. The documented crash property is "the last batch, about
	// 50 ms"; 100 ms gives the batch interval plus the commit of the batch in
	// flight, without accepting an older loss.
	killLossLimit = 100 * time.Millisecond
	// failOpenLimit is the hook's fail-open budget: a hook must exit 0 with no
	// output within this time, even while the service is down.
	failOpenLimit = 50 * time.Millisecond
	// killOrderTolerance is how much later than the oldest missing event a
	// delivered event may have completed and still count as ordered before it.
	// The markers are ordered by hook exit time, but the service orders by
	// arrival; with many parallel loops a hook that exited a few milliseconds
	// after a lost one can still have reached the socket first.
	killOrderTolerance = 5 * time.Millisecond
)

// windowInput is one restart pass's marker set and service-down window.
type windowInput struct {
	signal      string
	windowStart time.Time
	windowEnd   time.Time
	noLoss      bool
	sent        map[string][]sentMarker
	missing     []sentMarker
}

// windowVerdict classifies the sent and missing markers around the service
// down window.
type windowVerdict struct {
	SentBefore    int64
	SentDuring    int64
	SentAfter     int64
	MissingBefore int64
	MissingDuring int64
	MissingAfter  int64
	// KillLossSpanMs is how long before the signal the oldest missing event
	// completed. KillLossCount is the number of missing events before the
	// signal. Both are set for a SIGKILL pass.
	KillLossSpanMs float64
	KillLossCount  int64
	WindowSeconds  float64
	WindowMaxMs    float64
	WindowBadExit  int64
	WindowOutput   int64
	Failures       []string
}

// windowMarker is one sent-before-signal marker, used for the SIGKILL
// most-recent-run check.
type windowMarker struct {
	completion time.Time
	missing    bool
}

// assessWindow applies the restart pass rule. The load runs through the
// service-down window; events sent inside it are expected to be lost (fail
// open), while events sent before the signal and after the new service accepts
// connections must be delivered.
func assessWindow(in windowInput) windowVerdict {
	missingSet := markerSetFromList(in.missing)
	var v windowVerdict
	var beforeMarkers []windowMarker

	for _, list := range in.sent {
		for _, m := range list {
			// A hook that was still running when the signal arrived may not
			// have finished writing its event. Treat it as part of the window:
			// only hooks that completed before the signal are "sent before".
			completion := m.sentAt.Add(m.wall)
			before := completion.Before(in.windowStart)
			after := !m.sentAt.Before(in.windowEnd)
			_, missing := missingSet[markerKey{session: m.session, seq: m.seq}]
			switch {
			case before:
				v.SentBefore++
				beforeMarkers = append(beforeMarkers, windowMarker{completion: completion, missing: missing})
			case after:
				v.SentAfter++
			default:
				v.SentDuring++
			}

			if missing {
				switch {
				case before:
					v.MissingBefore++
				case after:
					v.MissingAfter++
				default:
					v.MissingDuring++
				}
			}

			if !before && !after {
				if ms := float64(m.wall) / float64(time.Millisecond); ms > v.WindowMaxMs {
					v.WindowMaxMs = ms
				}
				if m.exit != "ok" {
					v.WindowBadExit++
				}
				if m.wroteOutput {
					v.WindowOutput++
				}
			}
		}
	}

	v.WindowSeconds = in.windowEnd.Sub(in.windowStart).Seconds()

	// Hooks must keep the fail-open contract while the service is down,
	// whether or not the loss rule is enabled.
	if v.WindowBadExit > 0 {
		v.Failures = append(v.Failures, fmt.Sprintf("%d hooks run while the service was down did not exit 0", v.WindowBadExit))
	}
	if v.WindowOutput > 0 {
		v.Failures = append(v.Failures, fmt.Sprintf("%d hooks run while the service was down wrote output", v.WindowOutput))
	}
	if v.WindowMaxMs > msFloat(failOpenLimit) {
		v.Failures = append(v.Failures, fmt.Sprintf("a hook run while the service was down took %.2fms, over the %.0fms fail-open limit", v.WindowMaxMs, msFloat(failOpenLimit)))
	}

	if !in.noLoss {
		return v
	}
	switch in.signal {
	case "TERM":
		if v.MissingBefore > 0 {
			v.Failures = append(v.Failures, fmt.Sprintf("SIGTERM: %d events sent before the signal were not delivered", v.MissingBefore))
		}
		if v.MissingAfter > 0 {
			v.Failures = append(v.Failures, fmt.Sprintf("%d events sent after the new service was ready were not delivered", v.MissingAfter))
		}
	case "KILL":
		// The missing events must be the most recent run of what was sent
		// before the signal: no delivered event may have completed after the
		// oldest missing one, across all sessions. The oldest missing one must
		// also have completed within the crash window.
		var oldest time.Time
		haveOldest := false
		for _, wm := range beforeMarkers {
			if wm.missing && (!haveOldest || wm.completion.Before(oldest)) {
				oldest = wm.completion
				haveOldest = true
			}
		}
		if haveOldest {
			v.KillLossCount = v.MissingBefore
			v.KillLossSpanMs = float64(in.windowStart.Sub(oldest)) / float64(time.Millisecond)
			for _, wm := range beforeMarkers {
				if !wm.missing && wm.completion.After(oldest.Add(killOrderTolerance)) {
					v.Failures = append(v.Failures, "SIGKILL: a delivered event completed after a missing one; the loss is not the most recent run")
					break
				}
			}
			if v.KillLossSpanMs > msFloat(killLossLimit) {
				v.Failures = append(v.Failures, fmt.Sprintf(
					"SIGKILL: oldest missing event completed %.1fms before the signal, over the %.0fms limit",
					v.KillLossSpanMs, msFloat(killLossLimit)))
			}
		}
		if v.MissingAfter > 0 {
			v.Failures = append(v.Failures, fmt.Sprintf("%d events sent after the new service was ready were not delivered", v.MissingAfter))
		}
	}
	return v
}
