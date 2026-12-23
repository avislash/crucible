package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/setup"
)

// routeOptions are the flags of `crucible route claude on|off`.
type routeOptions struct {
	File     string
	Yes      bool
	DryRun   bool
	RemoveCA bool
}

// newRouteCommand returns the route command tree.
func newRouteCommand(out, errOut io.Writer) *cobra.Command {
	return buildRouteCommand(out, errOut, defaultHarnessDeps)
}

// buildRouteCommand builds the route command tree with an injectable
// dependency supplier.
func buildRouteCommand(out, errOut io.Writer, deps func() harnessDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "route",
		Short:         "Turn Claude Code model traffic through the local relay on or off",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newRouteClaudeCommand(out, errOut, deps))
	return cmd
}

// newRouteClaudeCommand is the escape hatch: it changes only crucible's
// ANTHROPIC_BASE_URL in Claude Code's user settings, with a preview and
// backup, and restores the file byte for byte when nothing else changed.
func newRouteClaudeCommand(out, errOut io.Writer, deps func() harnessDeps) *cobra.Command {
	var opts routeOptions
	cmd := &cobra.Command{
		Use:   "claude on|off",
		Short: "Route Claude Code through the local relay, or stop doing so",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRouteClaude(cmd.Context(), out, errOut, deps(), args[0], opts)
		},
	}
	cmd.Flags().StringVar(&opts.File, "file", "", "settings file to edit (default: Claude Code's own)")
	cmd.Flags().BoolVar(&opts.Yes, "yes", false, "apply without asking")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "print the diff and exit without changing anything")
	cmd.Flags().BoolVar(&opts.RemoveCA, "remove-ca", false, "with off, remove the crucible CA files as well")
	return cmd
}

// runRouteClaude adds or removes the proxy route env keys (and removes a
// legacy crucible base URL when migrating). Turning the route off still works
// when harnesses.json is missing or unreadable: it then removes only env keys
// with exactly crucible's shape.
func runRouteClaude(ctx context.Context, out, errOut io.Writer, deps harnessDeps, action string, opts routeOptions) error {
	if err := validateHarnessEnv(errOut, deps.Env); err != nil {
		return err
	}

	var enable bool
	switch action {
	case "on":
		enable = true
	case "off":
		enable = false
	default:
		_, _ = fmt.Fprintf(errOut, "crucible: unknown route action %q; use on or off\n", action)
		return &ExitError{Code: 1}
	}

	adapter := harness.NewClaude(deps.Env)
	path, err := resolveSettingsPath(adapter, opts.File)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	if enable && opts.RemoveCA {
		_, _ = fmt.Fprintln(errOut, "crucible: --remove-ca can only be used with route claude off")
		return &ExitError{Code: 1}
	}

	state, stateErr := harness.LoadState(deps.Env)
	stateWarned := false
	warnUnreadableState := func(loadErr error) {
		if stateWarned {
			return
		}
		stateWarned = true
		_, _ = fmt.Fprintf(errOut, "crucible: harness state was unreadable: %v; continuing without the saved route record\n", loadErr)
	}
	if stateErr != nil {
		if enable {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", stateErr)
			return &ExitError{Code: 1}
		}
		warnUnreadableState(stateErr)
		state = nil
	}
	var target *harness.Target
	if state != nil {
		target = state.Target("claude", path)
	}

	// Turning routing off needs no client settings: the recorded route is not
	// the only fact required, so the escape hatch works when client.json is
	// missing, corrupt or has no relay settings. Without a usable route record
	// the fallback matches only keys with exactly crucible's shape, using the
	// relay port from client.json or the default.
	var proxyURL string
	var keys map[string]string
	fallbackPort := clientcfg.DefaultRelayPort
	if cfg, cfgErr := clientcfg.Load(); cfgErr == nil && cfg.RelayPort > 0 {
		fallbackPort = cfg.RelayPort
	}
	fallbackKeys := proxyRouteKeys(fallbackPort, caCertPathFor(deps.Env))
	if enable {
		cfg, cfgErr := clientcfg.Load()
		if errors.Is(cfgErr, clientcfg.ErrNotConfigured) {
			_, _ = fmt.Fprintln(errOut, "crucible: this machine is not set up; run crucible init client first")
			return &ExitError{Code: 1}
		}
		if cfgErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", cfgErr)
			return &ExitError{Code: 1}
		}
		if cfg.Gateway == "" || cfg.RelayPort == 0 {
			_, _ = fmt.Fprintln(errOut, "crucible: the local relay is not configured; run crucible init client first")
			return &ExitError{Code: 1}
		}
		proxyURL = proxyURLFor(cfg.RelayPort)
		keys = proxyRouteKeys(cfg.RelayPort, caCertPathFor(deps.Env))
		previous := map[string]string{}
		if target != nil && target.Route != nil {
			previous = target.Route.Settings()
		}
		conflicts, conflictErr := harness.FindProxyConflicts(harness.ProxyConflictOptions{
			UserSettingsPath:    path,
			Expected:            keys,
			Previous:            previous,
			ManagedSettingsPath: deps.ManagedSettingsPath,
			ProjectDir:          projectDirOrCurrent(deps.ProjectDir),
			LookupEnv:           deps.LookupEnv,
		})
		if conflictErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", conflictErr)
			return &ExitError{Code: 1}
		}
		if len(conflicts) > 0 {
			_, _ = fmt.Fprintln(errOut, "crucible: refusing to enable the proxy route because of conflicting proxy settings:")
			for _, conflict := range conflicts {
				_, _ = fmt.Fprintf(errOut, "  - %s\n", conflict.Error())
			}
			return &ExitError{Code: 1}
		}
		if !opts.DryRun {
			if gateErr := checkRelayGate(ctx, deps.gateDeps(), cfg.RelayPort); gateErr != nil {
				_, _ = fmt.Fprintf(errOut, "crucible: routing not enabled: %v\n", gateErr)
				return &ExitError{Code: 1}
			}
		}
	}

	planRoute := func(target *harness.Target) ([]setup.Change, *harness.Target, error) {
		if enable {
			return adapter.PlanSetRoute(target, harness.RouteOptions{
				SettingsPath: path,
				Mode:         harness.ProxyRouteMode,
				Keys:         keys,
				ProxyURL:     proxyURL,
				CAPath:       caCertPathFor(deps.Env),
				Enable:       true,
			})
		}
		if target != nil && target.Route != nil {
			if target.Route.IsProxy() {
				return adapter.PlanSetRoute(target, harness.RouteOptions{
					SettingsPath: path,
					Enable:       false,
				})
			}
			value := target.Route.Value
			return adapter.PlanSetBaseURL(target, harness.RouteOptions{
				SettingsPath: path,
				Value:        value,
				Enable:       false,
			})
		}
		changes, planErr := adapter.PlanRemoveMatchingProxyKeys(path, fallbackKeys)
		return changes, nil, planErr
	}

	changes, _, err := planRoute(target)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	if len(changes) == 0 {
		if enable {
			_, _ = fmt.Fprintf(out, "Claude Code is already routed through %s; nothing to change\n", proxyURL)
		} else {
			_, _ = fmt.Fprintln(out, "Claude Code is not routed through crucible; nothing to change")
		}
		if saveErr := saveRoutingAnswer(enable); saveErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
			return &ExitError{Code: 1}
		}
		if !enable && opts.RemoveCA && !opts.DryRun {
			if err := removeCAIfSafe(out, errOut, deps, path); err != nil {
				return err
			}
		}
		return nil
	}

	printChanges(out, changes)
	if opts.DryRun {
		_, _ = fmt.Fprintln(out, "Dry run: no changes written.")
		return nil
	}
	if !opts.Yes {
		if !deps.StdinIsTerminal {
			_, _ = fmt.Fprintln(errOut, "crucible: refusing to change files without a terminal on stdin; use --yes")
			return &ExitError{Code: 1}
		}
		if !confirmApply(deps.Stdin, out) {
			_, _ = fmt.Fprintln(out, "Aborted; nothing changed.")
			return nil
		}
	}

	lock, err := harness.Lock(deps.Env)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}
	defer func() { _ = lock.Unlock() }()

	// Re-read the state under the lock so a concurrent run's target is not lost.
	state, stateErr = harness.LoadState(deps.Env)
	if stateErr != nil {
		if enable {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", stateErr)
			return &ExitError{Code: 1}
		}
		warnUnreadableState(stateErr)
		state = nil
		target = nil
	} else {
		target = state.Target("claude", path)
	}
	fallback := !enable && (target == nil || target.Route == nil)
	var updated *harness.Target
	changes, updated, err = planRoute(target)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}
	if len(changes) == 0 {
		_, _ = fmt.Fprintln(out, "Nothing changed.")
		return nil
	}

	for _, change := range changes {
		if mkErr := ensureParentDir(change); mkErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", mkErr)
			return &ExitError{Code: 1}
		}
		backup, applyErr := setup.Apply(change, deps.Env.BackupDir(), deps.now())
		if applyErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", applyErr)
			return &ExitError{Code: 1}
		}
		if updated != nil {
			if updated.BackupPath == "" && change.Old != nil && updated.BeforeSHA256 != "" {
				updated.BackupPath = backup
			}
			if updated.Route != nil && updated.Route.BackupPath == "" {
				updated.Route.BackupPath = backup
			}
		}
	}

	if !fallback && state != nil {
		if updated == nil {
			state.DeleteTarget("claude", path)
		} else {
			state.PutRecord("claude", harness.Record{Targets: map[string]*harness.Target{path: updated}})
		}
		if saveErr := harness.SaveState(deps.Env, state); saveErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
			return &ExitError{Code: 1}
		}
	}
	if saveErr := saveRoutingAnswer(enable); saveErr != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
		return &ExitError{Code: 1}
	}

	if enable {
		_, _ = fmt.Fprintf(out, "Claude Code now routes model traffic through the local proxy at %s\n", proxyURL)
		_, _ = fmt.Fprintln(out, "Changes apply to new Claude Code sessions only; restart running sessions to pick them up.")
	} else {
		_, _ = fmt.Fprintln(out, "Claude Code now calls Anthropic directly")
		_, _ = fmt.Fprintln(out, "Changes apply to new Claude Code sessions only; restart running sessions to pick them up.")
		if opts.RemoveCA {
			if err := removeCAIfSafe(out, errOut, deps, path); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeCAIfSafe removes the crucible CA only when none of crucible's proxy
// env keys remain in any Claude Code settings scope crucible knows about.
func removeCAIfSafe(out, errOut io.Writer, deps harnessDeps, userSettingsPath string) error {
	leftovers, err := harness.FindProxyKeySettings(harness.ProxyConflictOptions{
		UserSettingsPath:    userSettingsPath,
		ManagedSettingsPath: deps.ManagedSettingsPath,
		ProjectDir:          projectDirOrCurrent(deps.ProjectDir),
	}, []string{harness.HTTPSProxyKey, harness.NoProxyKey, harness.NodeExtraCAKey})
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: refusing --remove-ca: cannot check Claude Code settings: %v\n", err)
		return &ExitError{Code: 1}
	}
	if len(leftovers) > 0 {
		_, _ = fmt.Fprintln(errOut, "crucible: refusing --remove-ca while proxy route keys are still set:")
		for _, item := range leftovers {
			_, _ = fmt.Fprintf(errOut, "  - %s\n", item)
		}
		return &ExitError{Code: 1}
	}
	if err := relay.RemoveCA(caDirFor(deps.Env)); err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}
	_, _ = fmt.Fprintln(out, "Removed the crucible CA.")
	return nil
}

// saveRoutingAnswer records the routing choice so a later `harness add` or
// `init client --yes` does not silently turn routing back on (or off).
func saveRoutingAnswer(routing bool) error {
	answers, err := clientcfg.LoadAnswers()
	if errors.Is(err, clientcfg.ErrNotConfigured) {
		answers = clientcfg.DefaultAnswers()
	} else if err != nil {
		return err
	}
	answers.ClaudeRouting = routing
	return clientcfg.SaveAnswers(answers)
}

// projectDirOrCurrent returns dir, or the current folder when dir is empty.
func projectDirOrCurrent(dir string) string {
	if dir != "" {
		return dir
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return cwd
}
