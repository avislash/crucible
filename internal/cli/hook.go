package cli

import (
	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/hook"
)

// newHookCommand returns the hidden hook command. It reads a harness hook
// payload on stdin, reports it to the local service and always exits 0 without
// printing anything, so it never affects the harness.
func newHookCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "hook",
		Hidden:             true,
		Short:              "Receive a harness hook event (internal)",
		Args:               cobra.ArbitraryArgs,
		DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			hook.Main()
			return nil
		},
	}
}
