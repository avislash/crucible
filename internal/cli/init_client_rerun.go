package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/unit"
)

// confirmQuestion renders a yes/no prompt with the bracket matching the
// default.
func confirmQuestion(question string, defaultYes bool) string {
	if defaultYes {
		return question + "[Y/n] "
	}
	return question + "[y/N] "
}

// displayHomePath shortens a path under the user's home folder to ~/... so the
// checklist stays readable.
func displayHomePath(path, home string) string {
	if home == "" || path == "" {
		return path
	}
	prefix := filepath.Clean(home) + string(filepath.Separator)
	if strings.HasPrefix(path, prefix) {
		return "~/" + filepath.ToSlash(strings.TrimPrefix(path, prefix))
	}
	return path
}

// runInitClientRerun shows the saved setup, lets the user mark which settings
// to change (checklist on a terminal, numbered table otherwise), asks only
// those settings' questions and then hands the result to the shared planner.
func runInitClientRerun(ctx context.Context, deps initClientDeps, opts initClientOptions, p *prompter, cfg clientcfg.Config, cfgErr error, answers clientcfg.Answers) error {
	savedHub := firstNonEmpty(answers.Hub, cfg.Hub)
	if savedHub == "" {
		savedHub = "http://localhost:8800"
	}
	var hubErr error
	savedHub, hubErr = clientcfg.NormalizeHub(savedHub)
	if hubErr != nil {
		return hubErr
	}

	hubFlag := firstNonEmpty(opts.Hub, os.Getenv("CRUCIBLE_HUB"))
	hubFlagSet := hubFlag != ""
	hub := savedHub
	if hubFlagSet {
		hub, hubErr = clientcfg.NormalizeHub(hubFlag)
		if hubErr != nil {
			return hubErr
		}
	}
	hubFlagChanged := hubFlagSet && hub != savedHub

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

	state, err := harness.LoadState(deps.Env)
	if err != nil {
		return err
	}
	adapter := harness.NewClaude(deps.Env)
	detection := adapter.Detect()
	harnessSetUp := detection.Installed &&
		(state.Harnesses["claude"] != nil || answers.ClaudeHarness)
	claudeSetUp := detection.Installed && answers.ClaudeHarness

	platform := deps.Platform
	configHome := configHomeFor(deps.Env)
	serviceRunning := false
	serviceInstalled := false
	if unit.Supported(platform) {
		if units, unitErr := unit.Units(platform, configHome, deps.Env.Home); unitErr == nil {
			active, activeErr := deps.Manager.IsActive(ctx, units[len(units)-1])
			serviceRunning = activeErr == nil && active
		}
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

	paired := cfgErr == nil && cfg.Hub == hub && cfg.Name != "" && cfg.TokenStore != ""
	pairingValue := "not paired"
	pairingProblem := true
	if paired {
		pairingValue = fmt.Sprintf("paired as %q", cfg.Name)
		pairingProblem = false
		if deps.TokenCheck != nil {
			if checkErr := deps.TokenCheck(ctx, cfg); checkErr != nil {
				if errors.Is(checkErr, errTokenRevoked) {
					pairingValue = "token revoked on the hub"
				} else {
					pairingValue = checkErr.Error()
				}
				pairingProblem = true
			}
		}
	}

	healthErr := deps.Health(ctx, strings.TrimRight(hub, "/")+"/healthz")

	bash := harness.IsBash(deps.Env.Shell)
	previousAlias := state.Alias("claude")
	aliasFlagSet := opts.Alias || opts.NoAlias
	currentAliasChoice := false
	currentAliasAsked := answers.ClaudeAliasAsked
	if claudeSetUp && bash {
		if previousAlias != nil {
			currentAliasChoice = true
			currentAliasAsked = true
		} else if answers.ClaudeAliasAsked {
			currentAliasChoice = answers.ClaudeAlias
		} else {
			currentAliasChoice = true
		}
	}
	if aliasFlagSet && claudeSetUp && bash {
		currentAliasChoice = opts.Alias
		currentAliasAsked = true
	}
	aliasUndecided := claudeSetUp && bash && previousAlias == nil && !answers.ClaudeAliasAsked && !aliasFlagSet

	aliasRowPresent := claudeSetUp && bash && !aliasUndecided
	aliasValue := "not installed"
	if aliasRowPresent && currentAliasChoice {
		aliasPath := ""
		if previousAlias != nil {
			aliasPath = previousAlias.Path
		} else {
			aliasPath, err = harness.AliasPath(deps.Env)
			if err != nil {
				return err
			}
		}
		aliasValue = "in " + displayHomePath(aliasPath, deps.Env.Home)
	}

	routingValue := "off"
	if answers.ClaudeRouting {
		routingValue = "through the hub"
	}

	claudeValue := "not set up"
	claudeProblem := false
	showClaude := detection.Installed || state.Harnesses["claude"] != nil || answers.ClaudeHarness
	if detection.Installed {
		if claudeSetUp {
			claudeValue = "set up (hooks)"
		}
	} else {
		claudeValue = "not found (~/.claude)"
		claudeProblem = true
	}

	terminalChoice := cfg.TerminalEnabled()
	terminalValue := clientcfg.TerminalOff
	if terminalChoice {
		terminalValue = clientcfg.TerminalOn
	}

	serviceValue := "not set up"
	serviceProblem := false
	if unit.Supported(platform) && answers.Service {
		switch {
		case serviceInstalled && serviceRunning:
			serviceValue = "installed, running"
		case serviceInstalled:
			serviceValue = "installed, not running"
			serviceProblem = true
		default:
			serviceValue = "not installed"
			serviceProblem = true
		}
	}

	flagMarked := map[checklistSetting]bool{}
	if hubFlagChanged {
		flagMarked[settingHub] = true
	}
	if aliasFlagSet && claudeSetUp && bash {
		flagMarked[settingAlias] = true
	}
	rows := buildChecklistRows(checklistSetupInfo{
		Hub:            hub,
		HubProblem:     healthErr != nil,
		Pairing:        pairingValue,
		PairingProblem: pairingProblem,
		ShowClaude:     showClaude,
		Claude:         claudeValue,
		ClaudeProblem:  claudeProblem,
		ShowRouting:    claudeSetUp,
		Routing:        routingValue,
		ShowAlias:      aliasRowPresent,
		Alias:          aliasValue,
		ShowService:    unit.Supported(platform),
		Service:        serviceValue,
		ServiceProblem: serviceProblem,
		ShowTerminal:   true,
		Terminal:       terminalValue,
		FlagMarked:     flagMarked,
	})
	initial := newSetupChecklist(rows)

	selected := map[checklistSetting]bool{}
	allowNonTTY := false
	if deps.StdinIsTerminal && deps.StdoutIsTerminal {
		final, runErr := runSetupChecklist(deps, p, initial)
		if runErr != nil {
			return runErr
		}
		if final.Result == checklistAborted {
			_, _ = fmt.Fprintln(deps.Out, "Aborted; nothing changed.")
			return nil
		}
		for _, id := range final.Marked() {
			selected[id] = true
		}
	} else {
		for _, line := range renderNumberedChecklist(initial.Rows) {
			_, _ = fmt.Fprintln(deps.Out, line)
		}
		indices, promptErr := promptChecklistNumbers(deps.Out, p, len(initial.Rows))
		if promptErr != nil {
			return promptErr
		}
		for _, idx := range indices {
			selected[initial.Rows[idx].ID] = true
		}
		allowNonTTY = true
	}

	anyFlag := hubFlagSet || opts.Gateway != "" || opts.RelayPort != 0 || aliasFlagSet
	if len(selected) == 0 && !anyFlag && !aliasUndecided {
		_, _ = fmt.Fprintln(deps.Out, "✓ Nothing changed.")
		return nil
	}

	// Process the settings in table order, asking only the marked ones. A flag
	// sets its value directly and skips the question.
	if !hubFlagSet && selected[settingHub] {
		answer, askErr := p.ask("       Hub address", hub)
		if askErr != nil {
			return askErr
		}
		hub, err = clientcfg.NormalizeHub(answer)
		if err != nil {
			return err
		}
	}
	if hubFlagSet || selected[settingHub] {
		if checkErr := deps.Health(ctx, strings.TrimRight(hub, "/")+"/healthz"); checkErr != nil {
			return fmt.Errorf("the hub at %s did not answer /healthz: %w", hub, checkErr)
		}
	} else if healthErr != nil {
		return fmt.Errorf("the hub at %s did not answer /healthz: %w", hub, healthErr)
	}
	hubChanged := hub != savedHub

	gateway := firstNonEmpty(opts.Gateway, answers.Gateway, cfg.Gateway)
	if opts.Gateway == "" && hubChanged && (gateway == "" || gateway == deriveGateway(savedHub)) {
		gateway = deriveGateway(hub)
	}
	if gateway == "" {
		gateway = deriveGateway(hub)
	}
	gateway, err = clientcfg.NormalizeGateway(gateway)
	if err != nil {
		return err
	}

	pairedWithHub := cfgErr == nil && cfg.Name != "" && cfg.TokenStore != "" && cfg.Hub == hub
	pairPlanned := false
	forcePair := false
	if selected[settingPairing] {
		pairPlanned = true
		forcePair = true
	} else if !pairedWithHub {
		pairPlanned = true
		forcePair = false
	}

	harnessAnswer := answers.ClaudeHarness
	if selected[settingClaude] && detection.Installed {
		question := "       Set up Claude Code? "
		if harnessSetUp {
			question = "       Keep Claude Code set up? "
		}
		harnessAnswer = p.confirm(confirmQuestion(question, harnessAnswer), harnessAnswer)
	}
	claudeSelected := harnessAnswer && detection.Installed
	hooks := claudeSelected

	routing := claudeSelected && answers.ClaudeRouting
	if selected[settingRouting] && claudeSelected {
		question := "       Route model traffic through the hub? "
		routing = p.confirm(confirmQuestion(question, answers.ClaudeRouting), answers.ClaudeRouting)
	} else if claudeSelected && !harnessSetUp {
		question := "       Route model traffic through the hub? "
		routing = p.confirm(confirmQuestion(question, answers.ClaudeRouting), answers.ClaudeRouting)
	}
	if !claudeSelected {
		routing = false
	}

	finalAliasChoice := currentAliasChoice
	finalAliasAsked := currentAliasAsked
	if !claudeSelected {
		finalAliasChoice = false
		finalAliasAsked = answers.ClaudeAliasAsked
	} else if bash {
		switch {
		case aliasFlagSet:
			finalAliasChoice = opts.Alias
			finalAliasAsked = true
		case selected[settingAlias]:
			aliasPath := ""
			if previousAlias != nil {
				aliasPath = previousAlias.Path
			} else {
				aliasPath, err = harness.AliasPath(deps.Env)
				if err != nil {
					return err
				}
			}
			def := currentAliasChoice
			question := fmt.Sprintf(
				"       Install the claude alias (alias claude='crucible run claude') in %s? ", aliasPath)
			finalAliasChoice = p.confirm(confirmQuestion(question, def), def)
			finalAliasAsked = true
		case previousAlias == nil && !answers.ClaudeAliasAsked:
			aliasPath, pathErr := harness.AliasPath(deps.Env)
			if pathErr != nil {
				return pathErr
			}
			question := fmt.Sprintf(
				"       Install the claude alias (alias claude='crucible run claude') in %s? ", aliasPath)
			finalAliasChoice = p.confirm(confirmQuestion(question, true), true)
			finalAliasAsked = true
		}
	}

	service := answers.Service
	if selected[settingService] && unit.Supported(platform) {
		question := "       Install the crucible service (starts at login)? "
		if serviceInstalled || answers.Service {
			question = "       Keep the crucible service installed? "
		}
		service = p.confirm(confirmQuestion(question, answers.Service), answers.Service)
	}

	terminal := terminalChoice
	if selected[settingTerminal] {
		question := "       Allow browser terminal access from the hub? "
		terminal = p.confirm(confirmQuestion(question, terminalChoice), terminalChoice)
	}

	run := initClientRun{
		hub:              hub,
		gateway:          gateway,
		relayPort:        relayPort,
		harnessAnswer:    harnessAnswer,
		claudeSelected:   claudeSelected,
		hooks:            hooks,
		routing:          routing,
		aliasChoice:      finalAliasChoice,
		aliasAsked:       finalAliasAsked,
		service:          service,
		terminal:         terminal,
		terminalExplicit: selected[settingTerminal],
		pair:             pairPlanned,
		forcePair:        forcePair,
		allowNonTTY:      allowNonTTY,
		state:            state,
		detection:        detection,
		harnessSetUp:     harnessSetUp,
		serviceRunning:   serviceRunning,
	}
	return applyInitClientRun(ctx, deps, opts, p, cfg, true, answers, run)
}

// promptChecklistNumbers shows the single prompt of the no-terminal fallback
// and returns the selected row indices.
func promptChecklistNumbers(out io.Writer, p *prompter, count int) ([]int, error) {
	for {
		_, _ = fmt.Fprint(out, "Change anything? Numbers (e.g. 2 4), or Enter to keep all: ")
		line, err := p.in.ReadString('\n')
		if err != nil && line == "" {
			if errors.Is(err, io.EOF) {
				return nil, nil
			}
			return nil, fmt.Errorf("read selection: %w", err)
		}
		indices, parseErr := parseChecklistNumbers(line, count)
		if parseErr != nil {
			_, _ = fmt.Fprintf(out, "  %v\n", parseErr)
			continue
		}
		return indices, nil
	}
}
