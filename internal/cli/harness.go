package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/setup"
	"github.com/avislash/crucible/internal/unit"
)

// harnessDeps supplies every path and terminal fact the harness commands need,
// so tests can run them against temporary folders.
type harnessDeps struct {
	Env             harness.Env
	Stdin           io.Reader
	StdinIsTerminal bool
	Now             func() time.Time
	// Platform, Manager and RelayTest drive the shared routing gate used by
	// `harness add` and `route claude on`.
	Platform   unit.Platform
	Manager    unit.Manager
	RelayProbe func(ctx context.Context, relayBase, caCertPath string) error
	RelayTest  func(ctx context.Context, relayBase string) error
	// SaveState is a seam for tests that need the state save to fail after the
	// settings file has already been written. Nil means harness.SaveState.
	SaveState func(env harness.Env, st *harness.State) error
	// ManagedSettingsPath, ProjectDir and LookupEnv let tests supply the
	// managed settings file, project folder and shell environment without
	// touching the real ones. Empty LookupEnv means os.LookupEnv.
	ManagedSettingsPath string
	ProjectDir          string
	LookupEnv           func(string) (string, bool)
}

// defaultHarnessDeps returns the real environment. It is called lazily, so
// building the command tree (including --help) never reads the user's home.
func defaultHarnessDeps() harnessDeps {
	platform := unit.PlatformFor(runtime.GOOS)
	projectDir, _ := os.Getwd()
	return harnessDeps{
		Env:                 harness.DefaultEnv(),
		Stdin:               os.Stdin,
		StdinIsTerminal:     term.IsTerminal(int(os.Stdin.Fd())), // #nosec G115 -- file descriptors fit in int.
		Now:                 func() time.Time { return time.Now().UTC() },
		Platform:            platform,
		Manager:             unit.NewManager(platform, io.Discard),
		RelayProbe:          defaultRelayProbe,
		ManagedSettingsPath: harness.DefaultManagedSettingsPath(),
		ProjectDir:          projectDir,
		LookupEnv:           os.LookupEnv,
	}
}

// gateDeps returns the shared gate's dependencies for these harness deps.
func (d harnessDeps) gateDeps() relayGateDeps {
	return relayGateDeps{
		Env:        d.Env,
		Platform:   d.Platform,
		Manager:    d.Manager,
		RelayProbe: d.RelayProbe,
		RelayTest:  d.RelayTest,
	}
}

// newHarnessCommand returns the harness command tree using the real
// environment.
func newHarnessCommand(out, errOut io.Writer) *cobra.Command {
	return buildHarnessCommand(out, errOut, defaultHarnessDeps)
}

// buildHarnessCommand builds the harness command tree with an injectable
// dependency supplier.
func buildHarnessCommand(out, errOut io.Writer, deps func() harnessDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "harness",
		Short:         "Set up or remove a harness's crucible integration",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(
		newHarnessAddCommand(out, errOut, deps),
		newHarnessRemoveCommand(out, errOut, deps),
		newHarnessListCommand(out, errOut, deps),
	)
	return cmd
}

func newHarnessAddCommand(out, errOut io.Writer, deps func() harnessDeps) *cobra.Command {
	var file string
	var yes, dryRun, generic bool
	var alias, noAlias bool
	cmd := &cobra.Command{
		Use:   "add <harness>",
		Short: "Install a harness's crucible integration",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return harnessAdd(cmd.Context(), out, errOut, deps(), args[0], file, yes, dryRun, generic, alias, noAlias)
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "settings file to edit (default: the harness's own)")
	cmd.Flags().BoolVar(&yes, "yes", false, "apply without asking")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the diff and exit without changing anything")
	cmd.Flags().BoolVar(&generic, "generic", false, "set up a harness with no adapter (not available yet)")
	cmd.Flags().BoolVar(&alias, "alias", false, "install the claude shell alias and record the choice")
	cmd.Flags().BoolVar(&noAlias, "no-alias", false, "remove the claude shell alias and record the choice")
	return cmd
}

func newHarnessRemoveCommand(out, errOut io.Writer, deps func() harnessDeps) *cobra.Command {
	var file string
	var yes, dryRun bool
	cmd := &cobra.Command{
		Use:   "remove <harness>",
		Short: "Undo a harness's crucible integration",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return harnessRemove(out, errOut, deps(), args[0], file, yes, dryRun)
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "settings file to edit (default: the harness's own)")
	cmd.Flags().BoolVar(&yes, "yes", false, "apply without asking")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the diff and exit without changing anything")
	return cmd
}

func newHarnessListCommand(out, errOut io.Writer, deps func() harnessDeps) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Show each known harness and the health of its setup",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return harnessList(out, errOut, deps(), asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the list as one JSON object")
	return cmd
}

// aliasInstallPlan is the planned shell alias part of a harness command.
type aliasInstallPlan struct {
	changes []setup.Change
	record  *harness.AliasTarget
	install bool
	remove  bool
	path    string
}

// planAliasInstall plans installing, keeping or removing a harness's alias
// block when the shell is bash. Non-bash shells are skipped.
func planAliasInstall(env harness.Env, previous *harness.AliasTarget, name string, enabled bool, now time.Time) (aliasInstallPlan, error) {
	if !harness.IsBash(env.Shell) {
		return aliasInstallPlan{}, nil
	}
	if !enabled {
		if previous == nil {
			return aliasInstallPlan{}, nil
		}
		changes, err := harness.PlanAliasRemove(env, previous)
		if err != nil {
			return aliasInstallPlan{}, err
		}
		return aliasInstallPlan{changes: changes, remove: true, path: previous.Path}, nil
	}
	changes, record, err := harness.PlanAliasAdd(env, previous, []string{name}, now)
	if err != nil {
		return aliasInstallPlan{}, err
	}
	path := ""
	if len(changes) > 0 {
		path = changes[0].Path
	} else if previous != nil {
		path = previous.Path
	} else if record != nil {
		path = record.Path
	}
	return aliasInstallPlan{changes: changes, record: record, install: true, path: path}, nil
}

// saveAliasRecord stores only a harness alias record under the lock.
func saveAliasRecord(env harness.Env, name string, alias *harness.AliasTarget) error {
	lock, err := harness.Lock(env)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	state, err := harness.LoadState(env)
	if err != nil {
		return err
	}
	state.SetAlias(name, alias)
	return harness.SaveState(env, state)
}

// saveAliasAnswer records the claude alias decision in answers.json when it
// changed from what was loaded.
func saveAliasAnswer(saved clientcfg.Answers, enabled, asked bool) error {
	if saved.ClaudeAlias == enabled && saved.ClaudeAliasAsked == asked {
		return nil
	}
	saved.ClaudeAlias = enabled
	saved.ClaudeAliasAsked = asked
	return clientcfg.SaveAnswers(saved)
}

// harnessAdd installs one harness's integration.
func harnessAdd(ctx context.Context, out, errOut io.Writer, deps harnessDeps, name, file string, yes, dryRun, generic, alias, noAlias bool) error {
	if generic {
		_, _ = fmt.Fprintln(errOut, "crucible: generic harnesses are not available yet (M7)")
		return &ExitError{Code: 1}
	}
	if alias && noAlias {
		_, _ = fmt.Fprintln(errOut, "crucible: --alias and --no-alias cannot be used together")
		return &ExitError{Code: 1}
	}
	if (alias || noAlias) && name != "claude" {
		_, _ = fmt.Fprintln(errOut, "crucible: --alias and --no-alias are only supported for claude")
		return &ExitError{Code: 1}
	}
	if err := validateHarnessEnv(errOut, deps.Env); err != nil {
		return err
	}
	adapter, err := lookupHarnessAdapter(errOut, deps.Env, name)
	if err != nil {
		return err
	}

	path, err := resolveSettingsPath(adapter, file)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	state, err := harness.LoadState(deps.Env)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	pr := newPrompter(deps.Stdin, out)

	// Use the same saved answers as `crucible init client`, so the two
	// commands produce the same result.
	answers := harness.Answers{Hooks: true}
	removeRoute := false
	saved, savedErr := clientcfg.LoadAnswers()
	if savedErr == nil {
		if saved.ClaudeRouting && saved.Gateway != "" && saved.RelayPort > 0 {
			gateOK := true
			if !dryRun {
				if gateErr := checkRelayGate(ctx, deps.gateDeps(), saved.RelayPort); gateErr != nil {
					gateOK = false
					_, _ = fmt.Fprintf(errOut, "crucible: routing not enabled: %v\n", gateErr)
				}
			}
			if gateOK {
				answers.RouteMode = harness.ProxyRouteMode
				answers.ProxyURL = proxyURLFor(saved.RelayPort)
				answers.CAPath = caCertPathFor(deps.Env)
			}
		} else if !saved.ClaudeRouting {
			removeRoute = true
		} else {
			_, _ = fmt.Fprintln(errOut, "crucible: routing not enabled: the local relay is not configured in answers.json")
		}
	} else if !errors.Is(savedErr, clientcfg.ErrNotConfigured) {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", savedErr)
		return &ExitError{Code: 1}
	}
	if savedErr != nil {
		saved = clientcfg.DefaultAnswers()
	}

	// Offer the bash alias for the claude harness. The choice is recorded in
	// answers.json so a rerun keeps it. --alias and --no-alias change it
	// deliberately without prompting.
	var previousAlias *harness.AliasTarget
	aliasEnabled := false
	aliasAsked := saved.ClaudeAliasAsked
	if name == "claude" {
		previousAlias = state.Alias(name)
		if !harness.IsBash(deps.Env.Shell) {
			_, _ = fmt.Fprintln(out, "crucible: aliases aren't set up for that shell yet; skipping")
		} else if alias {
			aliasEnabled = true
			aliasAsked = true
		} else if noAlias {
			aliasEnabled = false
			aliasAsked = true
		} else if previousAlias != nil {
			aliasEnabled = true
			aliasAsked = true
		} else {
			aliasEnabled = saved.ClaudeAlias
			if !saved.ClaudeAliasAsked {
				aliasEnabled = true
			}
			if !yes && deps.StdinIsTerminal {
				aliasPath, pathErr := harness.AliasPath(deps.Env)
				if pathErr != nil {
					_, _ = fmt.Fprintf(errOut, "crucible: %v\n", pathErr)
					return &ExitError{Code: 1}
				}
				aliasEnabled = pr.confirm(fmt.Sprintf(
					"Install the claude alias (alias claude='crucible run claude') in %s? [Y/n] ", aliasPath), aliasEnabled)
				aliasAsked = true
			}
		}
		if harness.IsBash(deps.Env.Shell) && aliasEnabled {
			aliasAsked = true
		}
	}

	previous := state.Target(name, path)
	changes, record, err := adapter.PlanAdd(harness.AddOptions{
		SettingsPath:  path,
		Previous:      previous,
		Answers:       answers,
		RemoveBaseURL: removeRoute,
		Now:           deps.now(),
	})
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	aliasPlan := aliasInstallPlan{}
	if name == "claude" && harness.IsBash(deps.Env.Shell) {
		aliasPlan, err = planAliasInstall(deps.Env, previousAlias, name, aliasEnabled, deps.now())
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
			return &ExitError{Code: 1}
		}
	}

	totalChanges := append(append([]setup.Change{}, changes...), aliasPlan.changes...)
	if len(totalChanges) == 0 {
		_, _ = fmt.Fprintf(out, "%s: hooks are already set up in %s; nothing to change\n", name, path)
		if !dryRun {
			if previous == nil {
				if saveErr := saveRecord(deps.Env, name, record); saveErr != nil {
					_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
					return &ExitError{Code: 1}
				}
			}
			if aliasPlan.record != nil && state.Alias(name) == nil {
				if saveErr := saveAliasRecord(deps.Env, name, aliasPlan.record); saveErr != nil {
					_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
					return &ExitError{Code: 1}
				}
			}
			if aliasPlan.remove {
				if saveErr := saveAliasNil(deps.Env, name); saveErr != nil {
					_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
					return &ExitError{Code: 1}
				}
			}
			if name == "claude" && harness.IsBash(deps.Env.Shell) {
				if saveErr := saveAliasAnswer(saved, aliasEnabled, aliasAsked); saveErr != nil {
					_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
					return &ExitError{Code: 1}
				}
			}
			if previous == nil || aliasPlan.record != nil || aliasPlan.remove {
				if savedState, loadErr := harness.LoadState(deps.Env); loadErr == nil {
					pruneBackups(out, errOut, deps.Env, savedState, deps.now())
				}
			}
		}
		return nil
	}

	if aliasPlan.install && aliasPlan.path != "" {
		_, _ = fmt.Fprintf(out, "Install the claude shell alias (alias claude='crucible run claude') in %s:\n", aliasPlan.path)
	}
	if aliasPlan.remove && aliasPlan.path != "" {
		_, _ = fmt.Fprintf(out, "Remove the claude shell alias from %s\n", aliasPlan.path)
	}
	printChanges(out, changes)
	if (aliasPlan.install || aliasPlan.remove) && len(aliasPlan.changes) > 0 {
		printChanges(out, aliasPlan.changes)
	}
	if aliasPlan.install && !harness.CrucibleOnPath() {
		_, _ = fmt.Fprintf(out, "! warning: crucible is not on PATH; the alias in %s will not work until %s is on PATH\n",
			aliasPlan.path, deps.Env.BinaryPath)
		if fix := harness.PathInstallCommand(deps.Env); fix != "" {
			_, _ = fmt.Fprintf(out, "  suggested fix: %s\n", fix)
		}
	}
	if record.Reformat {
		_, _ = fmt.Fprintln(out, "Note: the file will be reformatted (2-space indentation); remove restores it exactly.")
	}
	if dryRun {
		_, _ = fmt.Fprintln(out, "Dry run: no changes written.")
		return nil
	}
	if !yes {
		if !deps.StdinIsTerminal {
			_, _ = fmt.Fprintln(errOut, "crucible: refusing to change files without a terminal on stdin; use --yes")
			return &ExitError{Code: 1}
		}
		if !pr.confirm("Apply? [Y/n] ", true) {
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

	// Re-read the state under the lock so a concurrent run's target is not lost
	// when this one saves.
	state, err = harness.LoadState(deps.Env)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	var backups []string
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
		if target := record.Targets[path]; target != nil {
			if target.Route != nil && fileSHA(change.New) == target.Route.AfterSHA256 &&
				target.Route.BackupPath == "" {
				target.Route.BackupPath = backup
			} else if target.BackupPath == "" && change.Old != nil && target.BeforeSHA256 != "" {
				target.BackupPath = backup
			}
		}
		backups = append(backups, backup)
	}
	for _, change := range aliasPlan.changes {
		if mkErr := ensureParentDir(change); mkErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", mkErr)
			return &ExitError{Code: 1}
		}
		backup, applyErr := setup.Apply(change, deps.Env.BackupDir(), deps.now())
		if applyErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", applyErr)
			return &ExitError{Code: 1}
		}
		if aliasPlan.record != nil && aliasPlan.record.BackupPath == "" &&
			change.Old != nil && fileSHA(change.New) == aliasPlan.record.AfterSHA256 {
			aliasPlan.record.BackupPath = backup
		}
		if backup != "" {
			backups = append(backups, backup)
		}
	}

	state.PutRecord(name, record)
	if aliasPlan.record != nil {
		state.SetAlias(name, aliasPlan.record)
	} else if aliasPlan.remove {
		state.SetAlias(name, nil)
	}
	if saveErr := deps.saveState(deps.Env, state); saveErr != nil {
		// The settings file has already been written, so the hooks work but
		// crucible has no record of them. Say so plainly: a second add finds
		// the hooks already in place and saves the missing record.
		_, _ = fmt.Fprintf(errOut,
			"crucible: the hooks are installed in %s, but the record in %s was not saved: %v\n",
			path, deps.Env.StatePath(), saveErr)
		_, _ = fmt.Fprintf(errOut,
			"crucible: run \"crucible harness add %s\" again to record the installation.\n", name)
		return &ExitError{Code: 1}
	}

	if name == "claude" && harness.IsBash(deps.Env.Shell) {
		if saveErr := saveAliasAnswer(saved, aliasEnabled, aliasAsked); saveErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: could not save the alias answer: %v\n", saveErr)
			return &ExitError{Code: 1}
		}
	}
	_, _ = fmt.Fprintf(out, "%s: hooks installed in %s\n", name, path)
	if aliasPlan.install && aliasPlan.path != "" {
		_, _ = fmt.Fprintf(out, "  claude alias written to %s\n", aliasPlan.path)
	}
	for _, backup := range backups {
		if backup != "" {
			_, _ = fmt.Fprintf(out, "  backed up to %s\n", backup)
		}
	}
	pruneBackups(out, errOut, deps.Env, state, deps.now())
	return nil
}

// harnessRemove undoes one harness's integration.
func harnessRemove(out, errOut io.Writer, deps harnessDeps, name, file string, yes, dryRun bool) error {
	if err := validateHarnessEnv(errOut, deps.Env); err != nil {
		return err
	}
	adapter, err := lookupHarnessAdapter(errOut, deps.Env, name)
	if err != nil {
		return err
	}

	path, err := resolveSettingsPath(adapter, file)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	state, err := harness.LoadState(deps.Env)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	record := state.Harnesses[name]
	var target *harness.Target
	if record != nil {
		target = record.Targets[path]
	}
	aliasTarget := state.Alias(name)
	if target == nil && aliasTarget == nil {
		_, _ = fmt.Fprintf(out, "%s is not set up in %s; nothing to remove\n", name, path)
		return nil
	}

	var note string
	var settingsChanges []setup.Change
	settingsNotInstalled := false
	if target != nil {
		changes, planErr := adapter.PlanRemove(*record, harness.RemoveOptions{SettingsPath: path, Note: &note})
		if errors.Is(planErr, harness.ErrNotInstalled) {
			settingsNotInstalled = true
		} else if planErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", planErr)
			return &ExitError{Code: 1}
		} else {
			settingsChanges = changes
		}
	}

	var aliasChanges []setup.Change
	if aliasTarget != nil {
		aliasChanges, err = harness.PlanAliasRemove(deps.Env, aliasTarget)
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
			return &ExitError{Code: 1}
		}
	}

	if settingsNotInstalled && len(aliasChanges) == 0 {
		_, _ = fmt.Fprintf(out, "No crucible hooks found in %s; nothing to remove\n", path)
		if !dryRun {
			removeCreatedParent(target, path)
			if saveErr := deleteTarget(deps.Env, name, path); saveErr != nil {
				_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
				return &ExitError{Code: 1}
			}
			if aliasTarget != nil {
				if saveErr := saveAliasNil(deps.Env, name); saveErr != nil {
					_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
					return &ExitError{Code: 1}
				}
			}
			if savedState, loadErr := harness.LoadState(deps.Env); loadErr == nil {
				pruneBackups(out, errOut, deps.Env, savedState, deps.now())
			}
		}
		return nil
	}

	if target != nil {
		printChanges(out, settingsChanges)
	}
	if note != "" {
		_, _ = fmt.Fprintln(out, note)
	}
	if aliasTarget != nil {
		_, _ = fmt.Fprintf(out, "Remove the claude shell alias from %s\n", aliasTarget.Path)
		printChanges(out, aliasChanges)
	}
	if dryRun {
		_, _ = fmt.Fprintln(out, "Dry run: no changes written.")
		return nil
	}
	if !yes {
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
	state, err = harness.LoadState(deps.Env)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	for _, change := range settingsChanges {
		if mkErr := ensureParentDir(change); mkErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", mkErr)
			return &ExitError{Code: 1}
		}
		if _, applyErr := setup.Apply(change, deps.Env.BackupDir(), deps.now()); applyErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", applyErr)
			return &ExitError{Code: 1}
		}
	}
	for _, change := range aliasChanges {
		if mkErr := ensureParentDir(change); mkErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", mkErr)
			return &ExitError{Code: 1}
		}
		if _, applyErr := setup.Apply(change, deps.Env.BackupDir(), deps.now()); applyErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", applyErr)
			return &ExitError{Code: 1}
		}
	}
	removeCreatedParent(target, path)

	if target != nil {
		state.DeleteTarget(name, path)
	}
	if aliasTarget != nil {
		state.SetAlias(name, nil)
	}
	if saveErr := deps.saveState(deps.Env, state); saveErr != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
		return &ExitError{Code: 1}
	}
	pruneBackups(out, errOut, deps.Env, state, deps.now())
	if target != nil {
		_, _ = fmt.Fprintf(out, "%s: removed from %s\n", name, path)
	}
	if aliasTarget != nil {
		_, _ = fmt.Fprintf(out, "claude: removed the shell alias from %s\n", aliasTarget.Path)
	}
	return nil
}

// saveAliasNil clears one harness's alias record under the lock, removing the
// harness record too when no settings targets remain.
func saveAliasNil(env harness.Env, name string) error {
	lock, err := harness.Lock(env)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	state, err := harness.LoadState(env)
	if err != nil {
		return err
	}
	state.SetAlias(name, nil)
	return harness.SaveState(env, state)
}

// listEntry is one harness in `harness list`, human and JSON.
type listEntry struct {
	Name      string       `json:"name"`
	Installed bool         `json:"installed"`
	Location  string       `json:"location,omitempty"`
	Command   string       `json:"command,omitempty"`
	Targets   []listTarget `json:"targets"`
}

// listTarget is one recorded settings file in `harness list`.
type listTarget struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Detail  string `json:"detail,omitempty"`
	Command string `json:"command,omitempty"`
}

// listOutput is the single JSON object printed by `harness list --json`.
type listOutput struct {
	Harnesses []listEntry `json:"harnesses"`
}

// harnessList prints the known harnesses and the health of each recorded
// target.
func harnessList(out, errOut io.Writer, deps harnessDeps, asJSON bool) error {
	if err := validateHarnessEnv(errOut, deps.Env); err != nil {
		return err
	}
	state, err := harness.LoadState(deps.Env)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	entries := make([]listEntry, 0, len(harness.Known()))
	for _, adapter := range harness.All(deps.Env) {
		detection := adapter.Detect()
		entry := listEntry{
			Name:      adapter.Name(),
			Installed: detection.Installed,
			Location:  detection.Location,
			Targets:   make([]listTarget, 0),
		}
		if record := state.Harnesses[adapter.Name()]; record != nil {
			for _, target := range adapter.Check(*record) {
				entry.Targets = append(entry.Targets, listTarget{
					Path:    target.Path,
					Status:  target.Status.State.String(),
					Detail:  target.Status.Detail,
					Command: statusCommand(adapter, target.Path, target.Status.State),
				})
			}
		}
		if detection.Installed && len(entry.Targets) == 0 {
			entry.Command = addCommand(adapter, adapter.DefaultSettingsPath())
		}
		entries = append(entries, entry)
	}

	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(listOutput{Harnesses: entries})
	}

	for _, entry := range entries {
		if entry.Installed {
			_, _ = fmt.Fprintf(out, "%s  installed (%s)\n", entry.Name, entry.Location)
		} else {
			_, _ = fmt.Fprintf(out, "%s  not installed (install it first)\n", entry.Name)
		}
		if len(entry.Targets) == 0 {
			if entry.Installed {
				_, _ = fmt.Fprintf(out, "  not set up → %s\n", entry.Command)
			}
			continue
		}
		for _, target := range entry.Targets {
			line := fmt.Sprintf("  %s  %s", target.Path, target.Status)
			if target.Detail != "" && target.Status != harness.StateSetUp.String() {
				line += ": " + target.Detail
			}
			if target.Command != "" {
				line += " → " + target.Command
			}
			_, _ = fmt.Fprintln(out, line)
		}
	}
	return nil
}

// validateHarnessEnv refuses an empty or relative home directory, which would
// make crucible write into the current folder.
func validateHarnessEnv(errOut io.Writer, env harness.Env) error {
	if err := env.Validate(); err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}
	return nil
}

// lookupHarnessAdapter maps a name to an adapter, with the M7 names explained.
func lookupHarnessAdapter(errOut io.Writer, env harness.Env, name string) (harness.Adapter, error) {
	if name == "hermes" {
		_, _ = fmt.Fprintln(errOut, "crucible: hermes is not available yet (M7)")
		return nil, &ExitError{Code: 1}
	}
	adapter, ok := harness.Lookup(env, name)
	if !ok {
		_, _ = fmt.Fprintf(errOut, "crucible: unknown harness %q; known harnesses: %s\n",
			name, strings.Join(harness.Known(), ", "))
		return nil, &ExitError{Code: 1}
	}
	return adapter, nil
}

// resolveSettingsPath applies --file, or the adapter's default, and makes the
// result absolute so one record per target path stays stable.
func resolveSettingsPath(adapter harness.Adapter, file string) (string, error) {
	path := file
	if path == "" {
		path = adapter.DefaultSettingsPath()
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	return filepath.Clean(abs), nil
}

// statusCommand returns the command that fixes an unhealthy target, or "" for
// a healthy one.
func statusCommand(adapter harness.Adapter, path string, state harness.StateKind) string {
	switch state {
	case harness.StateSetUp:
		return ""
	case harness.StateDamaged:
		return fmt.Sprintf("fix the JSON in %s, then run %s", path, addCommand(adapter, path))
	default:
		return addCommand(adapter, path)
	}
}

// addCommand names the add command for a target.
func addCommand(adapter harness.Adapter, path string) string {
	cmd := "crucible harness add " + adapter.Name()
	if path != adapter.DefaultSettingsPath() {
		cmd += " --file " + quoteCommandArg(path)
	}
	return cmd
}

// quoteCommandArg quotes a path for display in a suggested command.
func quoteCommandArg(s string) string {
	if s == "" {
		return "''"
	}
	if strings.ContainsAny(s, " \t\n'\"\\$`") {
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return s
}

// printChanges prints every non-empty diff.
func printChanges(out io.Writer, changes []setup.Change) {
	for _, change := range changes {
		if diff := change.Diff(); diff != "" {
			_, _ = fmt.Fprint(out, diff)
		}
	}
}

// confirmApply asks the [Y/n] question. An empty answer means yes.
func confirmApply(in io.Reader, out io.Writer) bool {
	_, _ = fmt.Fprint(out, "Apply? [Y/n] ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	answer := strings.TrimSpace(line)
	return answer == "" || strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

// ensureParentDir creates a new file's parent folder. A new settings file may
// live under a folder that does not exist yet (for example ~/.claude).
func ensureParentDir(change setup.Change) error {
	if change.Old != nil || change.Delete {
		return nil
	}
	dir := filepath.Dir(change.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return nil
}

// saveRecord merges one record into the state under the lock.
func saveRecord(env harness.Env, name string, record harness.Record) error {
	lock, err := harness.Lock(env)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	state, err := harness.LoadState(env)
	if err != nil {
		return err
	}
	state.PutRecord(name, record)
	return harness.SaveState(env, state)
}

// deleteTarget drops one target from the state under the lock.
func deleteTarget(env harness.Env, name, path string) error {
	lock, err := harness.Lock(env)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	state, err := harness.LoadState(env)
	if err != nil {
		return err
	}
	state.DeleteTarget(name, path)
	return harness.SaveState(env, state)
}

// now returns the injected clock, or the current time.
func (d harnessDeps) now() time.Time {
	if d.Now == nil {
		return time.Now().UTC()
	}
	return d.Now()
}

// saveState uses the injected save function, or harness.SaveState.
func (d harnessDeps) saveState(env harness.Env, st *harness.State) error {
	if d.SaveState != nil {
		return d.SaveState(env, st)
	}
	return harness.SaveState(env, st)
}

// pruneBackups removes old backups no record points at. Pruning is best
// effort: the setup itself has already succeeded, so a failure is only
// reported.
func pruneBackups(out, errOut io.Writer, env harness.Env, st *harness.State, now time.Time) {
	removed, err := harness.PruneBackups(env, st, now)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: could not prune old backups: %v\n", err)
		return
	}
	if removed > 0 {
		_, _ = fmt.Fprintf(out, "  pruned %d old backup(s)\n", removed)
	}
}

// removeCreatedParent deletes the settings file's parent folder when crucible
// created it, the settings file is gone, and the folder is empty. Other
// folders and non-empty folders are left alone.
func removeCreatedParent(target *harness.Target, settingsPath string) {
	if target == nil || !target.CreatedParentDir {
		return
	}
	if _, err := os.Stat(settingsPath); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	// Best effort: the folder is only removed when empty, and a failure to
	// clean up must not fail the remove command.
	_ = os.Remove(filepath.Dir(settingsPath))
}
