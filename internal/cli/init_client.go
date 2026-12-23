package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/hubsetup"
	"github.com/avislash/crucible/internal/setup"
	"github.com/avislash/crucible/internal/unit"
)

// initClientOptions are the flags of `crucible init client`.
type initClientOptions struct {
	Hub       string
	Gateway   string
	RelayPort int
	Yes       bool
	DryRun    bool
	Alias     bool
	NoAlias   bool
}

// initClientDeps supplies everything the command touches outside its own
// files: the terminal, the service manager, HTTP checks, pairing, the clock and
// the home folder. Tests replace them with fakes and temporary folders.
type initClientDeps struct {
	Env        harness.Env
	In         io.Reader
	Out        io.Writer
	ErrOut     io.Writer
	Now        func() time.Time
	Platform   unit.Platform
	Manager    unit.Manager
	Health     func(ctx context.Context, url string) error
	Pair       func(ctx context.Context, out io.Writer, hub string, force bool) (clientcfg.Config, error)
	RelayProbe func(ctx context.Context, relayBase, caCertPath string) error
	RelayTest  func(ctx context.Context, relayBase string) error
	// TokenCheck returns errTokenRevoked when the hub answers 401 to this
	// machine's token. Nil skips the check (tests that do not pair a token).
	TokenCheck       func(ctx context.Context, cfg clientcfg.Config) error
	StdinIsTerminal  bool
	StdoutIsTerminal bool
	// RawMode enters raw mode for the rerun checklist. Nil uses the terminal
	// behind In (and is a no-op for non-terminal readers).
	RawMode rawTerminal
}

// defaultInitClientDeps returns the real environment. It is called when the
// command runs, not when the command tree is built.
func defaultInitClientDeps(cmd *cobra.Command, errOut io.Writer) initClientDeps {
	platform := unit.PlatformFor(runtime.GOOS)
	return initClientDeps{
		Env:        harness.DefaultEnv(),
		In:         cmd.InOrStdin(),
		Out:        cmd.OutOrStdout(),
		ErrOut:     errOut,
		Now:        func() time.Time { return time.Now().UTC() },
		Platform:   platform,
		Manager:    unit.NewManager(platform, errOut),
		Health:     func(ctx context.Context, url string) error { return hubsetup.HTTPHealth{}.Check(ctx, url) },
		Pair:       defaultInitClientPair,
		RelayProbe: defaultRelayProbe,
		TokenCheck: func(ctx context.Context, cfg clientcfg.Config) error {
			return checkMachineToken(ctx, nil, cfg)
		},
		StdinIsTerminal:  term.IsTerminal(int(os.Stdin.Fd())),  // #nosec G115 -- file descriptors fit in int.
		StdoutIsTerminal: term.IsTerminal(int(os.Stdout.Fd())), // #nosec G115 -- file descriptors fit in int.
	}
}

// newInitClientCommand returns the `crucible init client` command.
func newInitClientCommand(errOut io.Writer) *cobra.Command {
	return buildInitClientCommand(func(cmd *cobra.Command) initClientDeps {
		return defaultInitClientDeps(cmd, errOut)
	})
}

// buildInitClientCommand builds the command with an injectable dependency
// supplier. Tests call it directly with fakes.
func buildInitClientCommand(deps func(*cobra.Command) initClientDeps) *cobra.Command {
	var opts initClientOptions
	cmd := &cobra.Command{
		Use:           "client",
		Short:         "Set up this machine as a work machine",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runInitClient(cmd.Context(), deps(cmd), opts)
		},
	}
	cmd.Flags().StringVar(&opts.Hub, "hub", "", "hub address, for example http://localhost:8800 (or set CRUCIBLE_HUB)")
	cmd.Flags().StringVar(&opts.Gateway, "gw", "", "hub gateway base (default: the hub host on port 8801)")
	cmd.Flags().IntVar(&opts.RelayPort, "relay-port", 0, "loopback port for the local relay (default: 8803)")
	cmd.Flags().BoolVar(&opts.Yes, "yes", false, "use the saved answers and apply changes without asking")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "print the preview and exit without changing anything")
	cmd.Flags().BoolVar(&opts.Alias, "alias", false, "install the claude shell alias and record the choice")
	cmd.Flags().BoolVar(&opts.NoAlias, "no-alias", false, "remove the claude shell alias and record the choice")
	return cmd
}

// initClientRun holds the settings decided for one init-client run and passed
// to the shared planning and apply step.
type initClientRun struct {
	hub              string
	gateway          string
	relayPort        int
	harnessAnswer    bool
	claudeSelected   bool
	hooks            bool
	routing          bool
	aliasChoice      bool
	aliasAsked       bool
	service          bool
	terminal         bool
	terminalExplicit bool
	pair             bool
	forcePair        bool
	allowNonTTY      bool
	state            *harness.State
	detection        harness.Detection
	harnessSetUp     bool
	serviceRunning   bool
}

// runInitClient walks through the M3 client setup. A rerun with a terminal
// shows the saved setup as a checklist; a first run (or --yes) keeps the
// original question walkthrough.
func runInitClient(ctx context.Context, deps initClientDeps, opts initClientOptions) error {
	if err := deps.Env.Validate(); err != nil {
		return err
	}
	if opts.Alias && opts.NoAlias {
		return errors.New("--alias and --no-alias cannot be used together")
	}
	p := newPrompter(deps.In, deps.Out)

	cfg, cfgErr := clientcfg.Load()
	if cfgErr != nil && !errors.Is(cfgErr, clientcfg.ErrNotConfigured) {
		return cfgErr
	}
	configured := cfgErr == nil

	answers, ansErr := clientcfg.LoadAnswers()
	answersExisted := ansErr == nil
	if ansErr != nil && !errors.Is(ansErr, clientcfg.ErrNotConfigured) {
		return ansErr
	}
	if ansErr != nil {
		answers = clientcfg.DefaultAnswers()
	}
	if answersExisted && !opts.Yes {
		return runInitClientRerun(ctx, deps, opts, p, cfg, cfgErr, answers)
	}
	return runInitClientStandard(ctx, deps, opts, p, cfg, cfgErr, configured, answers, answersExisted)
}

// runInitClientStandard is the original walkthrough used for a first run and
// for --yes reruns. --yes keeps every saved answer and asks nothing.
func runInitClientStandard(ctx context.Context, deps initClientDeps, opts initClientOptions, p *prompter, cfg clientcfg.Config, cfgErr error, configured bool, answers clientcfg.Answers, answersExisted bool) error {
	// 1/5 Find the hub. A configured rerun keeps the saved hub without asking;
	// --hub or CRUCIBLE_HUB changes it explicitly.
	hub := firstNonEmpty(opts.Hub, os.Getenv("CRUCIBLE_HUB"), answers.Hub, cfg.Hub)
	if hub == "" {
		hub = "http://localhost:8800"
	}
	_, _ = fmt.Fprintln(deps.Out, "  1/5  Find the hub")
	var err error
	if configured && !opts.Yes {
		_, _ = fmt.Fprintf(deps.Out, "       ✓ %s\n", hub)
	} else if !opts.Yes {
		hub, err = p.ask("       Hub address", hub)
		if err != nil {
			return err
		}
	}
	hub, err = clientcfg.NormalizeHub(hub)
	if err != nil {
		return err
	}
	if err := deps.Health(ctx, strings.TrimRight(hub, "/")+"/healthz"); err != nil {
		return fmt.Errorf("the hub at %s did not answer /healthz: %w", hub, err)
	}
	_, _ = fmt.Fprintf(deps.Out, "       ✓ crucible hub reachable at %s\n", hub)

	// Gateway and relay port are settings, not questions: they derive from the
	// hub and can be overridden for a non-default deployment.
	gateway := firstNonEmpty(opts.Gateway, answers.Gateway, cfg.Gateway)
	if gateway == "" {
		gateway = deriveGateway(hub)
	}
	gateway, err = clientcfg.NormalizeGateway(gateway)
	if err != nil {
		return err
	}
	relayPort := opts.RelayPort
	if relayPort == 0 {
		relayPort = answers.RelayPort
	}
	if relayPort == 0 {
		relayPort = cfg.RelayPort
	}
	if relayPort == 0 {
		relayPort = clientcfg.DefaultRelayPort
	}
	if relayPort < 1 || relayPort > 65535 {
		return fmt.Errorf("relay port %d is outside 1-65535", relayPort)
	}

	// 2/5 Pair this machine. Pairing runs only after the final confirmation, so
	// declining leaves this machine exactly as it was. When the hub rejects the
	// stored token, say so plainly and offer only a forced re-pair.
	_, _ = fmt.Fprintln(deps.Out, "  2/5  Pair this machine")
	paired := cfgErr == nil && cfg.Hub == hub && cfg.Name != "" && cfg.TokenStore != ""
	needPair := !paired
	forcePair := false
	if paired {
		checkToken := deps.TokenCheck
		if checkToken == nil {
			checkToken = func(ctx context.Context, cfg clientcfg.Config) error {
				return checkMachineToken(ctx, nil, cfg)
			}
		}
		if checkErr := checkToken(ctx, cfg); errors.Is(checkErr, errTokenRevoked) {
			_, _ = fmt.Fprintf(deps.Out, "       ! %s\n", clientcfg.RevokedTokenMessage)
			if opts.DryRun {
				_, _ = fmt.Fprintln(deps.Out, "       would run: crucible pair --force")
				return nil
			}
			wantPair := opts.Yes
			if !opts.Yes {
				wantPair = p.confirm("       Pair again? [y/N] ", false)
			}
			if !wantPair {
				_, _ = fmt.Fprintln(deps.Out, "Aborted; nothing changed.")
				return nil
			}
			if _, pairErr := deps.Pair(ctx, deps.Out, hub, true); pairErr != nil {
				return pairErr
			}
			_, _ = fmt.Fprintln(deps.Out, "Done.")
			return nil
		}
	}
	if paired {
		_, _ = fmt.Fprintf(deps.Out, "       ✓ paired as %q\n", cfg.Name)
	} else if opts.DryRun {
		_, _ = fmt.Fprintln(deps.Out, "       would pair this machine")
	} else {
		_, _ = fmt.Fprintln(deps.Out, "       pairing will run after you confirm")
	}

	// Load the harness state early so rerun wording and the alias offer can be
	// planned before the preview.
	state, err := harness.LoadState(deps.Env)
	if err != nil {
		return err
	}

	// 3/5 Harnesses found.
	_, _ = fmt.Fprintln(deps.Out, "  3/5  Harnesses found")
	adapter := harness.NewClaude(deps.Env)
	detection := adapter.Detect()
	harnessAnswer := answers.ClaudeHarness
	harnessSetUp := detection.Installed &&
		(state.Harnesses["claude"] != nil || (answersExisted && answers.ClaudeHarness))
	if detection.Installed {
		mark := "[ ]"
		if harnessAnswer {
			mark = "[x]"
		}
		_, _ = fmt.Fprintf(deps.Out, "       %s Claude Code (%s)\n", mark, detection.Location)
		if !opts.Yes {
			question := "       Set up Claude Code? [Y/n] "
			if harnessSetUp {
				question = "       Keep Claude Code set up? [Y/n] "
			}
			harnessAnswer = p.confirm(question, harnessAnswer)
		}
	} else {
		_, _ = fmt.Fprintln(deps.Out, "       Claude Code not found (~/.claude); skipping")
	}

	// 4/5 Claude Code and 5/5 Service.
	claudeSelected := harnessAnswer && detection.Installed
	// Hooks are part of selecting Claude Code; the routing sub-step is the
	// only choice here.
	hooks := claudeSelected
	routing := claudeSelected && answers.ClaudeRouting
	service := answers.Service
	platform := deps.Platform
	configHome := configHomeFor(deps.Env)

	serviceRunning := false
	if unit.Supported(platform) {
		if units, unitErr := unit.Units(platform, configHome, deps.Env.Home); unitErr == nil {
			active, activeErr := deps.Manager.IsActive(ctx, units[len(units)-1])
			serviceRunning = activeErr == nil && active
		}
	}

	if claudeSelected {
		_, _ = fmt.Fprintln(deps.Out, "  4/5  Claude Code")
		_, _ = fmt.Fprintln(deps.Out, "       a. Hooks → add crucible hook  ✓")
		if routing {
			_, _ = fmt.Fprintln(deps.Out, "       b. Model traffic through the hub (local relay)  ✓")
		} else {
			_, _ = fmt.Fprintln(deps.Out, "       b. Model traffic through the hub (local relay)")
		}
		if !opts.Yes && !harnessSetUp {
			routing = p.confirm("       Route model traffic through the hub? [Y/n] ", routing)
		}
	} else {
		_, _ = fmt.Fprintln(deps.Out, "  4/5  Claude Code (skipped)")
	}

	// Shell alias choice. A recorded answer is kept without asking; an old
	// answers.json with no recorded decision is asked once on a rerun. The
	// explicit flags change the choice deliberately.
	aliasChoice := false
	aliasAsked := answers.ClaudeAliasAsked
	if claudeSelected {
		aliasChoice = answers.ClaudeAlias
		previousAlias := state.Alias("claude")
		if !harness.IsBash(deps.Env.Shell) {
			_, _ = fmt.Fprintln(deps.Out, "       ! aliases aren't set up for that shell yet; skipping")
		} else if opts.Alias || opts.NoAlias {
			aliasChoice = opts.Alias
			aliasAsked = true
		} else if previousAlias != nil {
			aliasChoice = true
			aliasAsked = true
			_, _ = fmt.Fprintf(deps.Out, "       ✓ claude alias in %s\n", previousAlias.Path)
		} else if !aliasAsked && !opts.Yes {
			aliasPath, pathErr := harness.AliasPath(deps.Env)
			if pathErr != nil {
				return pathErr
			}
			aliasChoice = p.confirm(fmt.Sprintf(
				"       Install the claude alias (alias claude='crucible run claude') in %s? [Y/n] ", aliasPath),
				true)
			aliasAsked = true
		}
	}

	_, _ = fmt.Fprintln(deps.Out, "  5/5  Service")
	if serviceRunning {
		_, _ = fmt.Fprintln(deps.Out, "       ✓ crucible service is running")
	}
	serviceInstalled := false
	if unit.Supported(platform) {
		if files, filesErr := unit.Files(platform, deps.Env.BinaryPath, relayPort, configHome, deps.Env.Home); filesErr == nil {
			serviceInstalled = true
			for _, file := range files {
				if _, exists, readErr := readOptional(file.Path); readErr != nil || !exists {
					serviceInstalled = false
					break
				}
			}
		}
	}
	serviceSetUp := serviceInstalled || (answersExisted && answers.Service)
	if !opts.Yes {
		question := "       Install the crucible service (starts at login)? [Y/n] "
		if serviceSetUp {
			question = "       Keep the crucible service installed? [Y/n] "
		}
		service = p.confirm(question, service)
	}

	// Browser terminal access is opt-out: a missing key and a new install
	// default to on.
	terminal := cfg.TerminalEnabled()
	if opts.Yes {
		mark := "[ ]"
		if terminal {
			mark = "[x]"
		}
		_, _ = fmt.Fprintf(deps.Out, "       %s Browser terminal access from the hub\n", mark)
	} else {
		terminal = p.confirm(confirmQuestion("       Allow browser terminal access from the hub? ", terminal), terminal)
	}

	run := initClientRun{
		hub:              hub,
		gateway:          gateway,
		relayPort:        relayPort,
		harnessAnswer:    harnessAnswer,
		claudeSelected:   claudeSelected,
		hooks:            hooks,
		routing:          routing,
		aliasChoice:      aliasChoice,
		aliasAsked:       aliasAsked,
		service:          service,
		terminal:         terminal,
		terminalExplicit: !answersExisted,
		pair:             needPair,
		forcePair:        forcePair,
		state:            state,
		detection:        detection,
		harnessSetUp:     harnessSetUp,
		serviceRunning:   serviceRunning,
	}
	return applyInitClientRun(ctx, deps, opts, p, cfg, answersExisted, answers, run)
}

// applyInitClientRun plans the file changes for a run, shows the preview, asks
// for confirmation (unless --yes or --dry-run) and applies everything.
func applyInitClientRun(ctx context.Context, deps initClientDeps, opts initClientOptions, p *prompter, cfg clientcfg.Config, answersExisted bool, answers clientcfg.Answers, run initClientRun) error {
	hub := run.hub
	gateway := run.gateway
	relayPort := run.relayPort
	harnessAnswer := run.harnessAnswer
	claudeSelected := run.claudeSelected
	hooks := run.hooks
	routing := run.routing
	aliasChoice := run.aliasChoice
	aliasAsked := run.aliasAsked
	service := run.service
	terminal := run.terminal
	terminalExplicit := run.terminalExplicit
	desiredTerminal := desiredTerminalSetting(cfg, terminal, terminalExplicit)
	platform := deps.Platform
	configHome := configHomeFor(deps.Env)
	serviceRunning := run.serviceRunning
	state := run.state
	detection := run.detection
	adapter := harness.NewClaude(deps.Env)

	if routing && !service && unit.Supported(platform) {
		_, _ = fmt.Fprintln(deps.Out, "       ! the relay needs the crucible service for Claude Code routing; the service stays on.")
		service = true
	}
	if routing && !unit.Supported(platform) {
		_, _ = fmt.Fprintf(deps.Out, "       ! the local relay is not available on %s; Claude Code will call Anthropic directly\n", platform)
		routing = false
	}
	if service && !unit.Supported(platform) {
		_, _ = fmt.Fprintf(deps.Out, "       ! the managed service is not available on %s\n", platform)
		service = false
	}
	serviceRemoved := answersExisted && answers.Service && !service && unit.Supported(platform)

	relayBase := fmt.Sprintf("http://127.0.0.1:%d", relayPort)
	proxyURL := relayBase
	caPath := caCertPathFor(deps.Env)
	serviceNeedsStart := service && !serviceRunning

	// Plan the service unit files. Turning the service off removes the unit
	// files it installed; the settings file records the choice.
	var unitChanges []setup.Change
	var units []unit.Unit
	var err error
	if service {
		unitChanges, units, err = planUnitChanges(platform, deps.Env.BinaryPath, relayPort, configHome, deps.Env.Home)
		if err != nil {
			return err
		}
	} else if serviceRemoved {
		unitChanges, err = planUnitRemoval(platform, configHome, deps.Env.Home)
		if err != nil {
			return err
		}
	}

	// Plan the Claude Code settings for the preview.
	settingsPath := adapter.DefaultSettingsPath()
	planned, err := planClaude(adapter, state, claudeSelected, harnessAnswer,
		detection.Installed, hooks, routing, proxyURL, caPath, settingsPath, deps.now())
	if err != nil {
		return err
	}
	claudeChanges := planned.changes
	removeClaude := planned.remove
	routingRemoved := claudeSelected && !routing && planned.previous != nil && planned.previous.Route != nil
	var claudeRecord harness.Record
	var claudeTarget *harness.Target
	var previousClaude *harness.Target

	oldAliasTarget := state.Alias("claude")
	aliasPlan, err := planInitAlias(deps.Env, state, claudeSelected, aliasChoice, deps.now())
	if err != nil {
		return err
	}
	aliasChanges := aliasPlan.changes

	// Plan client.json and answers.json.
	answers.Hub = hub
	answers.Gateway = gateway
	answers.RelayPort = relayPort
	answers.ClaudeHarness = harnessAnswer
	answers.ClaudeHooks = hooks
	answers.ClaudeRouting = routing
	if claudeSelected && harness.IsBash(deps.Env.Shell) {
		answers.ClaudeAlias = aliasChoice
		if aliasChoice || aliasAsked {
			answers.ClaudeAliasAsked = true
		}
	} else if !claudeSelected {
		answers.ClaudeAlias = false
	}
	answers.Service = service

	desiredCfg := cfg
	desiredCfg.Hub = hub
	desiredCfg.Gateway = gateway
	desiredCfg.RelayPort = relayPort
	desiredCfg.Terminal = desiredTerminal

	cfgBytes, err := clientcfg.MarshalConfig(desiredCfg)
	if err != nil {
		return err
	}
	answersBytes, err := clientcfg.MarshalAnswers(answers)
	if err != nil {
		return err
	}
	cfgPath, err := clientcfg.ConfigPath()
	if err != nil {
		return err
	}
	answersPath, err := clientcfg.AnswersPath()
	if err != nil {
		return err
	}
	existingCfg, cfgExists, err := readOptional(cfgPath)
	if err != nil {
		return err
	}
	existingAnswers, answersExists, err := readOptional(answersPath)
	if err != nil {
		return err
	}
	cfgChanged := !bytes.Equal(existingCfg, cfgBytes)

	var fileChanges []setup.Change
	if cfgChanged {
		fileChanges = append(fileChanges, setup.Change{
			Path: cfgPath, Old: oldBytes(existingCfg, cfgExists), New: cfgBytes, Mode: 0o600,
		})
	}
	if !bytes.Equal(existingAnswers, answersBytes) {
		fileChanges = append(fileChanges, setup.Change{
			Path: answersPath, Old: oldBytes(existingAnswers, answersExists), New: answersBytes, Mode: 0o600,
		})
	}

	allChanges := append(append([]setup.Change{}, unitChanges...), fileChanges...)
	allChanges = append(allChanges, claudeChanges...)
	allChanges = append(allChanges, aliasChanges...)

	if len(allChanges) == 0 && !serviceNeedsStart && !removeClaude && !run.pair && !aliasPlan.remove && !serviceRemoved && !routingRemoved {
		_, _ = fmt.Fprintln(deps.Out, "✓ Nothing changed.")
		return nil
	}

	if routing {
		_, _ = fmt.Fprintln(deps.Out, "Note: the service unit is installed and started before Claude Code is pointed at the relay.")
	}
	hasPreview := len(allChanges) > 0 || serviceNeedsStart || run.pair || removeClaude || aliasPlan.remove || serviceRemoved || routingRemoved
	if hasPreview {
		_, _ = fmt.Fprintln(deps.Out, "The following changes will be made:")
		if removeClaude {
			_, _ = fmt.Fprintf(deps.Out, "  Remove crucible's hooks and model routing from Claude Code (%s)\n", settingsPath)
		} else if routingRemoved {
			_, _ = fmt.Fprintf(deps.Out, "  Remove crucible's model routing from Claude Code (%s)\n", settingsPath)
		}
		if aliasPlan.remove && oldAliasTarget != nil {
			_, _ = fmt.Fprintf(deps.Out, "  Remove the claude shell alias from %s\n", oldAliasTarget.Path)
		} else if len(aliasChanges) > 0 && claudeSelected && aliasPlan.path != "" {
			_, _ = fmt.Fprintf(deps.Out, "  Install the claude shell alias (alias claude='crucible run claude') in %s\n", aliasPlan.path)
		}
		if serviceRemoved {
			_, _ = fmt.Fprintln(deps.Out, "  Remove the crucible service")
		}
		if claudeSelected && harness.IsBash(deps.Env.Shell) && aliasChoice && !harness.CrucibleOnPath() {
			_, _ = fmt.Fprintf(deps.Out, "  ! warning: crucible is not on PATH; the alias in %s will not work until %s is on PATH\n",
				aliasPlan.path, deps.Env.BinaryPath)
			if fix := harness.PathInstallCommand(deps.Env); fix != "" {
				_, _ = fmt.Fprintf(deps.Out, "  ! suggested fix: %s\n", fix)
			}
		}
		printChanges(deps.Out, allChanges)
		if serviceNeedsStart {
			_, _ = fmt.Fprintln(deps.Out, "Start the crucible service.")
		}
		if run.pair {
			_, _ = fmt.Fprintln(deps.Out, "Pair this machine with the hub.")
		}
	}
	if opts.DryRun {
		_, _ = fmt.Fprintln(deps.Out, "Dry run: no changes written.")
		return nil
	}
	if !opts.Yes {
		if !deps.StdinIsTerminal && !run.allowNonTTY {
			return errors.New("refusing to change files without a terminal on stdin; use --yes")
		}
		if !p.confirm("Apply? [Y/n] ", true) {
			_, _ = fmt.Fprintln(deps.Out, "Aborted; nothing changed.")
			return nil
		}
	}

	now := deps.now()

	// Pair only after the final confirmation. Declining above therefore
	// changes nothing.
	if run.pair {
		pairedCfg, pairErr := deps.Pair(ctx, deps.Out, hub, run.forcePair)
		if pairErr != nil {
			return pairErr
		}
		if pairedCfg.Hub == "" {
			pairedCfg.Hub = hub
		}
		cfg = pairedCfg
		paired := cfg.Name != "" && cfg.TokenStore != ""
		if !paired {
			_, _ = fmt.Fprintln(deps.Out, "       ! pairing did not complete; the service will not forward events")
		}

		// Pairing may have written client.json; recompute its desired bytes
		// and whether it changed against the current file.
		desiredCfg = cfg
		desiredCfg.Hub = hub
		desiredCfg.Gateway = gateway
		desiredCfg.RelayPort = relayPort
		desiredCfg.Terminal = desiredTerminal
		cfgBytes, err = clientcfg.MarshalConfig(desiredCfg)
		if err != nil {
			return err
		}
		existingCfg, cfgExists, err = readOptional(cfgPath)
		if err != nil {
			return err
		}
		cfgChanged = !bytes.Equal(existingCfg, cfgBytes)
	}

	// Hold the harness lock while re-planning and applying the Claude Code
	// changes, like route and harness add, so a concurrent setup cannot race.
	lock, err := harness.Lock(deps.Env)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	state, err = harness.LoadState(deps.Env)
	if err != nil {
		return err
	}
	planned, err = planClaude(adapter, state, claudeSelected, harnessAnswer,
		detection.Installed, hooks, routing, proxyURL, caPath, settingsPath, now)
	if err != nil {
		return err
	}
	claudeChanges = planned.changes
	claudeRecord = planned.record
	claudeTarget = planned.target
	previousClaude = planned.previous
	removeClaude = planned.remove

	previousAliasTarget := state.Alias("claude")
	aliasPlan, err = planInitAlias(deps.Env, state, claudeSelected, aliasChoice, now)
	if err != nil {
		return err
	}
	aliasChanges = aliasPlan.changes

	// The unit must exist and be running before routing is enabled.
	if len(unitChanges) > 0 {
		for _, change := range unitChanges {
			if mkErr := ensureParentDir(change); mkErr != nil {
				return mkErr
			}
			if _, applyErr := setup.Apply(change, deps.Env.BackupDir(), now); applyErr != nil {
				return applyErr
			}
		}
	}

	// Write client.json before starting the service: the service reads the
	// relay settings from it.
	if cfgChanged {
		change := setup.Change{
			Path: cfgPath, Old: oldBytes(existingCfg, cfgExists), New: cfgBytes, Mode: 0o600,
		}
		if mkErr := ensureParentDir(change); mkErr != nil {
			return mkErr
		}
		if _, applyErr := setup.Apply(change, deps.Env.BackupDir(), now); applyErr != nil {
			return applyErr
		}
	}

	routeIndex := -1
	if claudeTarget != nil && claudeTarget.Route != nil && len(claudeChanges) > 0 {
		last := claudeChanges[len(claudeChanges)-1]
		if fileSHA(last.New) == claudeTarget.Route.AfterSHA256 {
			routeIndex = len(claudeChanges) - 1
		}
	}

	// Install and start the service whenever it is chosen, not only when
	// routing is on.
	serviceOK := true
	if service {
		if err := deps.Manager.Reload(ctx); err != nil {
			serviceOK = false
			_, _ = fmt.Fprintf(deps.ErrOut, "crucible: could not reload the service manager: %v\n", err)
		}
		if serviceOK {
			if err := deps.Manager.EnableAndStart(ctx, units); err != nil {
				serviceOK = false
				_, _ = fmt.Fprintf(deps.ErrOut, "crucible: could not start the service: %v\n", err)
			}
		}
		// An already-running service does not re-read client.json or a changed
		// unit by itself, so restart it when either changed.
		if serviceOK && serviceRunning && (cfgChanged || len(unitChanges) > 0) {
			socketChanged := false
			if len(units) > 1 {
				for _, change := range unitChanges {
					if change.Path == units[0].Path {
						socketChanged = true
						break
					}
				}
			}
			if socketChanged {
				if err := deps.Manager.Restart(ctx, units[0]); err != nil {
					serviceOK = false
					_, _ = fmt.Fprintf(deps.ErrOut, "crucible: could not restart the relay socket: %v\n", err)
				}
			}
			if serviceOK {
				if err := deps.Manager.Restart(ctx, units[len(units)-1]); err != nil {
					serviceOK = false
					_, _ = fmt.Fprintf(deps.ErrOut, "crucible: could not restart the service: %v\n", err)
				}
			}
		}
	}

	// Routing is enabled only after the shared gate passes: the unit is
	// installed, the service or its socket is active and the relay answers.
	routingOK := routing
	if routingOK {
		if !serviceOK {
			routingOK = false
		} else if gateErr := checkRelayGate(ctx, relayGateDeps{
			Env:        deps.Env,
			Platform:   deps.Platform,
			Manager:    deps.Manager,
			RelayProbe: deps.RelayProbe,
			RelayTest:  deps.RelayTest,
		}, relayPort); gateErr != nil {
			routingOK = false
			_, _ = fmt.Fprintf(deps.ErrOut, "crucible: routing not enabled: %v\n", gateErr)
		}
	}

	// If routing was planned but gating failed, keep the relay configured but
	// save the answer as off so a later run does not claim it is on. If the
	// setting was already present, leave the saved answer alone: this run did
	// not turn it on.
	if routing && !routingOK && routeIndex >= 0 {
		answers.ClaudeRouting = false
		_, _ = fmt.Fprintln(deps.Out, "Claude Code will call Anthropic directly.")
	}
	answersBytes, err = clientcfg.MarshalAnswers(answers)
	if err != nil {
		return err
	}

	// client.json was written before the service started. Recompute only
	// answers.json after gating.
	fileChanges = nil
	if !bytes.Equal(existingAnswers, answersBytes) {
		fileChanges = append(fileChanges, setup.Change{
			Path: answersPath, Old: oldBytes(existingAnswers, answersExists), New: answersBytes, Mode: 0o600,
		})
	}
	for _, change := range fileChanges {
		if mkErr := ensureParentDir(change); mkErr != nil {
			return mkErr
		}
		if _, applyErr := setup.Apply(change, deps.Env.BackupDir(), now); applyErr != nil {
			return applyErr
		}
	}

	// Apply the Claude Code settings. Hooks always apply when selected; the
	// base URL applies only when routing passed the gate.
	if claudeSelected {
		for i, change := range claudeChanges {
			if i == routeIndex && !routingOK {
				continue
			}
			if mkErr := ensureParentDir(change); mkErr != nil {
				return mkErr
			}
			backup, applyErr := setup.Apply(change, deps.Env.BackupDir(), now)
			if applyErr != nil {
				return applyErr
			}
			if claudeTarget != nil {
				if i == routeIndex && claudeTarget.Route != nil && claudeTarget.Route.BackupPath == "" {
					claudeTarget.Route.BackupPath = backup
				} else if claudeTarget.BackupPath == "" && change.Old != nil && claudeTarget.BeforeSHA256 != "" {
					claudeTarget.BackupPath = backup
				}
			}
		}
	} else if removeClaude {
		for _, change := range claudeChanges {
			if mkErr := ensureParentDir(change); mkErr != nil {
				return mkErr
			}
			if _, applyErr := setup.Apply(change, deps.Env.BackupDir(), now); applyErr != nil {
				return applyErr
			}
		}
	}

	// Apply the shell alias changes and capture the backup path for removal.
	for _, change := range aliasChanges {
		if mkErr := ensureParentDir(change); mkErr != nil {
			return mkErr
		}
		backup, applyErr := setup.Apply(change, deps.Env.BackupDir(), now)
		if applyErr != nil {
			return applyErr
		}
		if aliasPlan.record != nil && aliasPlan.record.BackupPath == "" &&
			change.Old != nil && fileSHA(change.New) == aliasPlan.record.AfterSHA256 {
			aliasPlan.record.BackupPath = backup
		}
	}

	stateChanged := false
	if claudeSelected {
		if claudeTarget != nil {
			newAnswers := harness.Answers{Hooks: hooks}
			if routingOK {
				newAnswers.RouteMode = harness.ProxyRouteMode
				newAnswers.ProxyURL = proxyURL
				newAnswers.CAPath = caPath
			}
			if routeIndex >= 0 && !routingOK {
				// Route was planned but did not pass the gate: record the
				// hooks-only state so remove does not claim to undo a setting
				// that was never written.
				if data, readErr := os.ReadFile(settingsPath); readErr == nil { // #nosec G304 -- configured settings path.
					claudeTarget.AfterSHA256 = fileSHA(data)
				}
				claudeTarget.Route = nil
			}
			routeChanged := previousClaude != nil &&
				((previousClaude.Route == nil) != (claudeTarget.Route == nil) ||
					(previousClaude.Route != nil && claudeTarget.Route != nil &&
						!harness.RouteEqual(previousClaude.Route, claudeTarget.Route)))
			stateChanged = len(claudeChanges) > 0 || previousClaude == nil ||
				previousClaude.Answers != newAnswers || routeChanged
			claudeTarget.Answers = newAnswers
			claudeTarget.At = now
			if stateChanged {
				state.PutRecord("claude", claudeRecord)
			}
		}
		if aliasPlan.record != nil {
			previousAlias := state.Alias("claude")
			aliasChanged := previousAlias == nil || *previousAlias != *aliasPlan.record
			state.SetAlias("claude", aliasPlan.record)
			if aliasChanged {
				stateChanged = true
			}
		} else if aliasPlan.remove && state.Alias("claude") != nil {
			state.SetAlias("claude", nil)
			stateChanged = true
		}
		if stateChanged {
			if saveErr := harness.SaveState(deps.Env, state); saveErr != nil {
				return saveErr
			}
		}
	}
	if removeClaude {
		state.DeleteTarget("claude", settingsPath)
		if previousAliasTarget != nil {
			state.SetAlias("claude", nil)
		}
		if saveErr := harness.SaveState(deps.Env, state); saveErr != nil {
			return saveErr
		}
	}
	if !claudeSelected && !removeClaude && previousAliasTarget != nil {
		state.SetAlias("claude", nil)
		if saveErr := harness.SaveState(deps.Env, state); saveErr != nil {
			return saveErr
		}
	}

	routeRemoved := claudeSelected && !routing && previousClaude != nil && previousClaude.Route != nil
	_, _ = fmt.Fprintln(deps.Out, "Done.")
	switch {
	case routingOK:
		_, _ = fmt.Fprintf(deps.Out, "Claude Code model traffic goes through the local proxy at %s.\n", proxyURL)
		_, _ = fmt.Fprintln(deps.Out, "Changes apply to new Claude Code sessions only; restart running sessions to pick them up.")
	case claudeSelected && routing && routeIndex < 0:
		// Routing was already in the file and this run did not rewrite it.
		_, _ = fmt.Fprintln(deps.Out, "Claude Code still points at the relay, but the service or relay check failed; run crucible doctor.")
	case claudeSelected && routing:
		_, _ = fmt.Fprintln(deps.Out, "Claude Code model traffic goes directly to Anthropic.")
	case claudeSelected && routeRemoved:
		_, _ = fmt.Fprintln(deps.Out, "Claude Code model traffic goes directly to Anthropic.")
	case claudeSelected:
		_, _ = fmt.Fprintln(deps.Out, "Claude Code is not routed through crucible; model traffic goes directly to Anthropic.")
	}
	return nil
}

// initAliasPlan is the shell alias part of an init-client run.
type initAliasPlan struct {
	changes []setup.Change
	record  *harness.AliasTarget
	remove  bool
	path    string
}

// planInitAlias plans adding, keeping or removing the claude alias block.
func planInitAlias(env harness.Env, state *harness.State, claudeSelected, aliasChoice bool, now time.Time) (initAliasPlan, error) {
	previous := state.Alias("claude")
	if claudeSelected {
		if !harness.IsBash(env.Shell) {
			return initAliasPlan{}, nil
		}
		if !aliasChoice && previous == nil {
			return initAliasPlan{}, nil
		}
		if !aliasChoice && previous != nil {
			changes, err := harness.PlanAliasRemove(env, previous)
			if err != nil {
				return initAliasPlan{}, err
			}
			return initAliasPlan{changes: changes, remove: true, path: previous.Path}, nil
		}
		changes, record, err := harness.PlanAliasAdd(env, previous, []string{"claude"}, now)
		if err != nil {
			return initAliasPlan{}, err
		}
		path := ""
		if len(changes) > 0 {
			path = changes[0].Path
		} else if previous != nil {
			path = previous.Path
		} else if record != nil {
			path = record.Path
		}
		return initAliasPlan{changes: changes, record: record, path: path}, nil
	}
	if previous == nil {
		return initAliasPlan{}, nil
	}
	changes, err := harness.PlanAliasRemove(env, previous)
	if err != nil {
		return initAliasPlan{}, err
	}
	return initAliasPlan{changes: changes, remove: true, path: previous.Path}, nil
}

// desiredTerminalSetting returns the terminal value init client should write.
// An explicit answer (first run or a marked checklist row) writes "on" or
// "off". Otherwise an existing explicit value is kept, and a missing key stays
// missing so old installs keep working without an unrelated file change.
func desiredTerminalSetting(cfg clientcfg.Config, enabled, explicit bool) string {
	if explicit {
		if enabled {
			return clientcfg.TerminalOn
		}
		return clientcfg.TerminalOff
	}
	return cfg.Terminal
}

// claudePlan is the Claude Code part of an init-client run.
type claudePlan struct {
	changes  []setup.Change
	record   harness.Record
	target   *harness.Target
	previous *harness.Target
	remove   bool
}

// planClaude plans adding, keeping or removing the Claude Code integration.
// It is called once for the preview and again under the harness lock before
// applying.
func planClaude(adapter harness.Adapter, state *harness.State, claudeSelected, harnessAnswer, installed, hooks, routing bool, proxyURL, caPath, settingsPath string, now time.Time) (claudePlan, error) {
	var plan claudePlan
	if claudeSelected {
		previous := state.Target("claude", settingsPath)
		plan.previous = previous
		answersH := harness.Answers{Hooks: hooks}
		if routing {
			answersH.RouteMode = harness.ProxyRouteMode
			answersH.ProxyURL = proxyURL
			answersH.CAPath = caPath
		}
		changes, record, err := adapter.PlanAdd(harness.AddOptions{
			SettingsPath:  settingsPath,
			Previous:      previous,
			Answers:       answersH,
			RemoveBaseURL: !routing && previous != nil && previous.Route != nil,
			Now:           now,
		})
		if err != nil {
			return claudePlan{}, err
		}
		plan.changes = changes
		plan.record = record
		plan.target = record.Targets[settingsPath]
		return plan, nil
	}
	if installed && !harnessAnswer && state.Harnesses["claude"] != nil {
		record := state.Harnesses["claude"]
		changes, err := adapter.PlanRemove(*record, harness.RemoveOptions{SettingsPath: settingsPath})
		switch {
		case err == nil:
			plan.changes = changes
			plan.remove = true
		case errors.Is(err, harness.ErrNotInstalled):
			plan.remove = true
		default:
			return claudePlan{}, err
		}
	}
	return plan, nil
}

// defaultInitClientPair runs the shipped pairing command and returns the
// resulting client settings. force replaces an existing token (a re-pair).
func defaultInitClientPair(ctx context.Context, out io.Writer, hub string, force bool) (clientcfg.Config, error) {
	if err := runPair(ctx, out, pairOptions{hub: hub, force: force}); err != nil {
		return clientcfg.Config{}, err
	}
	return clientcfg.Load()
}

// defaultRelayTest sends Claude Code's own connectivity check through the
// relay: HEAD /anthropic/api/hello, which needs no sign-in token and costs
// nothing.
var _ = defaultRelayTest

func defaultRelayTest(ctx context.Context, relayBase string) error {
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(relayBase, "/")+"/anthropic/api/hello", nil) // #nosec G704 -- relayBase is the configured loopback relay.
	if err != nil {
		return err
	}
	resp, err := client.Do(req) // #nosec G704 -- the URL is the configured loopback relay.
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("relay answered HTTP %d", resp.StatusCode)
	}
	return nil
}

// deriveGateway returns the hub's gateway base. The Compose stack publishes the
// gateway one port above the API.
func deriveGateway(hub string) string {
	u, err := url.Parse(hub)
	if err != nil {
		return ""
	}
	port := 8801
	if u.Port() != "" {
		if n, convErr := strconv.Atoi(u.Port()); convErr == nil && n > 0 {
			port = n + 1
		}
	}
	return u.Scheme + "://" + u.Hostname() + ":" + strconv.Itoa(port)
}

// configHomeFor returns the XDG config root used for unit paths.
func configHomeFor(env harness.Env) string {
	if env.ConfigHome != "" && filepath.IsAbs(env.ConfigHome) {
		return env.ConfigHome
	}
	return filepath.Join(env.Home, ".config")
}

// planUnitChanges returns the unit file changes and the units to start.
func planUnitChanges(platform unit.Platform, binPath string, port int, configHome, home string) ([]setup.Change, []unit.Unit, error) {
	files, err := unit.Files(platform, binPath, port, configHome, home)
	if err != nil {
		return nil, nil, err
	}
	units, err := unit.Units(platform, configHome, home)
	if err != nil {
		return nil, nil, err
	}

	var changes []setup.Change
	for _, file := range files {
		existing, exists, readErr := readOptional(file.Path)
		if readErr != nil {
			return nil, nil, readErr
		}
		if bytes.Equal(existing, file.Data) {
			continue
		}
		changes = append(changes, setup.Change{
			Path: file.Path, Old: oldBytes(existing, exists), New: file.Data, Mode: os.FileMode(file.Mode),
		})
	}
	return changes, units, nil
}

// planUnitRemoval returns delete changes for the unit files that exist.
func planUnitRemoval(platform unit.Platform, configHome, home string) ([]setup.Change, error) {
	units, err := unit.Units(platform, configHome, home)
	if err != nil {
		return nil, err
	}
	var changes []setup.Change
	for _, u := range units {
		existing, exists, readErr := readOptional(u.Path)
		if readErr != nil {
			return nil, readErr
		}
		if !exists {
			continue
		}
		changes = append(changes, setup.Change{Path: u.Path, Old: existing, Delete: true})
	}
	return changes, nil
}

// fileSHA returns the SHA-256 of data as lowercase hex.
func fileSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// firstNonEmpty returns the first non-empty value.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// now returns the injected clock, or the current time.
func (d initClientDeps) now() time.Time {
	if d.Now == nil {
		return time.Now().UTC()
	}
	return d.Now()
}
