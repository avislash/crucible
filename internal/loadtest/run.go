package loadtest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/avislash/crucible/internal/hook"
	"github.com/avislash/crucible/internal/outbox"
)

const (
	// childInitialBackoff and childMaxBackoff are the forwarder retry delays
	// used by the child service. The shipped service command uses 1s/30s;
	// shorter values keep a short outage run quick to drain.
	childInitialBackoff = 250 * time.Millisecond
	childMaxBackoff     = 2 * time.Second
	// drainStableSamples is how many consecutive empty outbox reads confirm
	// that the service has finished flushing.
	drainStableSamples = 5
	// drainPollInterval is the pause between outbox reads while draining.
	drainPollInterval = 100 * time.Millisecond
	// publishStableWindow is how long the published count must stay unchanged
	// before the tool concludes that no more events will be published.
	publishStableWindow = 2 * time.Second
	// publishTimeout bounds the wait for the service to publish accepted events.
	publishTimeout = 30 * time.Second
)

// supportedPlatform reports whether the tool can run on goos. It reads /proc,
// so Linux only.
func supportedPlatform(goos string) bool { return goos == "linux" }

// runDirs is one run's private set of XDG folders.
type runDirs struct {
	root         string
	xdgRuntime   string
	runtimeDir   string
	stateHome    string
	configHome   string
	tmpDir       string
	home         string
	outboxPath   string
	eventsSocket string
}

func newRunDirs() (*runDirs, error) {
	root, err := os.MkdirTemp("", "crucible-load-")
	if err != nil {
		return nil, fmt.Errorf("loadtest: create temp folder: %w", err)
	}
	d := &runDirs{
		root:       root,
		xdgRuntime: filepath.Join(root, "runtime"),
		stateHome:  filepath.Join(root, "state"),
		configHome: filepath.Join(root, "config"),
		tmpDir:     filepath.Join(root, "tmp"),
		home:       filepath.Join(root, "home"),
	}
	d.runtimeDir = filepath.Join(d.xdgRuntime, "crucible")
	d.outboxPath = filepath.Join(d.stateHome, "crucible", "outbox.db")
	d.eventsSocket = hook.EventsSocketPath(d.runtimeDir)
	for _, dir := range []string{d.xdgRuntime, d.stateHome, d.configHome, d.tmpDir, d.home} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			_ = os.RemoveAll(root)
			return nil, fmt.Errorf("loadtest: create %s: %w", dir, err)
		}
	}
	return d, nil
}

func (d *runDirs) cleanup() { _ = os.RemoveAll(d.root) }

// Run runs one load scenario and returns its report. stderr receives progress
// and diagnostics; the caller prints the report.
func Run(ctx context.Context, opts Options, stderr io.Writer) (Report, error) {
	if !supportedPlatform(runtime.GOOS) {
		return Report{}, fmt.Errorf("loadtest: only Linux is supported because the tool reads /proc")
	}
	if err := opts.normalize(); err != nil {
		return Report{}, err
	}
	if opts.Scenario == "restart" {
		return runRestart(ctx, opts, stderr)
	}
	return runOnce(ctx, opts, stderr)
}

func runOnce(ctx context.Context, opts Options, stderr io.Writer) (Report, error) {
	dirs, err := newRunDirs()
	if err != nil {
		return Report{}, err
	}
	defer dirs.cleanup()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	env := baseEnv(dirs.xdgRuntime, dirs.stateHome, dirs.configHome, dirs.tmpDir, dirs.home)

	var hub *fakeHub
	hubURL := ""
	if opts.Hub && opts.Service {
		hub, err = newFakeHub()
		if err != nil {
			return Report{}, fmt.Errorf("loadtest: start hub: %w", err)
		}
		defer func() { _ = hub.Close() }()
		hubURL = hub.URL()
	}

	var svc serviceHandle
	if opts.Service {
		if opts.ChildService {
			svc, err = startChildService(dirs.runtimeDir, dirs.outboxPath, dirs.eventsSocket,
				hubURL, opts.CapBytes, childInitialBackoff, childMaxBackoff, 0)
		} else {
			svc, err = startBinaryService(opts.Crucible, dirs.eventsSocket, hubURL, env)
		}
		if err != nil {
			return Report{}, err
		}
		defer func() {
			if stopErr := svc.Stop(context.Background()); stopErr != nil {
				_, _ = fmt.Fprintf(stderr, "loadtest: %v\n", stopErr)
			}
		}()
		if err := svc.WaitReady(runCtx); err != nil {
			return Report{}, err
		}
	}

	stats := newStreamStats()
	var fol *follower
	if svc != nil {
		fol = newFollower(dirs.eventsSocket, stats)
		fol.start(runCtx)
		if err := fol.waitReady(runCtx, 5*time.Second); err != nil {
			return Report{}, err
		}
	}

	var reader *outbox.Outbox
	if svc != nil {
		reader, err = openOutboxReader(runCtx, dirs.outboxPath)
		if err != nil {
			return Report{}, err
		}
		defer func() { _ = reader.Close() }()
	}

	samplerCtx, stopSamplers := context.WithCancel(context.Background())
	defer stopSamplers()
	var proc *procSampler
	var obSize *outboxSampler
	if svc != nil {
		proc = newProcSampler(svc.PID())
		go proc.run(samplerCtx, time.Second)
		obSize = newOutboxSampler(dirs.outboxPath)
		go obSize.run(samplerCtx, time.Second)
	}

	start := time.Now()
	if hub != nil && opts.HubOffAfter > 0 {
		go scheduleOutage(samplerCtx, hub, start.Add(opts.HubOffAfter), start.Add(opts.HubOffAfter+opts.HubOutage), stderr)
	}

	gens, envs := makeLoops(opts.Loops, env)
	limiter := newRateLimiter(opts.Rate)
	drv := newDriver(runCtx, opts.Crucible, limiter, opts.Events)
	if opts.Duration > 0 && opts.Events == 0 {
		drv.setDeadline(start.Add(opts.Duration))
	}

	go progress(samplerCtx, opts.ProgressInterval, stderr, drv, stats, hub, proc, obSize, start)

	drv.start(gens, envs)
	drv.wait()
	elapsed := time.Since(start)

	// Wait until the service has published every event it accepted. Publish
	// happens after the store, so this means its queue is empty. Only then is
	// the outbox drain check meaningful: stopping the service while its queue
	// still held events would flush them after the drain and report them as
	// lost.
	if fol != nil {
		if err := waitPublished(runCtx, stats, 0, drv.sent.Load(), publishTimeout); err != nil {
			_, _ = fmt.Fprintf(stderr, "loadtest: %v\n", err)
		}
	}
	sleepCtx(runCtx, 2*drainPollInterval)

	if hub != nil {
		hubWait := opts.DrainTimeout
		if opts.HubOffAfter > 0 {
			if until := time.Until(start.Add(opts.HubOffAfter + opts.HubOutage)); until > 0 {
				hubWait = until + opts.DrainTimeout
			}
		}
		if err := waitFor(runCtx, hubWait, 50*time.Millisecond, "the hub to come back", hub.On); err != nil {
			return Report{}, err
		}
		if err := waitDrain(runCtx, reader, opts.DrainTimeout); err != nil {
			return Report{}, err
		}
	}

	var logTail []string
	if svc != nil {
		if err := svc.Stop(context.Background()); err != nil {
			_, _ = fmt.Fprintf(stderr, "loadtest: %v\n", err)
		}
		if fol != nil {
			fol.wait(runCtx, 10*time.Second)
		}
		logTail = svc.LogTail(200)
		stopSamplers()
	}

	rep := buildReport(opts, drv, stats, hub, proc, obSize, reader, elapsed, logTail)
	rep.Scenario = opts.Scenario
	if rep.Scenario == "" {
		rep.Scenario = "custom"
	}
	return rep, nil
}

func runRestart(ctx context.Context, opts Options, stderr io.Writer) (Report, error) {
	signals := []string{"TERM", "KILL"}
	switch opts.Signal {
	case "TERM":
		signals = []string{"TERM"}
	case "KILL":
		signals = []string{"KILL"}
	}

	rep := Report{
		Scenario:        "restart",
		Loops:           opts.Loops,
		RequestedRate:   opts.Rate,
		Pass:            true,
		GapDropped:      map[string]int64{},
		OrderFollower:   OrderResult{OK: true},
		OrderHub:        OrderResult{OK: true},
		ServiceSettings: serviceSettings(opts),
	}
	start := time.Now()
	var latencies []time.Duration
	for _, signal := range signals {
		pass, err := runRestartPass(ctx, opts, signal, stderr)
		if err != nil {
			return Report{}, err
		}
		phase := pass.phase
		rep.Phases = append(rep.Phases, phase)
		rep.Sent += phase.Sent
		rep.Published += phase.Published
		rep.PublishedNonGap += phase.PublishedNonGap
		rep.Delivered += phase.Delivered
		rep.DeliveredUnique += phase.DeliveredUnique
		rep.Duplicates += pass.duplicates
		rep.Gaps += phase.Gaps
		for reason, n := range phase.GapDropped {
			rep.GapDropped[reason] += n
		}
		rep.Missing += phase.Missing
		rep.MissingFollower += phase.MissingFollower
		rep.Holes += phase.Holes
		rep.AfterNewest += phase.AfterNewest
		rep.Surplus += phase.Surplus
		rep.MissingFollowerOverDeadline += phase.MissingFollowerOverDeadline
		rep.MissingFollowerFast += phase.MissingFollowerFast
		rep.IncompleteGaps += phase.IncompleteGaps
		rep.LateGaps += phase.LateGaps
		rep.RejectedGaps += phase.RejectedGaps
		rep.HubRejectedGaps += phase.HubRejectedGaps
		rep.ShutdownGaps += phase.ShutdownGaps
		rep.MissingDetails = append(rep.MissingDetails, phase.MissingDetails...)
		rep.MissingFollowerDetails = append(rep.MissingFollowerDetails, phase.MissingFollowerDetails...)
		rep.SlowHooks += phase.SlowHooks
		latencies = append(latencies, pass.latencies...)
		rep.PeakRSSBytes = max(rep.PeakRSSBytes, phase.PeakRSSBytes)
		rep.PeakCPUPct = maxFloat(rep.PeakCPUPct, phase.PeakCPUPct)
		rep.PeakOutboxBytes = max(rep.PeakOutboxBytes, phase.PeakOutboxBytes)
		rep.OutboxRemaining += phase.OutboxRemaining
		rep.OrderFollower = mergeOrder(rep.OrderFollower, phase.OrderFollower)
		rep.OrderHub = mergeOrder(rep.OrderHub, phase.OrderHub)
		rep.ServiceLogTail = combineTails(rep.ServiceLogTail, phase.ServiceLogTail, 200)
		rep.Failures = append(rep.Failures, phase.Failures...)
		rep.Pass = rep.Pass && phase.Pass
	}
	rep.Latency = percentiles(latencies)
	rep.DurationSeconds = time.Since(start).Seconds()
	if opts.Rate > 0 && rep.DurationSeconds > 0 {
		rep.AchievedRate = float64(rep.Sent) / rep.DurationSeconds
	}
	rep.Notes = append(rep.Notes,
		"restart runs the load through the signal, the down window and the restart",
		"missing = sent markers that never reached the hub; missing_events carries each one's hook wall time and exit",
		"missing follower events are sent markers the service never published; hooks at the 25ms deadline are split into cut-off frames (incomplete gap) or late notes (late gap) when they gave up before connecting",
		"with SIGTERM every hook that completed before the signal, and every event sent after the new service is ready, must be delivered; hooks still running when the signal arrives are part of the window and fail open",
		"with SIGKILL the missing events must be the most recent run sent before the signal, with the oldest completing within 100ms; a delivered event after a missing one or an older loss fails")
	return rep, nil
}

// restartPass is one restart pass's outcome.
type restartPass struct {
	phase      PhaseReport
	latencies  []time.Duration
	duplicates int64
}

func runRestartPass(ctx context.Context, opts Options, signal string, stderr io.Writer) (restartPass, error) {
	dirs, err := newRunDirs()
	if err != nil {
		return restartPass{}, err
	}
	defer dirs.cleanup()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	env := baseEnv(dirs.xdgRuntime, dirs.stateHome, dirs.configHome, dirs.tmpDir, dirs.home)

	hub, err := newFakeHub()
	if err != nil {
		return restartPass{}, fmt.Errorf("loadtest: start hub: %w", err)
	}
	defer func() { _ = hub.Close() }()

	svc, err := startBinaryService(opts.Crucible, dirs.eventsSocket, hub.URL(), env)
	if err != nil {
		return restartPass{}, err
	}
	defer func() { _ = svc.Stop(context.Background()) }()
	if err := svc.WaitReady(runCtx); err != nil {
		return restartPass{}, err
	}

	stats := newStreamStats()
	fol := newFollower(dirs.eventsSocket, stats)
	fol.start(runCtx)
	if err := fol.waitReady(runCtx, 5*time.Second); err != nil {
		return restartPass{}, err
	}

	reader, err := openOutboxReader(runCtx, dirs.outboxPath)
	if err != nil {
		return restartPass{}, err
	}
	defer func() { _ = reader.Close() }()

	samplerCtx, stopSamplers := context.WithCancel(context.Background())
	defer stopSamplers()
	proc := newProcSampler(svc.PID())
	go proc.run(samplerCtx, time.Second)
	obSize := newOutboxSampler(dirs.outboxPath)
	go obSize.run(samplerCtx, time.Second)

	gens, envs := makeLoops(opts.Loops, env)
	drv := newDriver(runCtx, opts.Crucible, newRateLimiter(opts.Rate), 0)
	start := time.Now()
	drv.setDeadline(start.Add(opts.Duration))
	drv.start(gens, envs)

	// Kill the service mid-load; the load keeps running through the stop, the
	// down time and the restart.
	if !sleepUntil(runCtx, start.Add(opts.Duration/2)) {
		return restartPass{}, runCtx.Err()
	}
	windowStart := time.Now()
	if signal == "KILL" {
		_, _ = fmt.Fprintf(stderr, "loadtest: restart pass %s: killing the service with SIGKILL\n", signal)
		err = svc.Kill()
	} else {
		_, _ = fmt.Fprintf(stderr, "loadtest: restart pass %s: stopping the service with SIGTERM\n", signal)
		err = svc.Stop(context.Background())
	}
	if err != nil {
		return restartPass{}, err
	}
	fol.wait(runCtx, 10*time.Second)
	logTail := svc.LogTail(200)

	svc2, err := startBinaryService(opts.Crucible, dirs.eventsSocket, hub.URL(), env)
	if err != nil {
		return restartPass{}, err
	}
	defer func() { _ = svc2.Stop(context.Background()) }()
	if err := svc2.WaitReady(runCtx); err != nil {
		return restartPass{}, err
	}
	windowEnd := time.Now()
	proc.SetPID(svc2.PID())

	fol2 := newFollower(dirs.eventsSocket, stats)
	fol2.start(runCtx)
	if err := fol2.waitReady(runCtx, 5*time.Second); err != nil {
		return restartPass{}, err
	}

	drv.wait()
	if err := waitPublishedStable(runCtx, stats, publishTimeout); err != nil {
		_, _ = fmt.Fprintf(stderr, "loadtest: %v\n", err)
	}
	sleepCtx(runCtx, 2*drainPollInterval)
	if err := waitDrain(runCtx, reader, opts.DrainTimeout); err != nil {
		return restartPass{}, err
	}

	if err := svc2.Stop(context.Background()); err != nil {
		_, _ = fmt.Fprintf(stderr, "loadtest: %v\n", err)
	}
	fol2.wait(runCtx, 10*time.Second)
	stopSamplers()
	logTail = combineTails(logTail, svc2.LogTail(200), 200)

	res := drv.result()
	fs := stats.stats()
	hs := hub.stats()
	window, loss, missingFollower := restartVerdicts(opts, signal, res, fs, hs, windowStart, windowEnd)
	overDeadline, fast, late, incomplete := followerHookAccounting(missingFollower, hs.GapDropped)

	raw := res.latencies
	lat := percentiles(raw)
	remaining := int64(0)
	if n, err := reader.Count(); err == nil {
		remaining = n
	}
	rss, cpu := proc.peaks()
	peakOutbox, _ := obSize.peaks()
	firstRSS, lastRSS, firstCPU, lastCPU := proc.rssAverages()
	firstOutbox, lastOutbox := obSize.outboxAverages()

	phase := PhaseReport{
		Signal:                      signal,
		Sent:                        drv.sent.Load(),
		Published:                   fs.Frames,
		PublishedNonGap:             fs.NonGap,
		Delivered:                   hs.Received,
		DeliveredUnique:             hs.Unique,
		Missing:                     int64(len(loss.Missing)),
		MissingFollower:             int64(len(missingFollower)),
		Holes:                       loss.Holes,
		AfterNewest:                 loss.AfterNewest,
		Surplus:                     loss.Surplus,
		Gaps:                        hs.Gaps,
		GapDropped:                  hs.GapDropped,
		MissingDetails:              missingDetails(loss.Missing, signal),
		MissingFollowerDetails:      missingDetails(missingFollower, signal),
		MissingFollowerOverDeadline: overDeadline,
		MissingFollowerFast:         fast,
		IncompleteGaps:              incomplete,
		LateGaps:                    late,
		RejectedGaps:                hs.GapDropped["rejected"],
		HubRejectedGaps:             hs.GapDropped["hub-rejected"],
		ShutdownGaps:                hs.GapDropped["shutdown"],
		SlowHooks:                   res.slowHooks,

		WindowSeconds:  window.WindowSeconds,
		SentBefore:     window.SentBefore,
		SentDuring:     window.SentDuring,
		SentAfter:      window.SentAfter,
		MissingBefore:  window.MissingBefore,
		MissingDuring:  window.MissingDuring,
		MissingAfter:   window.MissingAfter,
		KillLossSpanMs: window.KillLossSpanMs,
		KillLossCount:  window.KillLossCount,
		WindowMaxMs:    window.WindowMaxMs,
		WindowBadExit:  window.WindowBadExit,
		WindowOutput:   window.WindowOutput,

		ServiceLogTail:  logTail,
		LatencyByMinute: minuteLatency(res.markers),
		P50Ms:           lat.P50Ms,
		P99Ms:           lat.P99Ms,

		PeakRSSBytes:              rss,
		PeakCPUPct:                cpu,
		PeakOutboxBytes:           peakOutbox,
		OutboxRemaining:           remaining,
		RSSFirstMinuteAvgBytes:    firstRSS,
		RSSLastMinuteAvgBytes:     lastRSS,
		CPUFirstMinuteAvgPct:      firstCPU,
		CPULastMinuteAvgPct:       lastCPU,
		OutboxFirstMinuteAvgBytes: firstOutbox,
		OutboxLastMinuteAvgBytes:  lastOutbox,
		RSSSeries:                 proc.rssSeries(),
		OutboxSeries:              obSize.outboxSeries(),
		OrderFollower:             fs.Order,
		OrderHub:                  hs.Order,
	}
	phase.Failures = restartFailures(opts, res, fs, hs, loss, window, lat, remaining)
	phase.Pass = len(phase.Failures) == 0

	return restartPass{
		phase:      phase,
		latencies:  raw,
		duplicates: hs.Duplicates,
	}, nil
}

// restartVerdicts computes the window and loss verdicts for one restart pass
// from the collected markers and stats. It is split out of runRestartPass so
// the accounting wiring can be tested without starting a service or running a
// load: in particular, the loss assessment must be given the markers missing
// during the window, not the markers sent during it.
func restartVerdicts(opts Options, signal string, res driverResult, fs followerStats, hs hubStats, windowStart, windowEnd time.Time) (windowVerdict, lossVerdict, []sentMarker) {
	missingFollower := findMissingSeqs(res.markers, fs.Delivered)
	// assessWindow needs the missing set, and assessLoss needs the number of
	// markers missing during the window to judge the gaps expected in a restart.
	found := findMissingMarkers(res.markers, hs.Delivered, hs.TrimFrom, hs.TrimTo)
	window := assessWindow(windowInput{
		signal:      signal,
		windowStart: windowStart,
		windowEnd:   windowEnd,
		noLoss:      opts.NoLoss,
		sent:        res.markers,
		missing:     found.Missing,
	})
	loss := assessLoss(lossInput{
		restart:         true,
		missingDuring:   window.MissingDuring,
		noLoss:          opts.NoLoss,
		sent:            res.markers,
		delivered:       hs.Delivered,
		trimFrom:        hs.TrimFrom,
		trimTo:          hs.TrimTo,
		gaps:            hs.Gaps,
		gapDropped:      hs.GapDropped,
		followerMissing: int64(len(missingFollower)),
		followerDropped: fs.Dropped,
	})
	return window, loss, missingFollower
}

func restartFailures(opts Options, res driverResult, fs followerStats, hs hubStats, loss lossVerdict, window windowVerdict, lat Latency, remaining int64) []string {
	var failures []string
	add := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
	}

	failures = append(failures, window.Failures...)
	failures = append(failures, loss.GapFailures...)

	if res.badExit > 0 {
		add("%d hook processes did not exit 0 (%s)", res.badExit, res.firstProblem)
	}
	if res.outputProblems > 0 {
		add("%d hook processes wrote output (%s)", res.outputProblems, res.firstProblem)
	}
	if opts.MaxP99 > 0 && lat.P99Ms > msFloat(opts.MaxP99) {
		add("hook p99 %.2fms exceeds %.2fms", lat.P99Ms, msFloat(opts.MaxP99))
	}
	if fs.Dropped {
		add("the follower was dropped as too slow; counts are incomplete")
	}
	if opts.InOrder && !fs.Order.OK {
		add("follower delivery order broken: %d violations", fs.Order.Violations)
	}
	if opts.InOrder && !hs.Order.OK {
		add("hub delivery order broken: %d violations", hs.Order.Violations)
	}
	if opts.Hub && remaining > 0 {
		add("%d events were left in the outbox", remaining)
	}
	return failures
}

func mergeOrder(a, b OrderResult) OrderResult {
	return OrderResult{
		Checked:    a.Checked + b.Checked,
		Sessions:   a.Sessions + b.Sessions,
		Violations: a.Violations + b.Violations,
		OK:         a.OK && b.OK,
		Examples:   append(append([]string(nil), a.Examples...), b.Examples...),
	}
}

// combineTails joins two collapsed log tails. A repeat that spans the boundary
// is merged, so a line that repeated across a restart is reported once with the
// total count.
func combineTails(a, b []string, n int) []string {
	combined := make([]string, 0, len(a)+len(b))
	combined = append(combined, a...)
	combined = append(combined, b...)
	if len(a) > 0 && len(b) > 0 {
		aText, aCount := splitRepeat(a[len(a)-1])
		bText, bCount := splitRepeat(b[0])
		if aText == bText {
			merged := make([]string, 0, len(a)+len(b)-1)
			merged = append(merged, a[:len(a)-1]...)
			merged = append(merged, formatRepeat(aText, aCount+bCount))
			merged = append(merged, b[1:]...)
			combined = merged
		}
	}
	if len(combined) > n {
		combined = combined[len(combined)-n:]
	}
	return combined
}

// serviceSettings reports the wiring a run used and how it differs from the
// shipped "crucible service run" defaults.
func serviceSettings(opts Options) ServiceSettings {
	if !opts.Service {
		return ServiceSettings{}
	}
	shipped := ServiceSettings{
		OutboxMaxBytes:            outbox.DefaultMaxBytes,
		ForwarderInitialBackoffMs: msFloat(outbox.DefaultInitialBackoff),
		ForwarderMaxBackoffMs:     msFloat(outbox.DefaultMaxBackoff),
		TrimIntervalSeconds:       outbox.DefaultTrimInterval.Seconds(),
	}
	settings := shipped
	if opts.ChildService {
		capBytes := opts.CapBytes
		if capBytes <= 0 {
			capBytes = outbox.DefaultMaxBytes
		}
		settings.OutboxMaxBytes = capBytes
		settings.ForwarderInitialBackoffMs = msFloat(childInitialBackoff)
		settings.ForwarderMaxBackoffMs = msFloat(childMaxBackoff)
	}
	if settings.OutboxMaxBytes != shipped.OutboxMaxBytes {
		settings.DiffersFromShipped = append(settings.DiffersFromShipped,
			fmt.Sprintf("outbox cap %.0f MiB (shipped %.0f MiB)",
				float64(settings.OutboxMaxBytes)/(1<<20), float64(shipped.OutboxMaxBytes)/(1<<20)))
	}
	if settings.ForwarderInitialBackoffMs != shipped.ForwarderInitialBackoffMs ||
		settings.ForwarderMaxBackoffMs != shipped.ForwarderMaxBackoffMs {
		settings.DiffersFromShipped = append(settings.DiffersFromShipped,
			fmt.Sprintf("forwarder backoff %.0fms/%.0fms (shipped %.0fms/%.0fms)",
				settings.ForwarderInitialBackoffMs, settings.ForwarderMaxBackoffMs,
				shipped.ForwarderInitialBackoffMs, shipped.ForwarderMaxBackoffMs))
	}
	if settings.TrimIntervalSeconds != shipped.TrimIntervalSeconds {
		settings.DiffersFromShipped = append(settings.DiffersFromShipped,
			fmt.Sprintf("trim interval %.0fs (shipped %.0fs)",
				settings.TrimIntervalSeconds, shipped.TrimIntervalSeconds))
	}
	return settings
}

// scheduleOutage switches the hub off and back on at the given times.
func scheduleOutage(ctx context.Context, hub *fakeHub, offAt, onAt time.Time, stderr io.Writer) {
	if !sleepUntil(ctx, offAt) {
		return
	}
	hub.SetOn(false)
	_, _ = fmt.Fprintf(stderr, "loadtest: hub switched off at %s\n", time.Now().Format("15:04:05"))
	if !sleepUntil(ctx, onAt) {
		return
	}
	hub.SetOn(true)
	_, _ = fmt.Fprintf(stderr, "loadtest: hub switched back on at %s\n", time.Now().Format("15:04:05"))
}

// progress prints a line every interval with the current values, not peaks.
func progress(ctx context.Context, interval time.Duration, w io.Writer, drv *driver, stats *streamStats, hub *fakeHub, proc *procSampler, obSize *outboxSampler, start time.Time) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fs := stats.stats()
			hubOn := "n/a"
			var received int64
			if hub != nil {
				hs := hub.stats()
				received = hs.Received
				if hub.On() {
					hubOn = "on"
				} else {
					hubOn = "off"
				}
			}
			var rss int64
			var cpu float64
			if proc != nil {
				rss, cpu, _ = proc.currentValue()
			}
			var outbox int64
			if obSize != nil {
				outbox = obSize.lastValue()
			}
			_, _ = fmt.Fprintf(w,
				"loadtest: %s elapsed %s sent %d published %d hub_received %d hub %s outbox %.1f MiB rss %.0f MiB cpu %.0f%%\n",
				time.Now().Format("15:04:05"), time.Since(start).Truncate(time.Second),
				drv.sent.Load(), fs.Frames, received, hubOn,
				float64(outbox)/(1<<20), float64(rss)/(1<<20), cpu)
		}
	}
}

// makeLoops builds one generator and one hook environment per simulated loop.
func makeLoops(n int, base []string) ([]*generator, [][]string) {
	tag := time.Now().UnixNano()
	idBase := uint64(tag) & 0x0000ffffffffffff
	gens := make([]*generator, n)
	envs := make([][]string, n)
	for i := 0; i < n; i++ {
		sessionID := fmt.Sprintf("loadtest-%x-%d", tag, i)
		crucibleID := ""
		env := base
		if i%2 == 0 {
			crucibleID = fmt.Sprintf("%016x", idBase+uint64(i))
			env = append(append([]string(nil), base...), "CRUCIBLE_SESSION_ID="+crucibleID)
		}
		gens[i] = newGenerator(i, sessionID, crucibleID, uint64(tag)+uint64(i))
		envs[i] = env
	}
	return gens, envs
}

// openOutboxReader waits for the outbox file and opens it read-only.
func openOutboxReader(ctx context.Context, path string) (*outbox.Outbox, error) {
	if err := waitFor(ctx, 10*time.Second, 20*time.Millisecond, "the outbox file", func() bool {
		_, err := os.Stat(path)
		return err == nil
	}); err != nil {
		return nil, err
	}
	ob, err := outbox.OpenReadOnly(path)
	if err != nil {
		return nil, fmt.Errorf("loadtest: open outbox read-only: %w", err)
	}
	return ob, nil
}

// waitPublished waits until the follower has seen want more events. Publish
// follows the store, so once every accepted event has been published the
// service's queue is empty and the outbox drain check is meaningful.
func waitPublished(ctx context.Context, stats *streamStats, before, want int64, timeout time.Duration) error {
	if want <= 0 {
		return nil
	}
	deadline := time.Now().Add(timeout)
	last := publishedCount(stats)
	lastChange := time.Now()
	for {
		cur := publishedCount(stats)
		if cur-before >= want {
			return nil
		}
		if cur != last {
			last = cur
			lastChange = time.Now()
		}
		if time.Since(lastChange) >= publishStableWindow {
			return fmt.Errorf("loadtest: service published %d of %d accepted events; the rest were not acknowledged", cur-before, want)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("loadtest: service published %d of %d accepted events within %s", cur-before, want, timeout)
		}
		if !sleepCtx(ctx, 25*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// waitPublishedStable waits until the published count has not changed for the
// stability window. It is used where some sent events are expected to be lost
// (the restart down window), so there is no target count.
func waitPublishedStable(ctx context.Context, stats *streamStats, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	last := publishedCount(stats)
	lastChange := time.Now()
	for {
		cur := publishedCount(stats)
		if cur != last {
			last = cur
			lastChange = time.Now()
		}
		if time.Since(lastChange) >= publishStableWindow {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("loadtest: published count did not settle within %s", timeout)
		}
		if !sleepCtx(ctx, 25*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// publishedCount is the number of sent events the follower has accounted for:
// one published event each, plus the dropped counts of queue and limit gaps.
// Gap frames themselves are not sent events, so Frames is not used here.
func publishedCount(stats *streamStats) int64 {
	fs := stats.stats()
	return fs.NonGap + gapTotal(fs.GapDropped)
}

// waitDrain waits until the outbox has been empty for several consecutive
// reads, which means the service has flushed everything it accepted.
func waitDrain(ctx context.Context, reader *outbox.Outbox, timeout time.Duration) error {
	if reader == nil {
		return nil
	}
	deadline := time.Now().Add(timeout)
	empty := 0
	var last int64
	for {
		n, err := reader.Count()
		if err == nil && n == 0 {
			empty++
			if empty >= drainStableSamples {
				return nil
			}
		} else {
			empty = 0
		}
		if err == nil {
			last = n
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("loadtest: outbox did not drain within %s (%d events left)", timeout, last)
		}
		if !sleepCtx(ctx, drainPollInterval) {
			return ctx.Err()
		}
	}
}

// buildReport assembles the report and evaluates the pass criteria.
func buildReport(opts Options, drv *driver, stats *streamStats, hub *fakeHub, proc *procSampler, obSize *outboxSampler, reader *outbox.Outbox, elapsed time.Duration, logTail []string) Report {
	res := drv.result()
	fs := stats.stats()

	rep := Report{
		Loops:           opts.Loops,
		RequestedRate:   opts.Rate,
		DurationSeconds: elapsed.Seconds(),
		Sent:            drv.sent.Load(),
		Published:       fs.Frames,
		PublishedNonGap: fs.NonGap,
		Latency:         percentiles(res.latencies),
		LatencySmall:    percentiles(res.smallLatencies),
		LatencyLarge:    percentiles(res.largeLatencies),
		LatencyByMinute: minuteLatency(res.markers),
		SlowHooks:       res.slowHooks,
		OrderFollower:   fs.Order,
		GapDropped:      map[string]int64{},
		ServiceChild:    opts.ChildService,
		ServiceSettings: serviceSettings(opts),
		ServiceLogTail:  logTail,
	}
	if opts.Rate > 0 && elapsed > 0 {
		rep.AchievedRate = float64(rep.Sent) / elapsed.Seconds()
	}

	var delivered map[string][]deliveredMarker
	var trimFrom, trimTo time.Time
	var gaps int64
	var gapDropped map[string]int64
	if hub != nil {
		hs := hub.stats()
		rep.Delivered = hs.Received
		rep.DeliveredUnique = hs.Unique
		rep.Duplicates = hs.Duplicates
		gaps = hs.Gaps
		gapDropped = hs.GapDropped
		delivered = hs.Delivered
		trimFrom, trimTo = hs.TrimFrom, hs.TrimTo
		rep.OrderHub = hs.Order
	} else {
		rep.OrderHub = OrderResult{OK: true}
		gaps = fs.Gaps
		gapDropped = fs.GapDropped
		delivered = deliveredMarkersFromSeqs(fs.Delivered)
	}
	rep.Gaps = gaps
	rep.GapDropped = gapDropped

	missingFollower := findMissingSeqs(res.markers, fs.Delivered)
	loss := assessLoss(lossInput{
		hubOutage:       opts.HubOffAfter > 0,
		noLoss:          opts.NoLoss,
		sent:            res.markers,
		delivered:       delivered,
		trimFrom:        trimFrom,
		trimTo:          trimTo,
		gaps:            gaps,
		gapDropped:      gapDropped,
		followerMissing: int64(len(missingFollower)),
		followerDropped: fs.Dropped,
	})
	rep.Missing = int64(len(loss.Missing))
	rep.MissingFollower = int64(len(missingFollower))
	rep.Holes = loss.Holes
	rep.AfterNewest = loss.AfterNewest
	rep.Surplus = loss.Surplus
	rep.MissingDetails = missingDetails(loss.Missing, "")
	rep.MissingFollowerDetails = missingDetails(missingFollower, "")
	rep.MissingFollowerOverDeadline, rep.MissingFollowerFast, rep.LateGaps, rep.IncompleteGaps = followerHookAccounting(missingFollower, gapDropped)
	rep.RejectedGaps = gapDropped["rejected"]
	rep.HubRejectedGaps = gapDropped["hub-rejected"]
	rep.ShutdownGaps = gapDropped["shutdown"]

	if proc != nil {
		rep.PeakRSSBytes, rep.PeakCPUPct = proc.peaks()
		rep.ServicePID = proc.pidValue()
		rep.RSSSeries = proc.rssSeries()
		rep.RSSFirstMinuteAvgBytes, rep.RSSLastMinuteAvgBytes, rep.CPUFirstMinuteAvgPct, rep.CPULastMinuteAvgPct = proc.rssAverages()
	}
	if obSize != nil {
		rep.PeakOutboxBytes, _ = obSize.peaks()
		rep.OutboxSeries = obSize.outboxSeries()
		rep.OutboxFirstMinuteAvgBytes, rep.OutboxLastMinuteAvgBytes = obSize.outboxAverages()
	}
	if reader != nil {
		if n, err := reader.Count(); err == nil {
			rep.OutboxRemaining = n
		}
	}

	rep.Failures = evaluate(opts, rep, res, fs, loss, elapsed)
	rep.Pass = len(rep.Failures) == 0

	if opts.ChildService {
		rep.Notes = append(rep.Notes, "the service ran as a child crucible-load process using internal/localsvc (the shipped service command has no cap or backoff flags)")
	}
	rep.Notes = append(rep.Notes, "published counts come from the service's follower stream; the tool cannot see the hook's acknowledgement")
	rep.Notes = append(rep.Notes, "missing follower events are sent markers the service never published; a hook at the 25ms deadline is either a cut-off frame (incomplete gap) or a late note (late gap) when it gave up before connecting")
	rep.Notes = append(rep.Notes, "the hook does not expose its own internal time; wall time is spawn to exit")
	if !opts.Service {
		rep.Notes = append(rep.Notes, "no service ran: every event is fail-open and counted as missing")
	}
	if rep.GapDropped["size"] > 0 || rep.GapDropped["age"] > 0 {
		rep.Notes = append(rep.Notes, fmt.Sprintf("outbox trims account for %d dropped events (size=%d age=%d)",
			rep.GapDropped["size"]+rep.GapDropped["age"], rep.GapDropped["size"], rep.GapDropped["age"]))
	}
	return rep
}

func evaluate(opts Options, rep Report, res driverResult, fs followerStats, loss lossVerdict, elapsed time.Duration) []string {
	var failures []string
	add := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
	}

	if res.badExit > 0 {
		add("%d hook processes did not exit 0 (%s)", res.badExit, res.firstProblem)
	}
	if res.outputProblems > 0 {
		add("%d hook processes wrote output (%s)", res.outputProblems, res.firstProblem)
	}
	if opts.MaxP50 > 0 && rep.Latency.P50Ms > msFloat(opts.MaxP50) {
		add("hook p50 %.2fms exceeds %.2fms", rep.Latency.P50Ms, msFloat(opts.MaxP50))
	}
	if opts.MaxP99 > 0 && rep.Latency.P99Ms > msFloat(opts.MaxP99) {
		add("hook p99 %.2fms exceeds %.2fms", rep.Latency.P99Ms, msFloat(opts.MaxP99))
	}
	failures = append(failures, loss.GapFailures...)
	failures = append(failures, loss.MissingFailures...)
	if opts.InOrder && !rep.OrderFollower.OK {
		add("follower delivery order broken: %d violations (%v)", rep.OrderFollower.Violations, rep.OrderFollower.Examples)
	}
	if opts.InOrder && !rep.OrderHub.OK {
		add("hub delivery order broken: %d violations (%v)", rep.OrderHub.Violations, rep.OrderHub.Examples)
	}
	if fs.Dropped {
		add("the follower was dropped as too slow; counts are incomplete")
	}
	if opts.Rate > 0 && elapsed > 0 && rep.AchievedRate < opts.Rate*0.98 {
		add("could not keep the requested rate: achieved %.0f/s of %.0f/s", rep.AchievedRate, opts.Rate)
	}
	if opts.Hub && rep.OutboxRemaining > 0 {
		add("%d events were left in the outbox", rep.OutboxRemaining)
	}
	return failures
}

func msFloat(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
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

func sleepUntil(ctx context.Context, at time.Time) bool {
	return sleepCtx(ctx, time.Until(at))
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
