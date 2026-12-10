// Command crucible-load drives the crucible hook and service under load and
// checks the M2 pass criteria.
//
// It is a development tool and is not shipped: .goreleaser.yaml builds only
// ./cmd/crucible.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/avislash/crucible/internal/loadtest"
)

func main() {
	// Hidden service mode: the hub-outage scenario starts the configurable
	// service as a child of this binary.
	if len(os.Args) > 1 && os.Args[1] == "__serve" {
		os.Exit(loadtest.Serve(os.Args[2:], os.Stderr))
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr *os.File) int {
	var (
		crucible         string
		scenario         string
		loops            int
		rate             float64
		duration         time.Duration
		events           int64
		hub              bool
		service          bool
		hubOffAfter      time.Duration
		hubOutage        time.Duration
		capBytes         int64
		childService     bool
		maxP99           time.Duration
		maxP50           time.Duration
		noLoss           bool
		inOrder          bool
		drainTimeout     time.Duration
		progressInterval time.Duration
		jsonOut          bool
		signalName       string
	)

	fs := flag.NewFlagSet("crucible-load", flag.ExitOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&crucible, "crucible", "", "path to the built crucible binary (default: $CRUCIBLE_BIN or crucible in PATH)")
	fs.StringVar(&scenario, "scenario", "", "flag preset: steady, hub-outage, service-down, overhead or restart")
	fs.IntVar(&loops, "loops", 200, "number of simulated agent loops")
	fs.Float64Var(&rate, "rate", 500, "total events per second (0 means no pacing)")
	fs.DurationVar(&duration, "duration", 10*time.Minute, "load duration")
	fs.Int64Var(&events, "events", 0, "stop after this many events instead of by duration")
	fs.BoolVar(&hub, "hub", true, "run a fake hub on 127.0.0.1")
	fs.BoolVar(&service, "service", true, "run a local service")
	fs.DurationVar(&hubOffAfter, "hub-off-after", 0, "switch the hub off this long after the load starts")
	fs.DurationVar(&hubOutage, "hub-outage", 0, "keep the hub off for this long")
	fs.Int64Var(&capBytes, "cap-bytes", 0, "outbox size cap (implies --child-service)")
	fs.BoolVar(&childService, "child-service", false, "run the service as a crucible-load child (needed for --cap-bytes)")
	fs.DurationVar(&maxP99, "max-p99", loadtest.DefaultOptions().MaxP99, "fail when hook p99 wall time exceeds this (the overhead and restart presets use 0)")
	fs.DurationVar(&maxP50, "max-p50", 0, "fail when hook p50 wall time exceeds this")
	fs.BoolVar(&noLoss, "no-loss", false, "fail unless every sent event is stored and delivered or covered by a gap (default true; presets may override)")
	fs.BoolVar(&inOrder, "in-order", false, "fail when per-session delivery order is broken (default true; presets may override)")
	fs.DurationVar(&drainTimeout, "drain-timeout", loadtest.DefaultDrainTimeout, "how long to wait for the outbox to empty")
	fs.DurationVar(&progressInterval, "progress-interval", loadtest.DefaultProgressInterval, "progress line interval")
	fs.BoolVar(&jsonOut, "json", false, "print the report as JSON")
	fs.StringVar(&signalName, "signal", "", "restart signal: both (default), TERM or KILL")
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "usage: crucible-load [flags]\n\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "crucible-load: unexpected arguments: %v\n", fs.Args())
		return 2
	}

	if crucible == "" {
		crucible = os.Getenv("CRUCIBLE_BIN")
		if crucible == "" {
			crucible = "crucible"
		}
	}
	resolved, err := exec.LookPath(crucible)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "crucible-load: cannot find the crucible binary %q: %v\n", crucible, err)
		return 2
	}

	opts := loadtest.DefaultOptions()
	if scenario != "" {
		opts, err = loadtest.ScenarioOptions(scenario)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "crucible-load: %v\n", err)
			return 2
		}
		opts.Scenario = scenario
	}
	opts.Crucible = resolved

	// Only flags the operator set override the scenario preset, so
	// "crucible-load --scenario hub-outage" keeps the preset's loop count and
	// rate.
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "loops":
			opts.Loops = loops
		case "rate":
			opts.Rate = rate
		case "duration":
			opts.Duration = duration
			opts.DurationSet = true
		case "events":
			opts.Events = events
		case "hub":
			opts.Hub = hub
		case "service":
			opts.Service = service
		case "hub-off-after":
			opts.HubOffAfter = hubOffAfter
		case "hub-outage":
			opts.HubOutage = hubOutage
		case "cap-bytes":
			opts.CapBytes = capBytes
			if capBytes > 0 {
				opts.ChildService = true
			}
		case "child-service":
			opts.ChildService = childService
		case "max-p99":
			opts.MaxP99 = maxP99
		case "max-p50":
			opts.MaxP50 = maxP50
		case "no-loss":
			opts.NoLoss = noLoss
		case "in-order":
			opts.InOrder = inOrder
		case "drain-timeout":
			opts.DrainTimeout = drainTimeout
		case "progress-interval":
			opts.ProgressInterval = progressInterval
		case "signal":
			opts.Signal = signalName
		case "scenario", "crucible", "json":
			// Handled above.
		}
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rep, err := loadtest.Run(ctx, opts, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "crucible-load: %v\n", err)
		return 2
	}

	if jsonOut {
		if err := loadtest.WriteJSON(stdout, rep); err != nil {
			_, _ = fmt.Fprintf(stderr, "crucible-load: %v\n", err)
			return 2
		}
	} else {
		loadtest.WriteReport(stdout, rep)
	}
	if !rep.Pass {
		for _, failure := range rep.Failures {
			_, _ = fmt.Fprintf(stderr, "crucible-load: failed: %s\n", failure)
		}
		return 1
	}
	return 0
}
