package loadtest

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"time"
)

// Latency summarizes hook wall times, from process spawn to exit.
type Latency struct {
	Count  int64   `json:"count"`
	P50Ms  float64 `json:"p50_ms"`
	P90Ms  float64 `json:"p90_ms"`
	P99Ms  float64 `json:"p99_ms"`
	MaxMs  float64 `json:"max_ms"`
	Median float64 `json:"median_ms"`
}

// LatencyMinute is one minute of hook wall times, so a latency failure can be
// tied to a period.
type LatencyMinute struct {
	Minute    int     `json:"minute"`
	Count     int64   `json:"count"`
	P99Ms     float64 `json:"p99_ms"`
	SlowHooks int64   `json:"slow_hooks_over_25ms"`
	SlowShare float64 `json:"slow_share_percent"`
}

// OrderResult is the outcome of one per-session delivery order check.
type OrderResult struct {
	Checked    int64    `json:"checked"`
	Sessions   int      `json:"sessions"`
	Violations int64    `json:"violations"`
	OK         bool     `json:"ok"`
	Examples   []string `json:"examples,omitempty"`
}

// ServiceSettings records the wiring a run used, and how it differs from the
// shipped "crucible service run" defaults.
type ServiceSettings struct {
	OutboxMaxBytes            int64    `json:"outbox_max_bytes"`
	ForwarderInitialBackoffMs float64  `json:"forwarder_initial_backoff_ms"`
	ForwarderMaxBackoffMs     float64  `json:"forwarder_max_backoff_ms"`
	TrimIntervalSeconds       float64  `json:"trim_interval_seconds"`
	DiffersFromShipped        []string `json:"differs_from_shipped,omitempty"`
}

// PhaseReport is one restart pass (one signal).
type PhaseReport struct {
	Signal          string           `json:"signal"`
	Sent            int64            `json:"sent"`
	Published       int64            `json:"published"`
	PublishedNonGap int64            `json:"published_non_gap"`
	Delivered       int64            `json:"delivered"`
	DeliveredUnique int64            `json:"delivered_unique"`
	Missing         int64            `json:"missing"`
	MissingFollower int64            `json:"missing_follower"`
	Holes           int64            `json:"holes"`
	AfterNewest     int64            `json:"missing_after_newest_delivered"`
	Surplus         int64            `json:"surplus"`
	Gaps            int64            `json:"gaps"`
	GapDropped      map[string]int64 `json:"gap_dropped,omitempty"`
	MissingDetails  []MissingDetail  `json:"missing_events,omitempty"`
	// MissingFollowerDetails identifies the sent markers this pass's follower
	// stream never saw.
	MissingFollowerDetails      []MissingDetail `json:"missing_follower_events,omitempty"`
	MissingFollowerOverDeadline int64           `json:"missing_follower_hooks_over_25ms"`
	MissingFollowerFast         int64           `json:"missing_follower_fast"`
	IncompleteGaps              int64           `json:"incomplete_gaps"`
	LateGaps                    int64           `json:"late_gaps"`
	RejectedGaps                int64           `json:"rejected_gaps"`
	HubRejectedGaps             int64           `json:"hub_rejected_gaps"`
	ShutdownGaps                int64           `json:"shutdown_gaps"`
	SlowHooks                   int64           `json:"slow_hooks_over_25ms"`

	// The service-down window, from sending the signal until the new service
	// accepts connections.
	WindowSeconds  float64 `json:"window_seconds"`
	SentBefore     int64   `json:"sent_before_signal"`
	SentDuring     int64   `json:"sent_during_window"`
	SentAfter      int64   `json:"sent_after_ready"`
	MissingBefore  int64   `json:"missing_before_signal"`
	MissingDuring  int64   `json:"missing_during_window"`
	MissingAfter   int64   `json:"missing_after_ready"`
	KillLossSpanMs float64 `json:"kill_loss_span_ms"`
	KillLossCount  int64   `json:"kill_loss_count"`
	WindowMaxMs    float64 `json:"window_hook_max_ms"`
	WindowBadExit  int64   `json:"window_hook_bad_exit"`
	WindowOutput   int64   `json:"window_hook_output"`

	OrderFollower OrderResult `json:"order_follower"`
	OrderHub      OrderResult `json:"order_hub"`

	RSSFirstMinuteAvgBytes    int64          `json:"rss_first_minute_avg_bytes"`
	RSSLastMinuteAvgBytes     int64          `json:"rss_last_minute_avg_bytes"`
	CPUFirstMinuteAvgPct      float64        `json:"cpu_first_minute_avg_percent"`
	CPULastMinuteAvgPct       float64        `json:"cpu_last_minute_avg_percent"`
	OutboxFirstMinuteAvgBytes int64          `json:"outbox_first_minute_avg_bytes"`
	OutboxLastMinuteAvgBytes  int64          `json:"outbox_last_minute_avg_bytes"`
	RSSSeries                 []RSSSample    `json:"rss_series,omitempty"`
	OutboxSeries              []OutboxSample `json:"outbox_series,omitempty"`

	PeakRSSBytes    int64   `json:"peak_rss_bytes"`
	PeakCPUPct      float64 `json:"peak_cpu_percent"`
	PeakOutboxBytes int64   `json:"peak_outbox_bytes"`
	OutboxRemaining int64   `json:"outbox_remaining"`

	ServiceLogTail  []string        `json:"service_log_tail,omitempty"`
	LatencyByMinute []LatencyMinute `json:"latency_by_minute,omitempty"`
	P50Ms           float64         `json:"p50_ms"`
	P99Ms           float64         `json:"p99_ms"`
	Pass            bool            `json:"pass"`
	Failures        []string        `json:"failures,omitempty"`
}

// Report is the result of one load run.
type Report struct {
	Scenario        string  `json:"scenario"`
	Loops           int     `json:"loops"`
	RequestedRate   float64 `json:"requested_rate"`
	AchievedRate    float64 `json:"achieved_rate"`
	DurationSeconds float64 `json:"duration_seconds"`
	Sent            int64   `json:"sent"`
	// Published and PublishedNonGap are service-side counts from the follower
	// stream: events the service published after storing them. The tool cannot
	// see the hook's acknowledgement, so these are not acks.
	Published       int64            `json:"published"`
	PublishedNonGap int64            `json:"published_non_gap"`
	Delivered       int64            `json:"delivered"`
	DeliveredUnique int64            `json:"delivered_unique"`
	Duplicates      int64            `json:"duplicates"`
	Gaps            int64            `json:"gaps"`
	GapDropped      map[string]int64 `json:"gap_dropped,omitempty"`
	// Missing is the number of sent markers that never reached the hub (or the
	// follower when there is no hub). MissingFollower is the same check against
	// the follower stream.
	Missing         int64           `json:"missing"`
	MissingFollower int64           `json:"missing_follower"`
	Holes           int64           `json:"holes"`
	AfterNewest     int64           `json:"missing_after_newest_delivered"`
	Surplus         int64           `json:"surplus"`
	MissingDetails  []MissingDetail `json:"missing_events,omitempty"`
	// MissingFollowerDetails identifies the sent markers the follower stream
	// never saw. They are the same markers as MissingFollower, with timings.
	MissingFollowerDetails []MissingDetail `json:"missing_follower_events,omitempty"`
	// MissingFollowerOverDeadline counts follower-missing markers whose hook
	// used its full 25ms budget. IncompleteGaps and LateGaps are the service's
	// counts of cut-off frames and late notes; both are real gap records, not
	// estimates. RejectedGaps and ShutdownGaps count frames the service read
	// but dropped. HubRejectedGaps counts stored events the hub refused after
	// repeated tries; they were published to the follower, so they are not
	// follower losses.
	MissingFollowerOverDeadline int64           `json:"missing_follower_hooks_over_25ms"`
	MissingFollowerFast         int64           `json:"missing_follower_fast"`
	IncompleteGaps              int64           `json:"incomplete_gaps"`
	LateGaps                    int64           `json:"late_gaps"`
	RejectedGaps                int64           `json:"rejected_gaps"`
	HubRejectedGaps             int64           `json:"hub_rejected_gaps"`
	ShutdownGaps                int64           `json:"shutdown_gaps"`
	SlowHooks                   int64           `json:"slow_hooks_over_25ms"`
	Latency                     Latency         `json:"latency"`
	LatencySmall                Latency         `json:"latency_small"`
	LatencyLarge                Latency         `json:"latency_large"`
	LatencyByMinute             []LatencyMinute `json:"latency_by_minute,omitempty"`
	OrderFollower               OrderResult     `json:"order_follower"`
	OrderHub                    OrderResult     `json:"order_hub"`

	RSSFirstMinuteAvgBytes    int64          `json:"rss_first_minute_avg_bytes"`
	RSSLastMinuteAvgBytes     int64          `json:"rss_last_minute_avg_bytes"`
	CPUFirstMinuteAvgPct      float64        `json:"cpu_first_minute_avg_percent"`
	CPULastMinuteAvgPct       float64        `json:"cpu_last_minute_avg_percent"`
	OutboxFirstMinuteAvgBytes int64          `json:"outbox_first_minute_avg_bytes"`
	OutboxLastMinuteAvgBytes  int64          `json:"outbox_last_minute_avg_bytes"`
	RSSSeries                 []RSSSample    `json:"rss_series,omitempty"`
	OutboxSeries              []OutboxSample `json:"outbox_series,omitempty"`

	PeakRSSBytes    int64           `json:"peak_rss_bytes"`
	PeakCPUPct      float64         `json:"peak_cpu_percent"`
	PeakOutboxBytes int64           `json:"peak_outbox_bytes"`
	OutboxRemaining int64           `json:"outbox_remaining"`
	ServicePID      int             `json:"service_pid"`
	ServiceChild    bool            `json:"service_child_process"`
	ServiceSettings ServiceSettings `json:"service_settings"`
	ServiceLogTail  []string        `json:"service_log_tail,omitempty"`
	Pass            bool            `json:"pass"`
	Failures        []string        `json:"failures,omitempty"`
	Notes           []string        `json:"notes,omitempty"`
	Phases          []PhaseReport   `json:"phases,omitempty"`
}

// percentiles computes the latency summary from raw durations. The slice is
// sorted in place.
func percentiles(d []time.Duration) Latency {
	if len(d) == 0 {
		return Latency{}
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	at := func(p float64) float64 {
		idx := int(float64(len(d)-1) * p)
		return float64(d[idx]) / float64(time.Millisecond)
	}
	return Latency{
		Count:  int64(len(d)),
		P50Ms:  at(0.50),
		Median: at(0.50),
		P90Ms:  at(0.90),
		P99Ms:  at(0.99),
		MaxMs:  float64(d[len(d)-1]) / float64(time.Millisecond),
	}
}

// WriteReport prints a human-readable summary.
func WriteReport(w io.Writer, r Report) {
	_, _ = fmt.Fprintf(w, "scenario: %s\n", r.Scenario)
	_, _ = fmt.Fprintf(w, "loops: %d   requested rate: %.0f/s   achieved rate: %.0f/s   load: %.1fs\n",
		r.Loops, r.RequestedRate, r.AchievedRate, r.DurationSeconds)
	_, _ = fmt.Fprintf(w, "sent: %d   published: %d   published non-gap: %d   delivered: %d   unique: %d   duplicates: %d\n",
		r.Sent, r.Published, r.PublishedNonGap, r.Delivered, r.DeliveredUnique, r.Duplicates)
	if len(r.GapDropped) > 0 {
		_, _ = fmt.Fprintf(w, "gaps: %d   dropped: %s\n", r.Gaps, sortedReasons(r.GapDropped))
	} else {
		_, _ = fmt.Fprintf(w, "gaps: %d\n", r.Gaps)
	}
	_, _ = fmt.Fprintf(w, "missing: hub %d   follower %d   holes %d   after newest delivered %d   surplus %d   slow hooks (wall >25ms): %d\n",
		r.Missing, r.MissingFollower, r.Holes, r.AfterNewest, r.Surplus, r.SlowHooks)
	if r.MissingFollower > 0 || r.IncompleteGaps > 0 || r.LateGaps > 0 || r.RejectedGaps > 0 || r.HubRejectedGaps > 0 || r.ShutdownGaps > 0 {
		_, _ = fmt.Fprintf(w, "missing follower hooks: over 25ms %d, fast %d, incomplete-frame gaps %d, late gaps %d, rejected gaps %d, hub-rejected gaps %d, shutdown gaps %d\n",
			r.MissingFollowerOverDeadline, r.MissingFollowerFast, r.IncompleteGaps, r.LateGaps, r.RejectedGaps, r.HubRejectedGaps, r.ShutdownGaps)
	}
	large := ""
	if r.LatencyLarge.Count > 0 {
		large = fmt.Sprintf("   large-payload p99 %.2fms", r.LatencyLarge.P99Ms)
	}
	_, _ = fmt.Fprintf(w, "hook wall time: p50 %.2fms  p90 %.2fms  p99 %.2fms  max %.2fms  (n=%d)%s\n",
		r.Latency.P50Ms, r.Latency.P90Ms, r.Latency.P99Ms, r.Latency.MaxMs, r.Latency.Count, large)
	if r.LatencySmall.Count > 0 {
		_, _ = fmt.Fprintf(w, "  small payloads (<=64 KiB): p50 %.2fms  p99 %.2fms  max %.2fms  (n=%d)\n",
			r.LatencySmall.P50Ms, r.LatencySmall.P99Ms, r.LatencySmall.MaxMs, r.LatencySmall.Count)
	}
	if r.LatencyLarge.Count > 0 {
		_, _ = fmt.Fprintf(w, "  large payloads (>64 KiB): p50 %.2fms  p99 %.2fms  max %.2fms  (n=%d)\n",
			r.LatencyLarge.P50Ms, r.LatencyLarge.P99Ms, r.LatencyLarge.MaxMs, r.LatencyLarge.Count)
	}
	printMinuteLatency(w, r.LatencyByMinute)
	_, _ = fmt.Fprintf(w, "order: follower %s (%d sessions, %d checked, %d violations)   hub %s\n",
		okWord(r.OrderFollower.OK), r.OrderFollower.Sessions, r.OrderFollower.Checked, r.OrderFollower.Violations,
		okWord(r.OrderHub.OK))
	_, _ = fmt.Fprintf(w, "service RSS: first-minute avg %.1f MiB, last-minute avg %.1f MiB, peak %.1f MiB; CPU: first-minute avg %.0f%%, last-minute avg %.0f%%, peak %.0f%%\n",
		float64(r.RSSFirstMinuteAvgBytes)/(1<<20), float64(r.RSSLastMinuteAvgBytes)/(1<<20), float64(r.PeakRSSBytes)/(1<<20),
		r.CPUFirstMinuteAvgPct, r.CPULastMinuteAvgPct, r.PeakCPUPct)
	_, _ = fmt.Fprintf(w, "outbox: first-minute avg %.1f MiB, last-minute avg %.1f MiB, peak %.1f MiB, left %d\n",
		float64(r.OutboxFirstMinuteAvgBytes)/(1<<20), float64(r.OutboxLastMinuteAvgBytes)/(1<<20),
		float64(r.PeakOutboxBytes)/(1<<20), r.OutboxRemaining)
	if r.ServiceSettings.OutboxMaxBytes > 0 {
		_, _ = fmt.Fprintf(w, "service settings: outbox cap %.0f MiB, forwarder %.0fms/%.0fms, trim %.0fs\n",
			float64(r.ServiceSettings.OutboxMaxBytes)/(1<<20),
			r.ServiceSettings.ForwarderInitialBackoffMs, r.ServiceSettings.ForwarderMaxBackoffMs,
			r.ServiceSettings.TrimIntervalSeconds)
		for _, diff := range r.ServiceSettings.DiffersFromShipped {
			_, _ = fmt.Fprintf(w, "  differs from shipped: %s\n", diff)
		}
	}
	if len(r.ServiceLogTail) > 0 {
		_, _ = fmt.Fprintln(w, "service stderr tail:")
		for _, line := range r.ServiceLogTail {
			_, _ = fmt.Fprintf(w, "  %s\n", line)
		}
	}
	printMissing(w, "missing events", r.MissingDetails, 20)
	printMissing(w, "missing follower events", r.MissingFollowerDetails, 20)
	for _, note := range r.Notes {
		_, _ = fmt.Fprintf(w, "note: %s\n", note)
	}
	if len(r.Phases) > 0 {
		_, _ = fmt.Fprintln(w, "restart passes:")
		for _, p := range r.Phases {
			_, _ = fmt.Fprintf(w, "  %s: sent %d, published %d, delivered %d, missing %d (holes %d, surplus %d), window %.0fms, sent before/during/after %d/%d/%d, missing before/during/after %d/%d/%d, kill loss span %.1fms (count %d), window hook max %.2fms, p50 %.2fms, p99 %.2fms, %s\n",
				p.Signal, p.Sent, p.Published, p.Delivered, p.Missing, p.Holes, p.Surplus,
				p.WindowSeconds*1000, p.SentBefore, p.SentDuring, p.SentAfter,
				p.MissingBefore, p.MissingDuring, p.MissingAfter, p.KillLossSpanMs, p.KillLossCount,
				p.WindowMaxMs, p.P50Ms, p.P99Ms, okWord(p.Pass))
			printMinuteLatency(w, p.LatencyByMinute)
			if p.MissingFollower > 0 || p.IncompleteGaps > 0 || p.LateGaps > 0 || p.RejectedGaps > 0 || p.HubRejectedGaps > 0 || p.ShutdownGaps > 0 {
				_, _ = fmt.Fprintf(w, "    follower hooks: over 25ms %d, fast %d, incomplete-frame gaps %d, late gaps %d, rejected gaps %d, hub-rejected gaps %d, shutdown gaps %d\n",
					p.MissingFollowerOverDeadline, p.MissingFollowerFast, p.IncompleteGaps, p.LateGaps, p.RejectedGaps, p.HubRejectedGaps, p.ShutdownGaps)
			}
			for _, f := range p.Failures {
				_, _ = fmt.Fprintf(w, "    failed: %s\n", f)
			}
		}
	}
	if r.Pass {
		_, _ = fmt.Fprintln(w, "PASS")
		return
	}
	_, _ = fmt.Fprintln(w, "FAIL")
	for _, f := range r.Failures {
		_, _ = fmt.Fprintf(w, "  failed: %s\n", f)
	}
}

func printMinuteLatency(w io.Writer, series []LatencyMinute) {
	if len(series) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w, "latency by minute:")
	for _, m := range series {
		_, _ = fmt.Fprintf(w, "  minute %d: p99 %.2fms  slow %.1f%% (%d/%d)\n",
			m.Minute, m.P99Ms, m.SlowShare, m.SlowHooks, m.Count)
	}
}

func printMissing(w io.Writer, title string, details []MissingDetail, limit int) {
	if len(details) == 0 {
		return
	}
	shown := details
	if len(shown) > limit {
		shown = shown[:limit]
	}
	_, _ = fmt.Fprintf(w, "%s (first %d of %d):\n", title, len(shown), len(details))
	for _, d := range shown {
		_, _ = fmt.Fprintf(w, "  %s seq %d sent %s wall %.2fms exit %s output %t\n",
			d.Session, d.Seq, d.SentAt, d.WallMs, d.Exit, d.WroteOutput)
	}
}

// WriteJSON prints the report as one JSON object.
func WriteJSON(w io.Writer, r Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}

func okWord(ok bool) string {
	if ok {
		return "ok"
	}
	return "BROKEN"
}
