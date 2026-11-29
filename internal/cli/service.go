package cli

import (
	"io"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/service"
	"github.com/avislash/crucible/internal/session"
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
// and the launchd job do.
func newServiceRunCommand(errOut io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the local service in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			runtimeDir, err := session.RuntimeDir()
			if err != nil {
				return err
			}
			svc := service.New(service.Config{RuntimeDir: runtimeDir, Log: errOut})

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			return svc.Run(ctx)
		},
	}
}
