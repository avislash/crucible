// Package localsvc runs the local crucible service wiring: the outbox, its age
// timer, the hub forwarder and the service itself. It is shared by
// "crucible service run" and by tools that need the same wiring with different
// limits (the load tool's configurable service child).
package localsvc

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/outbox"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/service"
	"github.com/avislash/crucible/internal/session"
	"github.com/avislash/crucible/internal/termrelay"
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
	// TokenSource returns the machine token for HubAddress. It is called when
	// forwarding starts, again every TokenRetryInterval while no token is
	// available, and after the hub rejects the token. When it is nil and
	// InsecureNoAuth is false, nothing is forwarded: events stay in the outbox.
	// The shipped service command always supplies ClientTokenSource.
	TokenSource func() (string, error)
	// TokenRetryInterval is how often a missing token is retried. Zero means
	// DefaultTokenRetryInterval (60s).
	TokenRetryInterval time.Duration
	// TokenRefreshInterval is how often a cached or rejected token is re-read
	// from TokenSource so a changed token file or keychain entry is picked up
	// without a restart or pair notification. Zero means
	// DefaultTokenRefreshInterval (5s).
	TokenRefreshInterval time.Duration
	// InsecureNoAuth is the explicit, test-only opt-out from machine-token
	// authentication. It makes the service forward without a token and never
	// send an Authorization header. Only the load tool sets it, and only for a
	// loopback hub; the shipped service command never sets it implicitly.
	// Default false.
	InsecureNoAuth bool
	// TerminalAccess reports whether the client-side browser terminal access
	// setting is on. While it returns false the terminal relay client does not
	// dial the hub, and an Open frame on an existing link is refused with
	// "denied". Nil means enabled for direct callers that do not pass a
	// setting; the shipped service command always supplies a function that
	// reads client.json.
	TerminalAccess func() bool
	// OutboxMaxBytes is the outbox size cap. Zero means outbox.DefaultMaxBytes.
	OutboxMaxBytes int64
	// ForwarderInitialBackoff and ForwarderMaxBackoff configure the forwarder
	// retry delays. Zero values use the outbox defaults.
	ForwarderInitialBackoff time.Duration
	ForwarderMaxBackoff     time.Duration
	// TrimInterval is how often the age cap is checked. Zero means
	// outbox.DefaultTrimInterval.
	TrimInterval time.Duration
	// Relay configures the local Anthropic relay. A zero Port or HubURL
	// disables it. The relay is independent of the outbox and hooks.
	Relay RelayConfig
	// ClientEnv supplies the client paths (Claude settings, CA folder) used by
	// the status reporter and the relay CA. Zero Home means the status reporter
	// reads the user's default paths; the relay only loads a CA from an
	// explicitly configured environment.
	ClientEnv harness.Env
	// Status configures the client status reporter.
	Status StatusConfig
	// Flat aliases for the status reporter settings (used when the matching
	// StatusConfig field is zero).
	StatusInterval      time.Duration
	StatusRetryInitial  time.Duration
	StatusRetryMax      time.Duration
	StatusTimeout       time.Duration
	StatusCheckInterval time.Duration
	StatusDisabled      bool
	// Log receives one line per service event. Nil discards them.
	Log io.Writer
}

// RelayConfig configures the local relay started by Run. Port and HubURL come
// from client.json, which `crucible init client` writes.
type RelayConfig struct {
	Port   int
	HubURL string
	Log    io.Writer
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
	var forwardingTokenHub *tokenHub
	var relayClient *termrelay.Client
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
				// Choose the forwarding hub explicitly. The shipped service
				// supplies ClientTokenSource, so it forwards only with a paired
				// token. InsecureNoAuth is the test-only opt-out: the raw hub
				// sends no Authorization header. With neither, nothing is
				// forwarded and events stay in the outbox.
				var forwardHub outbox.Hub
				switch {
				case cfg.InsecureNoAuth:
					forwardHub = hub
					_, _ = fmt.Fprintln(log, "service: forwarding without authentication (test mode, loopback hub)")
				case cfg.TokenSource != nil:
					forwardingTokenHub = newTokenHub(hub, cfg.TokenSource, cfg.TokenRetryInterval, cfg.TokenRefreshInterval, log)
					forwardHub = forwardingTokenHub
				}
				if forwardHub != nil {
					bg.Add(1)
					go func() {
						defer bg.Done()
						ob.RunForwarder(bgCtx, forwardHub, outbox.ForwarderConfig{
							InitialBackoff: cfg.ForwarderInitialBackoff,
							MaxBackoff:     cfg.ForwarderMaxBackoff,
							Log:            log,
						})
					}()
				}
			}
		}
	}

	clientEnv := cfg.ClientEnv
	if clientEnv.Home == "" {
		clientEnv = harness.DefaultEnv()
	}
	relayCADir := ""
	if cfg.ClientEnv.Home != "" {
		relayCADir = relay.CADir(cfg.ClientEnv.ConfigDir())
	}

	// Take the socket-activated listener once, whether or not the relay is
	// configured. Without relay settings it must still be accepted and closed,
	// or systemd-activated connections to the port would hang.
	relayEnabled := cfg.Relay.Port > 0 && cfg.Relay.HubURL != ""
	relayLog := cfg.Relay.Log
	if relayLog == nil {
		relayLog = log
	}

	ln, _, actErr := relay.ActivatedListener()
	if actErr != nil {
		_, _ = fmt.Fprintf(log, "service: inherited relay socket refused: %s\n", session.Sanitize(actErr.Error()))
		ln = nil
	}
	if ln != nil && !isLoopbackListener(ln) {
		_, _ = fmt.Fprintf(log, "service: inherited relay listener is not loopback; refusing it\n")
		_ = ln.Close()
		ln = nil
	}

	if relayEnabled {
		if ln == nil {
			var listenErr error
			ln, listenErr = relay.Listen(cfg.Relay.Port)
			if listenErr != nil {
				_, _ = fmt.Fprintf(log, "service: relay unavailable: %s\n", session.Sanitize(listenErr.Error()))
				ln = nil
			}
		}
		if ln != nil {
			// The relay gets the service lifetime context, not bgCtx, so a
			// SIGTERM/SIGINT begins its drain at once: it closes the inherited
			// listener (new connections stay queued in systemd's socket for
			// the next process) and lets in-flight requests finish while the
			// event service shuts down. bg.Wait still waits for the drain to
			// finish before Run returns. Event and terminal-relay shutdown
			// keep their existing order.
			if err := startRelay(ctx, &bg, ln, cfg.Relay.Port, cfg.Relay.HubURL, relayCADir, cfg.TokenSource, relayLog); err != nil {
				_, _ = fmt.Fprintf(log, "service: relay unavailable: %s\n", session.Sanitize(err.Error()))
			}
		}
	} else if ln != nil {
		// No relay settings: fail connections fast instead of letting them hang.
		startRejectingListener(bgCtx, &bg, ln)
	}

	// The terminal relay runs alongside the service whenever a hub address and a
	// machine token source are configured. It waits for the token, so it starts
	// even before pairing finishes. It never blocks hosting or the hook socket.
	if cfg.HubAddress != "" && cfg.TokenSource != nil && !cfg.InsecureNoAuth {
		client, relayErr := termrelay.New(termrelay.Config{
			HubURL:      cfg.HubAddress,
			RuntimeDir:  runtimeDir,
			TokenSource: cfg.TokenSource,
			Access:      cfg.TerminalAccess,
			Log:         log,
		})
		if relayErr != nil {
			_, _ = fmt.Fprintf(log, "service: terminal relay unavailable: %s\n", session.Sanitize(relayErr.Error()))
		} else {
			relayClient = client
			bg.Add(1)
			go func() {
				defer bg.Done()
				client.Run(bgCtx)
			}()
		}
	}

	status := startStatusReporter(bgCtx, &bg, cfg, clientEnv, ob != nil, log)

	svc := service.New(service.Config{
		RuntimeDir: runtimeDir,
		Log:        log,
		Sink:       sink,
		OnTokenChanged: func() {
			if forwardingTokenHub != nil {
				forwardingTokenHub.NotifyTokenChanged()
			}
			if relayClient != nil {
				relayClient.NotifyTokenChanged()
			}
			if status != nil {
				status.NotifyTokenChanged()
			}
		},
		OnTerminalChanged: func() {
			if relayClient != nil {
				relayClient.NotifyAccessChanged()
			}
		},
	})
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

// startRelay creates the relay on the prepared listener and runs it in its own
// goroutine. It returns an error only when the relay cannot start at all; a
// later serve error is logged by the goroutine. Cancelling ctx starts the
// relay's graceful drain; the goroutine finishes only after in-flight relay
// requests complete or the relay's drain limit expires.
func startRelay(ctx context.Context, bg *sync.WaitGroup, ln net.Listener, port int, hubURL, caDir string, tokenSource func() (string, error), log io.Writer) error {
	server, err := relay.New(relay.Config{
		Port:        port,
		HubURL:      hubURL,
		CADir:       caDir,
		TokenSource: tokenSource,
		Log:         log,
	})
	if err != nil {
		_ = ln.Close()
		return err
	}

	bg.Add(1)
	go func() {
		defer bg.Done()
		if serveErr := server.Serve(ctx, ln); serveErr != nil {
			_, _ = fmt.Fprintf(log, "service: relay stopped: %s\n", session.Sanitize(serveErr.Error()))
		}
	}()
	return nil
}

// isLoopbackListener reports whether an inherited listener is bound to a
// loopback address. Anything else is refused.
func isLoopbackListener(ln net.Listener) bool {
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return false
	}
	return addr.IP != nil && addr.IP.IsLoopback()
}

// startRejectingListener accepts and immediately closes connections when no
// relay settings are configured, so Claude Code gets a fast error rather than a
// hang. It stops when the listener closes or the context is cancelled.
func startRejectingListener(ctx context.Context, bg *sync.WaitGroup, ln net.Listener) {
	bg.Add(1)
	go func() {
		defer bg.Done()
		go func() {
			<-ctx.Done()
			_ = ln.Close()
		}()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
}

func logOutboxUnavailable(w io.Writer, err error) {
	_, _ = fmt.Fprintf(w, "service: outbox unavailable: %s; events will be discarded\n", session.Sanitize(err.Error()))
}

func logHubUnusable(w io.Writer, err error) {
	_, _ = fmt.Fprintf(w, "service: hub unusable: %s; events stay in the outbox\n", session.Sanitize(err.Error()))
}
