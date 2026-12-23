package loadtest

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"syscall"
	"time"

	"github.com/avislash/crucible/internal/localsvc"
)

// Serve runs the configurable service used by the hub-outage scenario. It is
// started as a child process of crucible-load ("crucible-load __serve ..."),
// because the shipped "crucible service run" command has no flag for the outbox
// cap or the forwarder backoff. It calls the same localsvc.Run wiring as
// "crucible service run", including the outbox age timer, and behaves the same
// on SIGTERM.
func Serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("crucible-load __serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		runtimeDir   string
		outboxPath   string
		hubURL       string
		capBytes     int64
		initial      time.Duration
		maxBackoff   time.Duration
		trimInterval time.Duration
	)
	fs.StringVar(&runtimeDir, "runtime-dir", "", "crucible runtime folder")
	fs.StringVar(&outboxPath, "outbox", "", "outbox database path")
	fs.StringVar(&hubURL, "hub", "", "hub address")
	fs.Int64Var(&capBytes, "cap-bytes", 0, "outbox size cap")
	fs.DurationVar(&initial, "initial-backoff", 250*time.Millisecond, "forwarder initial backoff")
	fs.DurationVar(&maxBackoff, "max-backoff", 2*time.Second, "forwarder maximum backoff")
	fs.DurationVar(&trimInterval, "trim-interval", 0, "outbox age trim interval (0 uses the default)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if runtimeDir == "" || outboxPath == "" {
		_, _ = fmt.Fprintln(stderr, "crucible-load __serve: --runtime-dir and --outbox are required")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := localsvc.Run(ctx, localsvc.Config{
		RuntimeDir: runtimeDir,
		OutboxPath: outboxPath,
		HubAddress: hubURL,
		// The load tool's fake hub is tokenless and on loopback. This is the
		// explicit test-only opt-out from machine-token authentication.
		InsecureNoAuth:          true,
		OutboxMaxBytes:          capBytes,
		ForwarderInitialBackoff: initial,
		ForwarderMaxBackoff:     maxBackoff,
		TrimInterval:            trimInterval,
		Log:                     stderr,
	}); err != nil {
		_, _ = fmt.Fprintf(stderr, "crucible-load __serve: %v\n", err)
		return 1
	}
	return 0
}
