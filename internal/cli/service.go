package cli

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/localsvc"
)

// newServiceCommand returns the service command and its subcommands.
func newServiceCommand(errOut io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Manage the local background service",
	}
	cmd.AddCommand(newServiceRunCommand(errOut))
	return cmd
}

// newServiceRunCommand runs the service in the foreground, as the systemd unit
// and the launchd job do. The wiring (outbox, age timer, forwarder, service)
// lives in internal/localsvc, shared with tools that need the same wiring.
//
// The service forwards events only when it has a machine token. --insecure-no-auth
// is a hidden, test-only opt-out used by crucible-load's fake hub; it is
// accepted only for a loopback hub and is never enabled implicitly.
func newServiceRunCommand(errOut io.Writer) *cobra.Command {
	var (
		hubAddr        string
		insecureNoAuth bool
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the local service in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			address := hubAddr
			if address == "" {
				address = os.Getenv("CRUCIBLE_HUB")
			}

			cfg, cfgErr := clientcfg.Load()
			if cfgErr != nil && !errors.Is(cfgErr, clientcfg.ErrNotConfigured) {
				// A broken client.json must not stop hosting or hooks. Run
				// without relay settings and without forwarding; the hub flag
				// or CRUCIBLE_HUB can still supply an address.
				_, _ = fmt.Fprintf(errOut,
					"crucible: client settings unavailable: %v; running without relay and forwarding\n", cfgErr)
				cfg = clientcfg.Config{}
				cfgErr = clientcfg.ErrNotConfigured
			}
			if address == "" && cfgErr == nil {
				address = cfg.Hub
			}
			if u, parseErr := url.Parse(strings.TrimSpace(address)); parseErr == nil && u.User != nil {
				return fmt.Errorf("hub address must not contain a username or password")
			}

			// Never let the test-only opt-out reach a hub that is not on this
			// machine: fail before the service starts.
			if insecureNoAuth && !isLoopbackHub(address) {
				return fmt.Errorf("--insecure-no-auth requires a loopback hub address (localhost, 127.0.0.0/8 or ::1); %q is not loopback", address)
			}

			var tokenSource func() (string, error)
			if !insecureNoAuth {
				tokenSource = localsvc.ClientTokenSource(address)
			}

			var relayCfg localsvc.RelayConfig
			if cfgErr == nil && cfg.RelayPort > 0 && cfg.Gateway != "" {
				relayCfg = localsvc.RelayConfig{
					Port:   cfg.RelayPort,
					HubURL: cfg.Gateway,
					Log:    errOut,
				}
			}

			terminalAccess := func() bool {
				loaded, loadErr := clientcfg.Load()
				if loadErr != nil {
					return false
				}
				return loaded.TerminalEnabled()
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			return localsvc.Run(ctx, localsvc.Config{
				HubAddress:     address,
				TokenSource:    tokenSource,
				InsecureNoAuth: insecureNoAuth,
				TerminalAccess: terminalAccess,
				Relay:          relayCfg,
				ClientEnv:      harness.DefaultEnv(),
				Log:            errOut,
			})
		},
	}
	cmd.Flags().StringVar(&hubAddr, "hub", "", "hub address for forwarding events (or set CRUCIBLE_HUB)")
	cmd.Flags().BoolVar(&insecureNoAuth, "insecure-no-auth", false, "test only: forward without a machine token to a loopback hub")
	_ = cmd.Flags().MarkHidden("insecure-no-auth")
	return cmd
}

// isLoopbackHub reports whether address names a loopback host: localhost, an
// address in 127.0.0.0/8, or ::1. It is the only place --insecure-no-auth is
// allowed.
func isLoopbackHub(address string) bool {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
