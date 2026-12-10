package cli

import (
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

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
func newServiceRunCommand(errOut io.Writer) *cobra.Command {
	var hubAddr string
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the local service in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			address := hubAddr
			if address == "" {
				address = os.Getenv("CRUCIBLE_HUB")
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			return localsvc.Run(ctx, localsvc.Config{HubAddress: address, Log: errOut})
		},
	}
	cmd.Flags().StringVar(&hubAddr, "hub", "", "hub address for forwarding events (or set CRUCIBLE_HUB)")
	return cmd
}
