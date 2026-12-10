// Package localsvc runs the local crucible service wiring: the outbox, its age
// timer, the hub forwarder and the service itself. It is shared by
// "crucible service run" and by tools that need the same wiring with different
// limits (the load tool's configurable service child).
package localsvc

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/outbox"
	"github.com/avislash/crucible/internal/service"
	"github.com/avislash/crucible/internal/session"
)

// Config configures the local service wiring. Zero values use the shipped
// defaults.
type Config struct {
	// RuntimeDir is the per-user runtime folder. Empty means
	// session.RuntimeDir().
	RuntimeDir string
	// OutboxPath is the outbox database path. Empty means outbox.DefaultPath().
	OutboxPath string
	// HubAddress is the hub to forward events to. Empty disables forwarding;
	// events stay in the outbox.
	HubAddress string
	// OutboxMaxBytes is the outbox size cap. Zero means outbox.DefaultMaxBytes.
	OutboxMaxBytes int64
	// ForwarderInitialBackoff and ForwarderMaxBackoff configure the forwarder
	// retry delays. Zero values use the outbox defaults.
	ForwarderInitialBackoff time.Duration
	ForwarderMaxBackoff     time.Duration
	// TrimInterval is how often the age cap is checked. Zero means
	// outbox.DefaultTrimInterval.
	TrimInterval time.Duration
	// Log receives one line per service event. Nil discards them.
	Log io.Writer
}

// Run opens the outbox, starts its age timer and the hub forwarder, runs the
// service until ctx is cancelled, then stops the timer and forwarder and closes
// the outbox. If the outbox cannot be opened the service still runs, with the
// discard sink, so hosting never depends on storage.
func Run(ctx context.Context, cfg Config) error {
	log := cfg.Log
	if log == nil {
		log = io.Discard
	}

	runtimeDir := cfg.RuntimeDir
	if runtimeDir == "" {
		var err error
		runtimeDir, err = session.RuntimeDir()
		if err != nil {
			return err
		}
	}

	var sink service.Sink
	var ob *outbox.Outbox
	path := cfg.OutboxPath
	if path == "" {
		var err error
		path, err = outbox.DefaultPath()
		if err != nil {
			logOutboxUnavailable(log, err)
		}
	}
	if path != "" {
		opened, err := outbox.Open(outbox.Config{Path: path, MaxBytes: cfg.OutboxMaxBytes, Log: log})
		if err != nil {
			logOutboxUnavailable(log, err)
		} else {
			ob = opened
			sink = ob
		}
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	if ob != nil {
		bg.Add(1)
		go func() {
			defer bg.Done()
			ob.RunAgeTimer(bgCtx, cfg.TrimInterval)
		}()

		if cfg.HubAddress != "" {
			hub, hubErr := outbox.NewHTTPHub(cfg.HubAddress, outbox.DefaultHTTPTimeout)
			if hubErr != nil {
				logHubUnusable(log, hubErr)
			} else {
				bg.Add(1)
				go func() {
					defer bg.Done()
					ob.RunForwarder(bgCtx, hub, outbox.ForwarderConfig{
						InitialBackoff: cfg.ForwarderInitialBackoff,
						MaxBackoff:     cfg.ForwarderMaxBackoff,
						Log:            log,
					})
				}()
			}
		}
	}

	svc := service.New(service.Config{RuntimeDir: runtimeDir, Log: log, Sink: sink})
	runErr := svc.Run(ctx)

	// svc.Run flushes the queue before it returns. Stop the timer and
	// forwarder, then close the database, so no write races the close.
	bgCancel()
	bg.Wait()
	if ob != nil {
		if closeErr := ob.Close(); closeErr != nil && runErr == nil {
			runErr = closeErr
		}
	}
	return runErr
}

func logOutboxUnavailable(w io.Writer, err error) {
	_, _ = fmt.Fprintf(w, "service: outbox unavailable: %s; events will be discarded\n", session.Sanitize(err.Error()))
}

func logHubUnusable(w io.Writer, err error) {
	_, _ = fmt.Fprintf(w, "service: hub unusable: %s; events stay in the outbox\n", session.Sanitize(err.Error()))
}
