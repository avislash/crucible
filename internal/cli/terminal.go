package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/service"
)

// newTerminalCommand returns the client-side command that allows or refuses
// browser terminal access from the hub on this machine.
func newTerminalCommand(out, errOut io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:           "terminal on|off",
		Short:         "Allow or refuse browser terminal access from the hub",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTerminal(cmd.Context(), out, errOut, args[0])
		},
	}
}

// runTerminal writes the terminal setting to client.json and asks a running
// service to apply it without a restart.
func runTerminal(_ context.Context, out, errOut io.Writer, action string) error {
	var enabled bool
	switch action {
	case clientcfg.TerminalOn:
		enabled = true
	case clientcfg.TerminalOff:
		enabled = false
	default:
		_, _ = fmt.Fprintf(errOut, "crucible: unknown terminal action %q; use on or off\n", action)
		return &ExitError{Code: 1}
	}
	if err := clientcfg.SetTerminal(enabled); err != nil {
		if errors.Is(err, clientcfg.ErrNotConfigured) {
			_, _ = fmt.Fprintln(errOut, "crucible: this machine is not set up; run crucible init client first")
			return &ExitError{Code: 1}
		}
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}
	notifyServiceTerminalChanged()
	state := clientcfg.TerminalOff
	if enabled {
		state = clientcfg.TerminalOn
	}
	_, _ = fmt.Fprintf(out, "Browser terminal access from the hub: %s\n", state)
	return nil
}

// notifyServiceTerminalChanged tells a running local service to re-read and
// apply the terminal access setting without a restart. It is best effort:
// there may be no service running.
func notifyServiceTerminalChanged() {
	runtimeDir := existingRuntimeDir()
	if runtimeDir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = service.NotifyTerminalChanged(ctx, runtimeDir)
}
