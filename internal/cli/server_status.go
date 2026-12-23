package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/hubsetup"
)

// serverStatusDeps supplies what `crucible server status` reads. Tests replace
// Docker and the health checker with fakes.
type serverStatusDeps struct {
	Docker  hubsetup.Docker
	Health  hubsetup.HealthChecker
	Out     io.Writer
	HomeDir func() (string, error)
}

// defaultServerStatusDeps returns the real environment.
func defaultServerStatusDeps(out io.Writer) serverStatusDeps {
	return serverStatusDeps{
		Docker:  hubsetup.DockerCLI{},
		Health:  hubsetup.HTTPHealth{},
		Out:     out,
		HomeDir: os.UserHomeDir,
	}
}

// newServerStatusCommand reports the hub's files, containers and health. It
// never prints a secret.
func newServerStatusCommand() *cobra.Command {
	return buildServerStatusCommand(func(cmd *cobra.Command) serverStatusDeps {
		return defaultServerStatusDeps(cmd.OutOrStdout())
	})
}

// buildServerStatusCommand builds the command with an injectable dependency
// supplier.
func buildServerStatusCommand(deps func(*cobra.Command) serverStatusDeps) *cobra.Command {
	var hubFolder string
	cmd := &cobra.Command{
		Use:           "status",
		Short:         "Report the hub's files, containers and health",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServerStatus(cmd.Context(), deps(cmd), hubFolder)
		},
	}
	cmd.Flags().StringVar(&hubFolder, "hub", "", "hub folder (default ~/.crucible/hub)")
	return cmd
}

func runServerStatus(ctx context.Context, deps serverStatusDeps, hubFolder string) error {
	if strings.TrimSpace(hubFolder) == "" {
		home, err := deps.HomeDir()
		if err != nil {
			return fmt.Errorf("find home folder: %w", err)
		}
		hubFolder = filepath.Join(home, ".crucible", "hub")
	}
	hubFolder = filepath.Clean(hubFolder)

	answers, found, err := hubsetup.LoadAnswers(hubsetup.AnswersPath(hubFolder))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("hub is not set up at %s; run crucible init server", hubFolder)
	}

	out := deps.Out
	_, _ = fmt.Fprintf(out, "hub folder: %s\n", hubFolder)
	_, _ = fmt.Fprintf(out, "address: %s\n", answers.Address)
	_, _ = fmt.Fprintf(out, "bind address: %s\n", answers.BindAddress)
	_, _ = fmt.Fprintf(out, "retention: %d days\n", answers.RetentionDays)
	if answers.HubID == "" {
		_, _ = fmt.Fprintln(out, "hub id: not recorded")
	} else {
		_, _ = fmt.Fprintf(out, "hub id: %s\n", answers.HubID)
	}

	keyPath := hubsetup.PayloadKeyPath(hubFolder)
	info, err := os.Lstat(keyPath)
	switch {
	case err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o600:
		_, _ = fmt.Fprintf(out, "payload key: present (0600)\n")
	case err == nil && info.Mode().IsRegular():
		_, _ = fmt.Fprintf(out, "payload key: present (mode %04o; expected 0600)\n", info.Mode().Perm())
	case err == nil:
		_, _ = fmt.Fprintln(out, "payload key: present but not a regular file")
	case errors.Is(err, fs.ErrNotExist):
		_, _ = fmt.Fprintln(out, "payload key: missing (run crucible init server)")
	default:
		_, _ = fmt.Fprintf(out, "payload key: unavailable (%v)\n", err)
	}

	statuses, statusErr := deps.Docker.Status(ctx, hubFolder)
	if statusErr != nil {
		_, _ = fmt.Fprintf(out, "containers: unavailable (%v)\n", statusErr)
	} else if len(statuses) == 0 {
		_, _ = fmt.Fprintln(out, "containers: none")
	} else {
		_, _ = fmt.Fprintln(out, "containers:")
		for _, status := range statuses {
			line := "  " + status.Service + "  " + status.State
			if status.Health != "" {
				line += " (" + status.Health + ")"
			}
			_, _ = fmt.Fprintln(out, line)
		}
	}

	containers, err := deps.Docker.ProjectContainers(ctx, hubsetup.ComposeProjectName)
	if err != nil {
		_, _ = fmt.Fprintf(out, "container ownership: unavailable (%v)\n", err)
	} else {
		for _, container := range containers {
			folder := container.Labels[hubsetup.HubFolderLabel]
			switch {
			case folder == "":
				_, _ = fmt.Fprintf(out,
					"warning: container %s has no hub folder label; it may belong to an older or different install\n", container.Name)
			case folder != hubFolder:
				_, _ = fmt.Fprintf(out,
					"warning: container %s belongs to hub folder %s, not %s\n", container.Name, folder, hubFolder)
			}
		}
	}

	for _, service := range []struct {
		name string
		port string
	}{
		{name: "api", port: "8800"},
		{name: "gateway", port: "8801"},
	} {
		url := hubsetup.HealthURL(answers.BindAddress, service.port)
		if err := deps.Health.Check(ctx, url); err != nil {
			_, _ = fmt.Fprintf(out, "%s health: unreachable\n", service.name)
			continue
		}
		_, _ = fmt.Fprintf(out, "%s health: ok\n", service.name)
	}

	output, err := deps.Docker.Exec(ctx, hubFolder, "api",
		"crucible", "server", "machine", "list", "--format", "json")
	if err != nil {
		_, _ = fmt.Fprintln(out, "paired machines: unknown")
		_, _ = fmt.Fprintln(out, "internal services: unknown")
		return nil
	}
	machines, err := hubsetup.ParseMachineList(output)
	if err != nil {
		_, _ = fmt.Fprintln(out, "paired machines: unknown")
		_, _ = fmt.Fprintln(out, "internal services: unknown")
		return nil
	}
	_, _ = fmt.Fprintf(out, "paired machines: %d\n", hubsetup.CountWorkMachines(machines))
	_, _ = fmt.Fprintf(out, "internal services: %d\n", hubsetup.CountInternalServices(machines))
	return nil
}
