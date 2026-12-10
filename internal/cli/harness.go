package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/setup"
)

// harnessDeps supplies every path and terminal fact the harness commands need,
// so tests can run them against temporary folders.
type harnessDeps struct {
	Env             harness.Env
	Stdin           io.Reader
	StdinIsTerminal bool
	Now             func() time.Time
}

// defaultHarnessDeps returns the real environment. It is called lazily, so
// building the command tree (including --help) never reads the user's home.
func defaultHarnessDeps() harnessDeps {
	return harnessDeps{
		Env:             harness.DefaultEnv(),
		Stdin:           os.Stdin,
		StdinIsTerminal: term.IsTerminal(int(os.Stdin.Fd())), // #nosec G115 -- file descriptors fit in int.
		Now:             func() time.Time { return time.Now().UTC() },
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
	cmd := &cobra.Command{
		Use:   "add <harness>",
		Short: "Install a harness's crucible integration",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return harnessAdd(out, errOut, deps(), args[0], file, yes, dryRun, generic)
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "settings file to edit (default: the harness's own)")
	cmd.Flags().BoolVar(&yes, "yes", false, "apply without asking")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the diff and exit without changing anything")
	cmd.Flags().BoolVar(&generic, "generic", false, "set up a harness with no adapter (not available yet)")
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

// harnessAdd installs one harness's integration.
func harnessAdd(out, errOut io.Writer, deps harnessDeps, name, file string, yes, dryRun, generic bool) error {
	if generic {
		_, _ = fmt.Fprintln(errOut, "crucible: generic harnesses are not available yet (M7)")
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

	previous := state.Target(name, path)
	changes, record, err := adapter.PlanAdd(harness.AddOptions{
		SettingsPath: path,
		Previous:     previous,
		Answers:      harness.Answers{Hooks: true},
		Now:          deps.now(),
	})
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	if len(changes) == 0 {
		_, _ = fmt.Fprintf(out, "%s: hooks are already set up in %s; nothing to change\n", name, path)
		if previous == nil && !dryRun {
			if saveErr := saveRecord(deps.Env, name, record); saveErr != nil {
				_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
				return &ExitError{Code: 1}
			}
		}
		return nil
	}

	printChanges(out, changes)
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
		if target := record.Targets[path]; target != nil && target.BackupPath == "" {
			target.BackupPath = backup
		}
		backups = append(backups, backup)
	}

	state.PutRecord(name, record)
	if saveErr := harness.SaveState(deps.Env, state); saveErr != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
		return &ExitError{Code: 1}
	}

	_, _ = fmt.Fprintf(out, "%s: hooks installed in %s\n", name, path)
	for _, backup := range backups {
		if backup != "" {
			_, _ = fmt.Fprintf(out, "  backed up to %s\n", backup)
		}
	}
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
	if record == nil || record.Targets[path] == nil {
		_, _ = fmt.Fprintf(out, "%s is not set up in %s; nothing to remove\n", name, path)
		return nil
	}

	var note string
	changes, err := adapter.PlanRemove(*record, harness.RemoveOptions{SettingsPath: path, Note: &note})
	if errors.Is(err, harness.ErrNotInstalled) {
		_, _ = fmt.Fprintf(out, "No crucible hooks found in %s; nothing to remove\n", path)
		if !dryRun {
			if saveErr := deleteTarget(deps.Env, name, path); saveErr != nil {
				_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
				return &ExitError{Code: 1}
			}
		}
		return nil
	}
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	printChanges(out, changes)
	if note != "" {
		_, _ = fmt.Fprintln(out, note)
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

	for _, change := range changes {
		if mkErr := ensureParentDir(change); mkErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", mkErr)
			return &ExitError{Code: 1}
		}
		if _, applyErr := setup.Apply(change, deps.Env.BackupDir(), deps.now()); applyErr != nil {
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", applyErr)
			return &ExitError{Code: 1}
		}
	}

	state.DeleteTarget(name, path)
	if saveErr := harness.SaveState(deps.Env, state); saveErr != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", saveErr)
		return &ExitError{Code: 1}
	}
	_, _ = fmt.Fprintf(out, "%s: removed from %s\n", name, path)
	return nil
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
