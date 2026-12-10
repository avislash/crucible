package loadtest

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

var crucibleBin string

// TestMain builds the crucible binary once, so every test drives the real
// "crucible hook" and "crucible service run" processes.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "crucible-load-test-bin-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "loadtest: create temp folder: %v\n", err)
		os.Exit(1)
	}

	root, err := filepath.Abs("../..")
	if err != nil {
		fmt.Fprintf(os.Stderr, "loadtest: find repository root: %v\n", err)
		os.Exit(1)
	}
	bin := filepath.Join(dir, "crucible")
	// #nosec G204 -- the arguments are fixed; the path is a test temp folder.
	cmd := exec.CommandContext(context.Background(), "go", "build", "-o", bin, "./cmd/crucible")
	cmd.Dir = root
	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		fmt.Fprintf(os.Stderr, "loadtest: build crucible: %v\n%s\n", buildErr, out)
		os.Exit(1)
	}
	crucibleBin = bin

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// requireScaleTests skips the process-heavy scenarios unless
// CRUCIBLE_SCALE_TESTS=1, matching the outbox package's convention.
func requireScaleTests(t *testing.T) {
	t.Helper()
	if os.Getenv("CRUCIBLE_SCALE_TESTS") != "1" {
		t.Skip("set CRUCIBLE_SCALE_TESTS=1 to run the scenario tests")
	}
}

// TestServeHelper is the child-process entry point used by startChildService
// in tests: the test binary is re-executed with "-test.run=TestServeHelper --
// __serve ...".
func TestServeHelper(t *testing.T) {
	if os.Getenv("LOADTEST_SERVE_HELPER") != "1" {
		t.Skip("helper process")
	}
	args := flag.Args()
	if len(args) == 0 || args[0] != "__serve" {
		t.Fatalf("helper arguments: %v", args)
	}
	os.Exit(Serve(args[1:], os.Stderr))
}

// TestSmoke is the tiny default-run check: the tool starts a service, sends
// events through the real hook binary, and checks the counts.
func TestSmoke(t *testing.T) {
	opts := DefaultOptions()
	opts.Crucible = crucibleBin
	opts.Loops = 2
	opts.Rate = 50
	opts.Duration = 2 * time.Second
	opts.MaxP99 = 100 * time.Millisecond
	opts.NoLoss = true
	opts.InOrder = true
	opts.DrainTimeout = 30 * time.Second

	rep, err := Run(context.Background(), opts, io.Discard)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !rep.Pass {
		t.Fatalf("run failed: %v", rep.Failures)
	}
	if rep.Sent == 0 {
		t.Fatal("no events were sent")
	}
	if rep.Published != rep.Sent {
		t.Fatalf("service published %d of %d sent events", rep.Published, rep.Sent)
	}
	if rep.DeliveredUnique != rep.Sent {
		t.Fatalf("hub received %d unique events of %d sent", rep.DeliveredUnique, rep.Sent)
	}
	if rep.Missing != 0 {
		t.Fatalf("%d sent markers never reached the hub", rep.Missing)
	}
	if !rep.OrderFollower.OK || !rep.OrderHub.OK {
		t.Fatalf("order broken: follower %+v hub %+v", rep.OrderFollower, rep.OrderHub)
	}
	if rep.Latency.Count != rep.Sent {
		t.Fatalf("recorded %d hook times for %d events", rep.Latency.Count, rep.Sent)
	}
}

// TestScenariosShort runs each scenario at a small scale. It is skipped unless
// CRUCIBLE_SCALE_TESTS=1 because it spawns thousands of processes.
func TestScenariosShort(t *testing.T) {
	requireScaleTests(t)

	t.Run("steady", func(t *testing.T) {
		opts := scenario(t, "steady")
		opts.Loops = 20
		// The test binary is race-instrumented, so keep the rate low enough that
		// hooks do not hit their 25ms fail-open deadline and the follower keeps
		// up; the full-length run uses the production rate.
		opts.Rate = 50
		opts.Duration = 10 * time.Second
		opts.DurationSet = true
		opts.MaxP99 = 100 * time.Millisecond
		opts.DrainTimeout = 30 * time.Second
		checkPass(t, opts)
	})

	t.Run("hub-outage", func(t *testing.T) {
		// The service runs as a race-instrumented child of this test binary, so
		// keep the rate low enough that it keeps up. The cap is small so trims
		// happen within a few hundred events, and the load runs through the
		// whole outage plus two seconds.
		opts := scenario(t, "hub-outage")
		opts.Loops = 5
		opts.Rate = 50
		opts.HubOffAfter = 2 * time.Second
		opts.HubOutage = 5 * time.Second
		opts.Duration = opts.HubOffAfter + opts.HubOutage + 2*time.Second
		opts.DurationSet = true
		opts.CapBytes = 128 << 10
		opts.MaxP99 = 100 * time.Millisecond
		opts.DrainTimeout = 30 * time.Second

		rep := checkPass(t, opts)
		if rep.GapDropped["size"] == 0 {
			t.Fatalf("outbox cap was not reached; peak outbox %d bytes, gap totals %v",
				rep.PeakOutboxBytes, rep.GapDropped)
		}
		if rep.Missing > rep.GapDropped["size"]+rep.GapDropped["age"] {
			t.Fatalf("missing %d exceeds size/age dropped %d", rep.Missing, rep.GapDropped["size"]+rep.GapDropped["age"])
		}
		if rep.Holes != 0 {
			t.Fatalf("holes = %d, want 0", rep.Holes)
		}
		if len(rep.ServiceSettings.DiffersFromShipped) == 0 {
			t.Fatal("child service settings do not report their differences")
		}
	})

	t.Run("service-down", func(t *testing.T) {
		opts := scenario(t, "service-down")
		opts.Loops = 20
		opts.Rate = 200
		opts.Duration = 10 * time.Second
		opts.DurationSet = true
		opts.MaxP99 = 100 * time.Millisecond

		rep := checkPass(t, opts)
		if rep.Published != 0 {
			t.Fatalf("service is down but %d events were published", rep.Published)
		}
		if rep.Missing != rep.Sent {
			t.Fatalf("missing = %d, want all %d sent events", rep.Missing, rep.Sent)
		}
	})

	t.Run("overhead", func(t *testing.T) {
		opts := scenario(t, "overhead")
		opts.Loops = 1
		opts.Events = 300
		opts.MaxP50 = 50 * time.Millisecond
		opts.MaxP99 = 0

		rep := checkPass(t, opts)
		if rep.Sent != opts.Events {
			t.Fatalf("sent %d events, want %d", rep.Sent, opts.Events)
		}
	})

	t.Run("restart", func(t *testing.T) {
		opts := scenario(t, "restart")
		opts.Loops = 10
		opts.Rate = 50
		opts.Duration = 6 * time.Second
		opts.DurationSet = true
		opts.MaxP99 = 100 * time.Millisecond
		opts.Signal = "both"

		rep := checkPass(t, opts)
		if len(rep.Phases) != 2 {
			t.Fatalf("got %d restart phases, want 2", len(rep.Phases))
		}
		for _, phase := range rep.Phases {
			if phase.WindowSeconds <= 0 {
				t.Errorf("%s pass recorded no service-down window", phase.Signal)
			}
			if phase.SentBefore+phase.SentDuring+phase.SentAfter != phase.Sent {
				t.Errorf("%s window counts do not add up to sent: %d+%d+%d != %d",
					phase.Signal, phase.SentBefore, phase.SentDuring, phase.SentAfter, phase.Sent)
			}
			if phase.MissingAfter != 0 {
				t.Errorf("%s: %d events sent after the new service was ready were missing", phase.Signal, phase.MissingAfter)
			}
			switch phase.Signal {
			case "TERM":
				if phase.MissingBefore != 0 {
					t.Errorf("SIGTERM: %d events sent before the signal were missing", phase.MissingBefore)
				}
			case "KILL":
				if phase.KillLossCount != phase.MissingBefore {
					t.Errorf("SIGKILL: kill loss count %d != missing before %d", phase.KillLossCount, phase.MissingBefore)
				}
				if phase.MissingBefore > 0 && phase.KillLossSpanMs > 100 {
					t.Errorf("SIGKILL: oldest missing completed %.1fms before the signal, over 100ms", phase.KillLossSpanMs)
				}
			}
			if phase.WindowBadExit != 0 || phase.WindowOutput != 0 {
				t.Errorf("%s: window hooks did not keep the fail-open contract", phase.Signal)
			}
		}
	})
}

// scenario returns a scenario preset with the test's crucible binary set.
func scenario(t *testing.T, name string) Options {
	t.Helper()
	opts, err := ScenarioOptions(name)
	if err != nil {
		t.Fatalf("ScenarioOptions(%q): %v", name, err)
	}
	opts.Crucible = crucibleBin
	opts.Scenario = name
	return opts
}

func checkPass(t *testing.T, opts Options) Report {
	t.Helper()
	rep, err := Run(context.Background(), opts, io.Discard)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !rep.Pass {
		t.Fatalf("run failed: %v", rep.Failures)
	}
	if rep.Sent == 0 {
		t.Fatal("no events were sent")
	}
	return rep
}
