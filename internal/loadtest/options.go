// Package loadtest drives the real crucible hook and service binaries under
// load and checks the M2 pass criteria: hook overhead, no lost events, delivery
// order, and outbox behaviour while the hub is unreachable.
//
// It is a development tool. It is not shipped: cmd/crucible-load is not listed
// in .goreleaser.yaml, whose only build is ./cmd/crucible.
package loadtest

import (
	"fmt"
	"time"
)

const (
	// DefaultLoops is the default number of simulated agent loops.
	DefaultLoops = 200
	// DefaultRate is the default total event rate, in events per second.
	DefaultRate = 500
	// DefaultDuration is the default load duration.
	DefaultDuration = 10 * time.Minute
	// DefaultDrainTimeout bounds how long the tool waits for the outbox to
	// empty after the load ends.
	DefaultDrainTimeout = 3 * time.Minute
	// DefaultProgressInterval is how often progress is printed.
	DefaultProgressInterval = 30 * time.Second
	// DefaultOutageCapBytes is the smaller outbox cap used by the hub-outage
	// scenario so the cap is reached in a short run.
	DefaultOutageCapBytes int64 = 64 << 20
)

// Options configures one load run.
type Options struct {
	// Crucible is the path to the crucible binary. The tool runs
	// "<Crucible> hook" for every event and "<Crucible> service run" for the
	// service unless ChildService is set.
	Crucible string
	// Scenario selects a flag preset: steady, hub-outage, service-down,
	// overhead or restart. Empty means a plain duration run using Loops, Rate
	// and Duration.
	Scenario string
	// Loops is the number of simulated agent loops (sessions).
	Loops int
	// Rate is the total requested event rate in events per second. Zero means
	// no pacing.
	Rate float64
	// Duration is how long the load runs. Ignored when Events is set.
	Duration time.Duration
	// DurationSet says the operator chose Duration explicitly. The hub-outage
	// scenario otherwise derives it from HubOffAfter + HubOutage + 1 minute, so
	// the load runs for the whole outage.
	DurationSet bool
	// Events is a fixed event count. When non-zero the load stops after that
	// many events, ignoring Duration.
	Events int64
	// Service runs a local service for the load. False means no service (the
	// service-down scenario).
	Service bool
	// Hub runs a fake hub on 127.0.0.1. False means no hub is configured.
	Hub bool
	// HubOffAfter is when the hub is switched off, relative to the start of the
	// load. Zero leaves it on.
	HubOffAfter time.Duration
	// HubOutage is how long the hub stays off before it is switched back on.
	HubOutage time.Duration
	// CapBytes is the outbox size cap. Zero means the outbox default. A
	// non-zero value requires ChildService.
	CapBytes int64
	// ChildService runs the service as a child of crucible-load
	// ("crucible-load __serve ...") instead of "<Crucible> service run". It is
	// needed for a custom outbox cap and a short forwarder backoff, because the
	// shipped service command exposes neither.
	ChildService bool
	// MaxP50 fails the run when the median hook wall time exceeds it. Zero
	// disables the check.
	MaxP50 time.Duration
	// MaxP99 fails the run when the p99 hook wall time exceeds it. Zero
	// disables the check.
	MaxP99 time.Duration
	// NoLoss fails the run unless every sent event is stored and delivered, or
	// accounted for by a gap event.
	NoLoss bool
	// InOrder fails the run when per-session delivery order is broken.
	InOrder bool
	// DrainTimeout bounds the wait for the outbox to empty after the load ends.
	DrainTimeout time.Duration
	// ProgressInterval is how often a progress line is printed. Zero means 30s.
	ProgressInterval time.Duration
	// Signal selects the restart pass: "both" (default), "TERM" or "KILL".
	Signal string
	// Verbose prints extra progress detail.
	Verbose bool
}

// DefaultOptions returns the steady scenario's settings.
func DefaultOptions() Options {
	return Options{
		Loops:            DefaultLoops,
		Rate:             DefaultRate,
		Duration:         DefaultDuration,
		Service:          true,
		Hub:              true,
		MaxP99:           25 * time.Millisecond,
		NoLoss:           true,
		InOrder:          true,
		DrainTimeout:     DefaultDrainTimeout,
		ProgressInterval: DefaultProgressInterval,
		Signal:           "both",
	}
}

// ScenarioOptions returns the preset for one scenario name.
func ScenarioOptions(name string) (Options, error) {
	opts := DefaultOptions()
	opts.Scenario = name
	switch name {
	case "steady":
		return opts, nil
	case "hub-outage":
		opts.HubOffAfter = 30 * time.Second
		opts.HubOutage = 60 * time.Minute
		opts.Duration = opts.HubOffAfter + opts.HubOutage + time.Minute
		opts.CapBytes = DefaultOutageCapBytes
		opts.ChildService = true
		return opts, nil
	case "service-down":
		opts.Loops = 50
		opts.Rate = 200
		opts.Duration = time.Minute
		opts.Service = false
		opts.Hub = false
		opts.MaxP99 = 50 * time.Millisecond
		opts.NoLoss = false
		opts.InOrder = false
		return opts, nil
	case "overhead":
		opts.Loops = 1
		opts.Rate = 0
		opts.Duration = 0
		opts.Events = 1000
		opts.Hub = false
		opts.MaxP50 = 10 * time.Millisecond
		opts.MaxP99 = 0
		opts.NoLoss = false
		return opts, nil
	case "restart":
		opts.Loops = 50
		opts.Rate = 200
		opts.Duration = 10 * time.Minute
		// Restart is a report scenario: it checks the service-down window and
		// delivery order, not the p99 target.
		opts.MaxP99 = 0
		opts.NoLoss = true
		opts.InOrder = true
		opts.Signal = "both"
		return opts, nil
	default:
		return Options{}, fmt.Errorf("loadtest: unknown scenario %q", name)
	}
}

// normalize fills defaults and validates the options.
func (o *Options) normalize() error {
	if o.Crucible == "" {
		return fmt.Errorf("loadtest: no crucible binary path given")
	}
	if o.Loops <= 0 {
		o.Loops = DefaultLoops
	}
	if o.Rate < 0 {
		return fmt.Errorf("loadtest: rate must not be negative")
	}
	if o.Duration < 0 {
		return fmt.Errorf("loadtest: duration must not be negative")
	}
	if o.Scenario == "hub-outage" && !o.DurationSet {
		o.Duration = o.HubOffAfter + o.HubOutage + time.Minute
	}
	if o.Duration == 0 && o.Events == 0 && o.Scenario != "overhead" {
		o.Duration = DefaultDuration
	}
	if o.DrainTimeout <= 0 {
		o.DrainTimeout = DefaultDrainTimeout
	}
	if o.ProgressInterval <= 0 {
		o.ProgressInterval = DefaultProgressInterval
	}
	if o.Signal == "" {
		o.Signal = "both"
	}
	switch o.Signal {
	case "both", "TERM", "KILL":
	default:
		return fmt.Errorf("loadtest: signal must be both, TERM or KILL, not %q", o.Signal)
	}
	if o.CapBytes > 0 && !o.ChildService {
		return fmt.Errorf("loadtest: a custom outbox cap requires the child service")
	}
	if o.Scenario == "restart" && o.ChildService {
		return fmt.Errorf("loadtest: restart needs the shipped service command, so it cannot use the child service")
	}
	if o.HubOffAfter > 0 && o.HubOutage <= 0 {
		return fmt.Errorf("loadtest: hub outage must be positive when the hub is switched off")
	}
	if o.HubOffAfter > 0 && !o.Hub {
		return fmt.Errorf("loadtest: a hub outage needs a hub")
	}
	if o.Scenario == "hub-outage" && o.HubOutage <= 0 {
		return fmt.Errorf("loadtest: the hub-outage scenario needs a positive --hub-outage")
	}
	return nil
}
