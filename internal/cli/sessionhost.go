package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/session"
)

// maxSpecSize bounds the session spec read from stdin.
const maxSpecSize = 1 << 20

// newSessionHostCommand returns the hidden session-host command. The service
// starts one of these per session; it reads the spec on stdin so the harness
// environment and arguments never appear in a process listing.
func newSessionHostCommand() *cobra.Command {
	return &cobra.Command{
		Use:    "session-host",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			// A holder runs in its own session with no terminal, so SIGHUP and
			// SIGINT are never delivered by a terminal. Catch and drain them:
			// if the holder was started by a parent that ignored them, an
			// ignored disposition would survive exec into the harness, which
			// would then be unable to be interrupted. Caught dispositions reset
			// to their default on exec, so the harness sees them normally.
			// SIGTERM is caught too, so the holder can terminate the harness
			// gracefully.
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
			defer stop()

			ignored := make(chan os.Signal, 1)
			signal.Notify(ignored, syscall.SIGHUP, syscall.SIGINT)
			defer signal.Stop(ignored)
			go func() {
				for range ignored {
				}
			}()

			spec, err := readSpec(os.Stdin)
			if err != nil {
				reportSessionHostError(err)
				return &ExitError{Code: 1}
			}
			runtimeDir := spec.RuntimeDir
			if runtimeDir != "" {
				// The service carries its own runtime folder in the spec, so
				// the holder must not derive one from a different environment.
				if err := session.EnsureRuntimeDir(runtimeDir); err != nil {
					reportSessionHostError(err)
					return &ExitError{Code: 1}
				}
			} else {
				runtimeDir, err = session.RuntimeDir()
				if err != nil {
					reportSessionHostError(err)
					return &ExitError{Code: 1}
				}
			}
			code, err := session.Host(ctx, runtimeDir, spec)
			if err != nil {
				reportSessionHostError(err)
				return &ExitError{Code: 1}
			}
			return &ExitError{Code: code}
		},
	}
}

// reportSessionHostError writes the one diagnostic the holder is allowed to
// print: the reason it failed before or instead of hosting. The service
// captures this to explain a start failure to the client.
func reportSessionHostError(err error) {
	_, _ = fmt.Fprintf(os.Stderr, "crucible session-host: %v\n", err)
}

// readSpec reads one JSON session spec, enforcing the size limit. The service
// terminates the spec with a newline, which does not count against the limit.
func readSpec(r io.Reader) (session.Spec, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSpecSize+1))
	if err != nil {
		return session.Spec{}, err
	}
	if len(data) > maxSpecSize {
		if len(data) != maxSpecSize+1 || data[maxSpecSize] != '\n' {
			return session.Spec{}, errors.New("session-host: session spec exceeds 1 MiB")
		}
		data = data[:maxSpecSize]
	}
	var spec session.Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return session.Spec{}, err
	}
	return spec, nil
}
