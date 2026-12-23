// Package cli implements the crucible command-line interface.
package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/version"
)

// NewRootCommand returns the crucible root command. out and errOut receive all output.
func NewRootCommand(out, errOut io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:           "crucible",
		Short:         "Personal AI control center: run, watch and steer coding agents",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version.Get().String(),
	}
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetVersionTemplate("{{.Version}}\n")
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddCommand(
		newVersionCommand(out),
		newRunCommand(errOut),
		newAttachCommand(errOut),
		newLsCommand(out),
		newServiceCommand(errOut),
		newInitCommand(errOut),
		newRouteCommand(out, errOut),
		newTerminalCommand(out, errOut),
		newDoctorCommand(out, errOut),
		newServerCommand(errOut),
		newPairCommand(),
		newUnpairCommand(out, errOut),
		newSessionHostCommand(),
		newHookCommand(),
		newEventsCommand(out, errOut),
		newHarnessCommand(out, errOut),
	)
	return root
}

// Execute runs the CLI with the given args (without the program name) and returns the process exit code.
func Execute(args []string, out, errOut io.Writer) int {
	cmd := NewRootCommand(out, errOut)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			return exitErr.Code
		}
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return 1
	}
	return 0
}
