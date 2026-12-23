package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/unit"
)

func checklistSampleInfo() checklistSetupInfo {
	return checklistSetupInfo{
		Hub:          "http://localhost:8800",
		Pairing:      `paired as "gullinkambi"`,
		ShowClaude:   true,
		Claude:       "set up (hooks)",
		ShowRouting:  true,
		Routing:      "through the hub",
		ShowAlias:    true,
		Alias:        "in ~/.bash_aliases",
		ShowService:  true,
		Service:      "installed, running",
		ShowTerminal: true,
		Terminal:     "off",
	}
}

func checklistSampleState() checklistState {
	return newSetupChecklist(buildChecklistRows(checklistSampleInfo()))
}

func readKeys(t *testing.T, input string) []checklistKey {
	t.Helper()
	r := bufio.NewReader(strings.NewReader(input))
	var keys []checklistKey
	for {
		key, err := readChecklistKey(r)
		if err != nil {
			break
		}
		keys = append(keys, key)
	}
	return keys
}

func TestChecklistModelNavigationAndWrap(t *testing.T) {
	state := checklistSampleState()
	if state.Cursor != 0 {
		t.Fatalf("initial cursor = %d, want 0", state.Cursor)
	}
	down := state.WithKey(keyDown)
	if down.Cursor != 1 {
		t.Fatalf("down cursor = %d, want 1", down.Cursor)
	}
	if state.Cursor != 0 {
		t.Fatalf("WithKey mutated the original state: cursor = %d", state.Cursor)
	}
	if got := down.WithKey(keyUp).Cursor; got != 0 {
		t.Errorf("up cursor = %d, want 0", got)
	}
	if got := state.WithKey(keyUp).Cursor; got != len(state.Rows)-1 {
		t.Errorf("up from first = %d, want last row %d", got, len(state.Rows)-1)
	}
	last := state.WithKey(keyUp)
	if got := last.WithKey(keyDown).Cursor; got != 0 {
		t.Errorf("down from last = %d, want first row 0", got)
	}
	if got := state.WithKey(keyUnknown).Cursor; got != 0 {
		t.Errorf("unknown key moved cursor to %d", got)
	}

	keys := readKeys(t, "\x1b[A\x1b[Bkj")
	want := []checklistKey{keyUp, keyDown, keyUp, keyDown}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("decoded keys = %v, want %v", keys, want)
	}
}

func TestChecklistModelSpaceToggles(t *testing.T) {
	state := checklistSampleState()
	marked := state.WithKey(keyToggle)
	if !marked.Rows[0].Marked {
		t.Fatal("space did not mark the row")
	}
	if state.Rows[0].Marked {
		t.Fatal("WithKey mutated the original row")
	}
	unmarked := marked.WithKey(keyToggle)
	if unmarked.Rows[0].Marked {
		t.Fatal("second space did not unmark the row")
	}
}

func TestChecklistModelEnterReturnsMarkedSet(t *testing.T) {
	state := checklistSampleState()
	// Mark Routing (row 3) and Service (row 5), leaving the others unmarked.
	state = state.WithKey(keyDown).WithKey(keyDown).WithKey(keyDown)
	state = state.WithKey(keyToggle)
	state = state.WithKey(keyDown).WithKey(keyDown)
	state = state.WithKey(keyToggle)
	if got := state.Marked(); !reflect.DeepEqual(got, []checklistSetting{settingRouting, settingService}) {
		t.Fatalf("Marked() = %v, want routing then service", got)
	}
	submitted := state.WithKey(keySubmit)
	if submitted.Result != checklistSubmitted {
		t.Fatalf("Enter result = %v, want submitted", submitted.Result)
	}
	if got := submitted.Marked(); !reflect.DeepEqual(got, []checklistSetting{settingRouting, settingService}) {
		t.Errorf("submitted Marked() = %v, want routing then service", got)
	}
	if state.Result != checklistEditing {
		t.Errorf("Enter mutated the original state result to %v", state.Result)
	}
}

func TestChecklistModelAbortKeys(t *testing.T) {
	for _, input := range []string{"q", "\x1b", "\x03"} {
		keys := readKeys(t, input)
		if len(keys) != 1 || keys[0] != keyAbort {
			t.Errorf("input %q decoded as %v, want one abort", input, keys)
		}
	}
	aborted := checklistSampleState().WithKey(keyAbort)
	if aborted.Result != checklistAborted {
		t.Fatalf("abort result = %v, want aborted", aborted.Result)
	}
	if got := aborted.WithKey(keyDown); got.Result != checklistAborted || got.Cursor != aborted.Cursor {
		t.Errorf("keys after abort changed state: result=%v cursor=%d", got.Result, got.Cursor)
	}
}

func TestChecklistRowsNotApplicableAreAbsent(t *testing.T) {
	rows := buildChecklistRows(checklistSetupInfo{Hub: "http://hub", Pairing: "not paired", PairingProblem: true})
	var ids []checklistSetting
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if !reflect.DeepEqual(ids, []checklistSetting{settingHub, settingPairing}) {
		t.Errorf("minimal rows = %v, want hub and pairing only", ids)
	}

	// Claude Code not set up: no routing, alias or service rows unless asked
	// for; specifically no routing or alias row.
	noClaude := buildChecklistRows(checklistSetupInfo{
		Hub: "h", Pairing: "p", ShowClaude: true, Claude: "not set up", ShowService: true, Service: "not installed",
	})
	for _, row := range noClaude {
		if row.ID == settingRouting || row.ID == settingAlias {
			t.Errorf("routing/alias row present without Claude Code setup: %+v", row)
		}
	}
	for _, row := range rows {
		if row.ID == settingClaude || row.ID == settingRouting || row.ID == settingAlias || row.ID == settingService {
			t.Errorf("unexpected row %q when Claude Code and service do not apply", row.ID)
		}
	}

	// Non-bash shells have no alias row.
	noAlias := buildChecklistRows(checklistSetupInfo{
		Hub: "h", Pairing: "p", ShowClaude: true, ShowRouting: true, ShowAlias: false,
	})
	for _, row := range noAlias {
		if row.ID == settingAlias {
			t.Errorf("alias row present for a non-bash shell: %+v", row)
		}
	}
}

func TestChecklistRevokedTokenStartsMarked(t *testing.T) {
	info := checklistSampleInfo()
	info.Pairing = "token revoked on the hub"
	info.PairingProblem = true
	state := newSetupChecklist(buildChecklistRows(info))
	var pairing checklistRow
	for _, row := range state.Rows {
		if row.ID == settingPairing {
			pairing = row
		}
	}
	if !pairing.Marked || !pairing.Problem {
		t.Fatalf("revoked pairing row = %+v, want marked problem", pairing)
	}
	if marked := state.Marked(); !reflect.DeepEqual(marked, []checklistSetting{settingPairing}) {
		t.Errorf("initial marked = %v, want only pairing", marked)
	}
	lines := state.Render()
	wantLine := "  [x] Pairing        ✗ token revoked on the hub"
	found := false
	for _, line := range lines {
		if line == wantLine {
			found = true
		}
	}
	if !found {
		t.Errorf("render lines = %q, want line %q", lines, wantLine)
	}
}

func TestChecklistRenderGolden(t *testing.T) {
	state := checklistSampleState()
	state = state.WithKey(keyDown).WithKey(keyDown).WithKey(keyDown).WithKey(keyToggle)
	want := strings.Join([]string{
		"Current setup — space to mark for change, Enter to continue",
		"",
		"  [ ] Hub            http://localhost:8800",
		`  [ ] Pairing        paired as "gullinkambi"`,
		"  [ ] Claude Code    set up (hooks)",
		"> [x] Routing        through the hub",
		"  [ ] claude alias   in ~/.bash_aliases",
		"  [ ] Service        installed, running",
		"  [ ] Browser terminal access from the hub off",
		"",
		"  ↑/↓ move   space mark   Enter continue   q quit",
	}, "\n")
	if got := strings.Join(state.Render(), "\n"); got != want {
		t.Errorf("render mismatch:\n got:\n%s\nwant:\n%s", got, want)
	}
}

func TestChecklistRawModeRestored(t *testing.T) {
	rows := buildChecklistRows(checklistSampleInfo())
	t.Run("enter", func(t *testing.T) {
		raw := &fakeRawTerminal{}
		var out bytes.Buffer
		deps := initClientDeps{
			In: strings.NewReader("\n"), Out: &out, RawMode: raw,
			StdinIsTerminal: true, StdoutIsTerminal: true,
		}
		final, err := runSetupChecklist(deps, newPrompter(deps.In, deps.Out), newSetupChecklist(rows))
		if err != nil {
			t.Fatalf("runSetupChecklist: %v", err)
		}
		if final.Result != checklistSubmitted {
			t.Fatalf("result = %v, want submitted", final.Result)
		}
		if raw.makeRawCalls != 1 || raw.restoreCalls != 1 {
			t.Errorf("raw calls = %d restores = %d, want 1 and 1", raw.makeRawCalls, raw.restoreCalls)
		}
	})
	t.Run("abort", func(t *testing.T) {
		raw := &fakeRawTerminal{}
		var out bytes.Buffer
		deps := initClientDeps{
			In: strings.NewReader("q"), Out: &out, RawMode: raw,
			StdinIsTerminal: true, StdoutIsTerminal: true,
		}
		final, err := runSetupChecklist(deps, newPrompter(deps.In, deps.Out), newSetupChecklist(rows))
		if err != nil {
			t.Fatalf("runSetupChecklist: %v", err)
		}
		if final.Result != checklistAborted {
			t.Fatalf("result = %v, want aborted", final.Result)
		}
		if raw.makeRawCalls != 1 || raw.restoreCalls != 1 {
			t.Errorf("raw calls = %d restores = %d, want 1 and 1", raw.makeRawCalls, raw.restoreCalls)
		}
	})
	t.Run("panic", func(t *testing.T) {
		raw := &fakeRawTerminal{}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected the panic to propagate")
				}
			}()
			deps := initClientDeps{
				In: panicReader{}, Out: io.Discard, RawMode: raw,
				StdinIsTerminal: true, StdoutIsTerminal: true,
			}
			_, _ = runSetupChecklist(deps, newPrompter(deps.In, deps.Out), newSetupChecklist(rows))
		}()
		if raw.makeRawCalls != 1 || raw.restoreCalls != 1 {
			t.Errorf("raw calls = %d restores = %d after panic, want 1 and 1", raw.makeRawCalls, raw.restoreCalls)
		}
	})
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("boom in terminal read") }

func TestChecklistNumberParsing(t *testing.T) {
	indices, err := parseChecklistNumbers("2 4\n", 6)
	if err != nil {
		t.Fatalf("parse 2 4: %v", err)
	}
	if !reflect.DeepEqual(indices, []int{1, 3}) {
		t.Errorf("parse 2 4 = %v, want [1 3]", indices)
	}
	if indices, err := parseChecklistNumbers("\n", 6); err != nil || indices != nil {
		t.Errorf("parse empty = %v, %v, want nil, nil", indices, err)
	}
	if _, err := parseChecklistNumbers("9\n", 6); err == nil {
		t.Error("parse out-of-range number succeeded")
	}
}

func runFirstSetup(t *testing.T, deps initClientDeps) {
	t.Helper()
	if code, stdout, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
}

func TestRerunRoutingMarkedAndTurnedOff(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	runFirstSetup(t, deps)
	settingsBefore := readFileOrEmpty(t, settingsPathFor(deps.Env.Home))
	cfgBefore := readFileOrEmpty(t, configPathFor(t))
	if !bytes.Contains(settingsBefore, []byte("HTTPS_PROXY")) {
		t.Fatal("first run did not enable routing")
	}

	// Mark Routing (row 3), answer no to routing, apply.
	deps.In = strings.NewReader(strings.Repeat("\x1b[B", 3) + " \nn\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Route model traffic through the hub? [Y/n]") {
		t.Errorf("stdout = %q, want the routing question", stdout)
	}
	previewLine := "Remove crucible's model routing from Claude Code (" + settingsPathFor(deps.Env.Home) + ")"
	if !strings.Contains(stdout, previewLine) {
		t.Errorf("stdout = %q, want preview line %q", stdout, previewLine)
	}
	if !strings.Contains(stdout, "HTTPS_PROXY") {
		t.Errorf("stdout = %q, want the settings diff", stdout)
	}
	if strings.Index(stdout, previewLine) > strings.Index(stdout, "Apply?") {
		t.Errorf("preview line appeared after Apply?:\n%s", stdout)
	}

	settings := readFileOrEmpty(t, settingsPathFor(deps.Env.Home))
	if bytes.Contains(settings, []byte("HTTPS_PROXY")) || bytes.Contains(settings, []byte("NODE_EXTRA_CA_CERTS")) {
		t.Errorf("routing was turned off but proxy settings remain:\n%s", settings)
	}
	if !bytes.Contains(settings, []byte("hook >/dev/null 2>&1 || true")) {
		t.Errorf("routing off removed the hooks:\n%s", settings)
	}
	if got := readFileOrEmpty(t, configPathFor(t)); !bytes.Equal(got, cfgBefore) {
		t.Errorf("routing-only change modified client.json:\n got %q\nwant %q", got, cfgBefore)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.ClaudeRouting || !answers.ClaudeHarness || !answers.ClaudeHooks || !answers.Service {
		t.Errorf("answers after routing off = %+v, want only routing off", answers)
	}
}

func TestRerunPairingMarkedRePairsForceKeepingGatewayAndRelayPort(t *testing.T) {
	deps := testInitClientDeps(t, "")
	var calls []struct {
		hub   string
		force bool
	}
	deps.Pair = func(ctx context.Context, out io.Writer, hub string, force bool) (clientcfg.Config, error) {
		calls = append(calls, struct {
			hub   string
			force bool
		}{hub: hub, force: force})
		return fakePair(ctx, out, hub, force)
	}
	code, _, stderr := runInitClientCommand(t, deps, "--yes", "--gw", "http://localhost:9901", "--relay-port", "9903")
	if code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	if len(calls) != 1 || calls[0].force {
		t.Fatalf("initial pairing calls = %+v, want one forced=false call", calls)
	}

	// Mark Pairing (row 1), apply.
	deps.In = strings.NewReader("\x1b[B \n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Pair this machine with the hub.") {
		t.Errorf("stdout = %q, want pairing in the preview", stdout)
	}
	if len(calls) != 2 || !calls[1].force {
		t.Fatalf("pairing calls = %+v, want second call forced", calls)
	}
	var cfg clientcfg.Config
	if err := json.Unmarshal(readFileOrEmpty(t, configPathFor(t)), &cfg); err != nil {
		t.Fatalf("decode client.json: %v", err)
	}
	if cfg.Gateway != "http://localhost:9901" || cfg.RelayPort != 9903 {
		t.Errorf("client.json lost gateway/relay_port after re-pair: %+v", cfg)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.Gateway != "http://localhost:9901" || answers.RelayPort != 9903 {
		t.Errorf("answers lost gateway/relay_port after re-pair: %+v", answers)
	}
}

func TestRerunHubMarkedWithNewAddressOffersPair(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	runFirstSetup(t, deps)
	var healthURLs []string
	deps.Health = func(_ context.Context, url string) error {
		healthURLs = append(healthURLs, url)
		return nil
	}
	var pairHubs []string
	deps.Pair = func(ctx context.Context, out io.Writer, hub string, force bool) (clientcfg.Config, error) {
		pairHubs = append(pairHubs, hub)
		return fakePair(ctx, out, hub, force)
	}

	// Mark Hub (row 0), enter the new address, apply.
	deps.In = strings.NewReader(" \nhttp://localhost:8900\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Hub address [http://localhost:8800]") {
		t.Errorf("stdout = %q, want the hub question defaulting to the saved address", stdout)
	}
	if !strings.Contains(stdout, "Pair this machine with the hub.") {
		t.Errorf("stdout = %q, want an offer to pair with the new hub", stdout)
	}
	if len(pairHubs) != 1 || pairHubs[0] != "http://localhost:8900" {
		t.Fatalf("pair hubs = %v, want pairing with the new hub", pairHubs)
	}
	if len(healthURLs) == 0 || healthURLs[len(healthURLs)-1] != "http://localhost:8900/healthz" {
		t.Errorf("health checks = %v, want the new hub checked", healthURLs)
	}
	var cfg clientcfg.Config
	if err := json.Unmarshal(readFileOrEmpty(t, configPathFor(t)), &cfg); err != nil {
		t.Fatalf("decode client.json: %v", err)
	}
	if cfg.Hub != "http://localhost:8900" || cfg.Gateway != "http://localhost:8901" || cfg.RelayPort != 8803 {
		t.Errorf("client.json after hub change = %+v", cfg)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.Hub != "http://localhost:8900" || answers.Gateway != "http://localhost:8901" {
		t.Errorf("answers after hub change = %+v", answers)
	}
}

func TestRerunUndecidedAliasAskedDirectlyAfterChecklist(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	runFirstSetup(t, deps)
	putCrucibleOnPath(t)
	oldAnswers := []byte(`{"hub":"http://localhost:8800","gateway":"http://localhost:8801","relay_port":8803,"claude_harness":true,"claude_hooks":true,"claude_routing":true,"service":true}` + "\n")
	if err := os.WriteFile(answersPathFor(t), oldAnswers, 0o600); err != nil {
		t.Fatalf("write old answers: %v", err)
	}
	deps.Env.Shell = "/bin/bash"
	bashrc := filepath.Join(deps.Env.Home, ".bashrc")
	if err := os.WriteFile(bashrc, []byte("# user rc\n"), 0o644); err != nil { // #nosec G306 -- test fixture.
		t.Fatalf("write .bashrc: %v", err)
	}

	// Checklist Enter, alias question y, apply Enter.
	deps.In = strings.NewReader("\ny\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if strings.Contains(stdout, "claude alias   ") {
		t.Errorf("undecided alias appeared as a checklist row:\n%s", stdout)
	}
	footer := strings.Index(stdout, "↑/↓ move")
	question := strings.Index(stdout, "Install the claude alias (alias claude='crucible run claude') in "+bashrc)
	if question < 0 {
		t.Errorf("stdout = %q, want the direct alias question", stdout)
	} else if footer >= 0 && question < footer {
		t.Errorf("alias question was asked before the checklist ended:\n%s", stdout)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if !answers.ClaudeAliasAsked || !answers.ClaudeAlias {
		t.Errorf("answers after direct alias question = %+v, want decided true", answers)
	}
	if got := readFileOrEmpty(t, bashrc); !bytes.Contains(got, []byte("alias claude='crucible run claude'")) {
		t.Errorf(".bashrc = %q, want the alias block", got)
	}
}

func TestRerunNoTTYFallback(t *testing.T) {
	t.Run("enter keeps all", func(t *testing.T) {
		deps := testInitClientDeps(t, "\n\n\n\n\n\n")
		runFirstSetup(t, deps)
		raw := deps.RawMode.(*fakeRawTerminal)
		deps.StdinIsTerminal = false
		deps.StdoutIsTerminal = false
		paths := []string{
			settingsPathFor(deps.Env.Home),
			configPathFor(t),
			answersPathFor(t),
		}
		before := make(map[string][]byte, len(paths))
		for _, path := range paths {
			before[path] = readFileOrEmpty(t, path)
		}

		deps.In = strings.NewReader("\n")
		code, stdout, stderr := runInitClientCommand(t, deps)
		if code != 0 {
			t.Fatalf("fallback exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		for _, want := range []string{
			"  1. Hub            http://localhost:8800",
			"  4. Routing        through the hub",
			"  5. Service        installed, running",
			"Change anything? Numbers (e.g. 2 4), or Enter to keep all: ",
			"✓ Nothing changed.",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("stdout missing %q:\n%s", want, stdout)
			}
		}
		if strings.Contains(stdout, "\x1b[") {
			t.Errorf("no-TTY fallback used terminal escapes:\n%s", stdout)
		}
		if raw.makeRawCalls != 0 {
			t.Errorf("raw mode entered %d times in no-TTY fallback", raw.makeRawCalls)
		}
		for _, path := range paths {
			if got := readFileOrEmpty(t, path); !bytes.Equal(got, before[path]) {
				t.Errorf("%s changed on Enter-to-keep-all", path)
			}
		}
	})

	t.Run("number 4 turns routing off", func(t *testing.T) {
		deps := testInitClientDeps(t, "\n\n\n\n\n\n")
		runFirstSetup(t, deps)
		deps.StdinIsTerminal = false
		deps.StdoutIsTerminal = false
		deps.In = strings.NewReader("4\nn\n\n")
		code, stdout, stderr := runInitClientCommand(t, deps)
		if code != 0 {
			t.Fatalf("fallback exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "Change anything? Numbers (e.g. 2 4), or Enter to keep all: ") {
			t.Errorf("stdout = %q, want the numbered prompt", stdout)
		}
		if !strings.Contains(stdout, "Remove crucible's model routing from Claude Code") {
			t.Errorf("stdout = %q, want the routing removal line", stdout)
		}
		if bytes.Contains(readFileOrEmpty(t, settingsPathFor(deps.Env.Home)), []byte("HTTPS_PROXY")) {
			t.Error("routing was not turned off through the numbered prompt")
		}
		var answers clientcfg.Answers
		if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
			t.Fatalf("decode answers: %v", err)
		}
		if answers.ClaudeRouting {
			t.Errorf("answers.ClaudeRouting = true after selecting routing off: %+v", answers)
		}
	})

	t.Run("2 4 marks pairing and routing", func(t *testing.T) {
		deps := testInitClientDeps(t, "\n\n\n\n\n\n")
		runFirstSetup(t, deps)
		var forces []bool
		deps.Pair = func(ctx context.Context, out io.Writer, hub string, force bool) (clientcfg.Config, error) {
			forces = append(forces, force)
			return fakePair(ctx, out, hub, force)
		}
		deps.StdinIsTerminal = false
		deps.StdoutIsTerminal = false
		deps.In = strings.NewReader("2 4\nn\n\n")
		code, stdout, stderr := runInitClientCommand(t, deps)
		if code != 0 {
			t.Fatalf("fallback exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "Pair this machine with the hub.") {
			t.Errorf("stdout = %q, want pairing in the preview", stdout)
		}
		if len(forces) != 1 || !forces[0] {
			t.Errorf("pair forces = %v, want [true] from marking row 2", forces)
		}
		var answers clientcfg.Answers
		if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
			t.Fatalf("decode answers: %v", err)
		}
		if answers.ClaudeRouting {
			t.Errorf("answers.ClaudeRouting = true after selecting row 4 off: %+v", answers)
		}
	})

	t.Run("stdout not a tty still uses the fallback", func(t *testing.T) {
		deps := testInitClientDeps(t, "\n\n\n\n\n\n")
		runFirstSetup(t, deps)
		deps.StdoutIsTerminal = false
		deps.In = strings.NewReader("\n")
		code, stdout, stderr := runInitClientCommand(t, deps)
		if code != 0 {
			t.Fatalf("fallback exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "Change anything? Numbers (e.g. 2 4), or Enter to keep all: ") {
			t.Errorf("stdout = %q, want the numbered prompt", stdout)
		}
		if !strings.Contains(stdout, "✓ Nothing changed.") {
			t.Errorf("stdout = %q, want Nothing changed", stdout)
		}
	})
}

func TestRerunYesAsksNothing(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	runFirstSetup(t, deps)
	raw := deps.RawMode.(*fakeRawTerminal)
	paths := []string{
		settingsPathFor(deps.Env.Home),
		configPathFor(t),
		answersPathFor(t),
		filepath.Join(deps.Env.ConfigDir(), "harnesses.json"),
	}
	before := make(map[string][]byte, len(paths))
	for _, path := range paths {
		before[path] = readFileOrEmpty(t, path)
	}

	deps.In = strings.NewReader("")
	code, stdout, stderr := runInitClientCommand(t, deps, "--yes")
	if code != 0 {
		t.Fatalf("--yes rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	for _, unwanted := range []string{"Current setup", "Change anything", "[Y/n]", "[y/N]", "Hub address"} {
		if strings.Contains(stdout, unwanted) {
			t.Errorf("--yes rerun printed %q:\n%s", unwanted, stdout)
		}
	}
	if raw.makeRawCalls != 0 {
		t.Errorf("--yes rerun entered raw mode %d times", raw.makeRawCalls)
	}
	for _, path := range paths {
		if got := readFileOrEmpty(t, path); !bytes.Equal(got, before[path]) {
			t.Errorf("--yes rerun changed %s", path)
		}
	}
}

func TestRerunFlagsRowsShownChangedWithoutQuestion(t *testing.T) {
	t.Run("hub flag", func(t *testing.T) {
		deps := testInitClientDeps(t, "\n\n\n\n\n\n")
		runFirstSetup(t, deps)
		var pairHubs []string
		deps.Pair = func(ctx context.Context, out io.Writer, hub string, force bool) (clientcfg.Config, error) {
			pairHubs = append(pairHubs, hub)
			return fakePair(ctx, out, hub, force)
		}
		deps.In = strings.NewReader("\n\n")
		code, stdout, stderr := runInitClientCommand(t, deps, "--hub", "http://localhost:8900")
		if code != 0 {
			t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "[x] Hub            http://localhost:8900") {
			t.Errorf("stdout = %q, want the hub row marked with the flag value", stdout)
		}
		if strings.Contains(stdout, "Hub address [") {
			t.Errorf("--hub asked the hub question:\n%s", stdout)
		}
		if len(pairHubs) != 1 || pairHubs[0] != "http://localhost:8900" {
			t.Errorf("pair hubs = %v, want pairing with the flag hub", pairHubs)
		}
	})

	t.Run("no-alias flag", func(t *testing.T) {
		deps := testInitClientDeps(t, "\n\n\n\n\n\n\n")
		putCrucibleOnPath(t)
		deps.Env.Shell = "/bin/bash"
		bashrc := filepath.Join(deps.Env.Home, ".bashrc")
		original := []byte("# rc\n")
		if err := os.WriteFile(bashrc, original, 0o644); err != nil { // #nosec G306 -- test fixture.
			t.Fatalf("write .bashrc: %v", err)
		}
		runFirstSetup(t, deps)
		if !bytes.Contains(readFileOrEmpty(t, bashrc), []byte("alias claude='crucible run claude'")) {
			t.Fatal("first run did not install the alias")
		}
		deps.In = strings.NewReader("\n\n")
		code, stdout, stderr := runInitClientCommand(t, deps, "--no-alias")
		if code != 0 {
			t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "[x] claude alias") {
			t.Errorf("stdout = %q, want the alias row shown changed", stdout)
		}
		if strings.Contains(stdout, "Install the claude alias (alias") {
			t.Errorf("--no-alias asked the alias question:\n%s", stdout)
		}
		if got := readFileOrEmpty(t, bashrc); !bytes.Equal(got, original) {
			t.Errorf("--no-alias did not restore .bashrc:\n got %q\nwant %q", got, original)
		}
	})
}

func TestRerunServiceMarkedOffShowsRemovalLine(t *testing.T) {
	// First run with routing off so the service can be turned off without the
	// routing rule keeping it on.
	deps := testInitClientDeps(t, "\n\nn\n\n\n\n")
	runFirstSetup(t, deps)
	socketPath, servicePath := unit.SystemdPaths(deps.Env.ConfigHome)
	if _, err := os.Stat(servicePath); err != nil {
		t.Fatalf("first run did not write the service unit: %v", err)
	}

	// Mark Service (row 4), answer no, apply.
	deps.In = strings.NewReader(strings.Repeat("\x1b[B", 4) + " \nn\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Remove the crucible service") {
		t.Errorf("stdout = %q, want the service removal preview line", stdout)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.Service {
		t.Errorf("answers.Service = true after turning the service off: %+v", answers)
	}
	for _, path := range []string{socketPath, servicePath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("service unit %s still exists after removal (err = %v)", path, err)
		}
	}
}
