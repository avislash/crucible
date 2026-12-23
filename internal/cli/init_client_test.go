package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/unit"
)

// fakeManager records service-manager calls and returns configurable results.
type fakeManager struct {
	platform   unit.Platform
	reloadErr  error
	startErr   error
	restartErr error
	activeErr  error
	active     bool
	// activeByName, when non-nil, overrides active per unit name.
	activeByName map[string]bool

	reloads  int
	starts   int
	restarts int
	started  []unit.Unit
	checked  int
}

func (m *fakeManager) Platform() unit.Platform { return m.platform }
func (m *fakeManager) Reload(context.Context) error {
	m.reloads++
	return m.reloadErr
}
func (m *fakeManager) EnableAndStart(_ context.Context, units []unit.Unit) error {
	m.starts++
	m.started = append(m.started, units...)
	if m.startErr == nil {
		m.active = true
	}
	return m.startErr
}
func (m *fakeManager) Restart(context.Context, unit.Unit) error {
	m.restarts++
	return m.restartErr
}
func (m *fakeManager) IsActive(_ context.Context, u unit.Unit) (bool, error) {
	m.checked++
	if m.activeByName != nil {
		return m.activeByName[u.Name], m.activeErr
	}
	return m.active, m.activeErr
}

// fakeRawTerminal records checklist raw-mode transitions without touching the
// real terminal.
type fakeRawTerminal struct {
	makeRawCalls int
	restoreCalls int
	err          error
}

func (f *fakeRawTerminal) makeRaw() (func(), error) {
	if f.err != nil {
		return nil, f.err
	}
	f.makeRawCalls++
	return func() { f.restoreCalls++ }, nil
}

func testInitClientDeps(t *testing.T, in string) initClientDeps {
	t.Helper()
	home := t.TempDir()
	configHome := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("CRUCIBLE_HUB", "")

	// Simulate an installed Claude Code.
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}

	return initClientDeps{
		Env: harness.Env{
			Home:                 home,
			ConfigHome:           configHome,
			BinaryPath:           filepath.Join(home, "bin", "crucible"),
			AllowTemporaryBinary: true,
		},
		In:               strings.NewReader(in),
		Out:              io.Discard,
		ErrOut:           io.Discard,
		Now:              func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) },
		Platform:         unit.Linux,
		Manager:          &fakeManager{platform: unit.Linux, active: true},
		Health:           func(context.Context, string) error { return nil },
		Pair:             fakePair,
		RelayTest:        func(context.Context, string) error { return nil },
		TokenCheck:       func(context.Context, clientcfg.Config) error { return nil },
		StdinIsTerminal:  true,
		StdoutIsTerminal: true,
		RawMode:          &fakeRawTerminal{},
	}
}

// fakePair saves client settings without a token. Tests must never store a
// real token; the init client only needs the pairing bookkeeping here.
func fakePair(_ context.Context, _ io.Writer, hub string, _ bool) (clientcfg.Config, error) {
	cfg := clientcfg.Config{Hub: hub, Name: "test-machine", TokenStore: clientcfg.StoreFile}
	if err := clientcfg.Save(cfg); err != nil {
		return clientcfg.Config{}, err
	}
	return cfg, nil
}

func runInitClientCommand(t *testing.T, deps initClientDeps, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	deps.Out = &out
	deps.ErrOut = &errOut

	root := &cobra.Command{Use: "crucible", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.AddCommand(buildInitClientCommand(func(*cobra.Command) initClientDeps { return deps }))
	root.SetArgs(append([]string{"client"}, args...))
	if err := root.Execute(); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			return exitErr.Code, out.String(), errOut.String()
		}
		_, _ = fmt.Fprintf(&errOut, "crucible: %v\n", err)
		return 1, out.String(), errOut.String()
	}
	return 0, out.String(), errOut.String()
}

func readFileOrEmpty(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test fixture path.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func settingsPathFor(home string) string {
	return filepath.Join(home, ".claude", "settings.json")
}

// writeTestUnitFiles writes the service unit files the routing gate checks for.
func writeTestUnitFiles(t *testing.T, env harness.Env, port int) {
	t.Helper()
	files, err := unit.Files(unit.Linux, env.BinaryPath, port, configHomeFor(env), env.Home)
	if err != nil {
		t.Fatalf("unit files: %v", err)
	}
	for _, file := range files {
		if err := os.MkdirAll(filepath.Dir(file.Path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(file.Path), err)
		}
		if err := os.WriteFile(file.Path, file.Data, 0o644); err != nil { // #nosec G306 -- unit file mode is explicit.
			t.Fatalf("write %s: %v", file.Path, err)
		}
	}
}

func answersPathFor(t *testing.T) string {
	t.Helper()
	path, err := clientcfg.AnswersPath()
	if err != nil {
		t.Fatalf("AnswersPath: %v", err)
	}
	return path
}

func configPathFor(t *testing.T) string {
	t.Helper()
	path, err := clientcfg.ConfigPath()
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	return path
}

func TestInitClientFirstRun(t *testing.T) {
	// Hub address, harness, hooks, routing, service, apply.
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init client exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Done.") {
		t.Errorf("stdout = %q, want Done.", stdout)
	}

	home := deps.Env.Home
	settings := readFileOrEmpty(t, settingsPathFor(home))
	if !bytes.Contains(settings, []byte("hook >/dev/null 2>&1 || true")) {
		t.Errorf("settings have no hook:\n%s", settings)
	}
	if !bytes.Contains(settings, []byte(`"HTTPS_PROXY": "http://127.0.0.1:8803"`)) {
		t.Errorf("settings have no proxy route:\n%s", settings)
	}
	if !bytes.Contains(settings, []byte(`"NODE_EXTRA_CA_CERTS": "`+deps.Env.CACertPath()+`"`)) {
		t.Errorf("settings have no absolute CA path:\n%s", settings)
	}

	cfgData := readFileOrEmpty(t, configPathFor(t))
	var cfg clientcfg.Config
	if err := json.Unmarshal(cfgData, &cfg); err != nil {
		t.Fatalf("decode client.json: %v", err)
	}
	if cfg.Hub != "http://localhost:8800" || cfg.Gateway != "http://localhost:8801" || cfg.RelayPort != 8803 {
		t.Errorf("client.json = %+v", cfg)
	}
	if cfg.Name != "test-machine" {
		t.Errorf("client.json name = %q, want test-machine", cfg.Name)
	}

	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers.json: %v", err)
	}
	if !answers.ClaudeHarness || !answers.ClaudeHooks || !answers.ClaudeRouting || !answers.Service {
		t.Errorf("answers = %+v, want all on", answers)
	}

	socketPath, servicePath := unit.SystemdPaths(deps.Env.ConfigHome)
	if _, err := os.Stat(socketPath); err != nil {
		t.Errorf("socket unit missing: %v", err)
	}
	if _, err := os.Stat(servicePath); err != nil {
		t.Errorf("service unit missing: %v", err)
	}

	manager := deps.Manager.(*fakeManager)
	if manager.starts != 1 || manager.checked == 0 {
		t.Errorf("manager starts=%d checked=%d, want one start and a check", manager.starts, manager.checked)
	}

	statePath := filepath.Join(deps.Env.ConfigDir(), "harnesses.json")
	if _, err := os.Stat(statePath); err != nil {
		t.Errorf("harness state missing: %v", err)
	}
}

func TestInitClientRerunChangesNothing(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}

	paths := []string{
		settingsPathFor(deps.Env.Home),
		configPathFor(t),
		answersPathFor(t),
		filepath.Join(deps.Env.ConfigDir(), "harnesses.json"),
	}
	socketPath, servicePath := unit.SystemdPaths(deps.Env.ConfigHome)
	paths = append(paths, socketPath, servicePath)
	before := make(map[string][]byte, len(paths))
	for _, path := range paths {
		before[path] = readFileOrEmpty(t, path)
	}

	// Rerun with Enter: nothing marked, so nothing changes.
	deps.In = strings.NewReader("\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("second run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "✓ Nothing changed.") {
		t.Errorf("stdout = %q, want ✓ Nothing changed.", stdout)
	}
	for _, path := range paths {
		if got := readFileOrEmpty(t, path); !bytes.Equal(got, before[path]) {
			t.Errorf("%s changed on a no-op run", path)
		}
	}
}

func TestInitClientUnticksClaude(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	original := []byte(`{"model":"opus"}` + "\n")
	if err := os.WriteFile(settingsPathFor(deps.Env.Home), original, 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}

	// Mark Claude Code, answer no to keeping it set up, apply.
	deps.In = strings.NewReader("\x1b[B\x1b[B \nn\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("second run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Keep Claude Code set up?") {
		t.Errorf("stdout = %q, want Keep Claude Code wording", stdout)
	}
	removalLine := "Remove crucible's hooks and model routing from Claude Code (" + settingsPathFor(deps.Env.Home) + ")"
	if !strings.Contains(stdout, removalLine) {
		t.Errorf("stdout = %q, want removal preview line %q", stdout, removalLine)
	}
	if strings.Index(stdout, removalLine) > strings.Index(stdout, "Apply?") {
		t.Errorf("removal preview line appeared after Apply?:\n%s", stdout)
	}
	if got := readFileOrEmpty(t, settingsPathFor(deps.Env.Home)); !bytes.Equal(got, original) {
		t.Errorf("unticking did not restore the original settings:\n got %q\nwant %q", got, original)
	}
	var state struct {
		Harnesses map[string]json.RawMessage `json:"harnesses"`
	}
	if err := json.Unmarshal(readFileOrEmpty(t, filepath.Join(deps.Env.ConfigDir(), "harnesses.json")), &state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if _, ok := state.Harnesses["claude"]; ok {
		t.Errorf("state still records claude after unticking: %v", state.Harnesses)
	}
}

func TestInitClientRoutingOff(t *testing.T) {
	// Hub, harness, hooks, routing (n), service, apply.
	deps := testInitClientDeps(t, "\n\nn\n\n\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init client exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "not routed through crucible") {
		t.Errorf("stdout = %q, want the not-routed closing message", stdout)
	}
	if strings.Contains(stdout, "still points at the relay") {
		t.Errorf("stdout = %q, wrongly says Claude Code points at the relay", stdout)
	}
	settings := readFileOrEmpty(t, settingsPathFor(deps.Env.Home))
	if bytes.Contains(settings, []byte("ANTHROPIC_BASE_URL")) {
		t.Errorf("routing was off but the base URL was written:\n%s", settings)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.ClaudeRouting {
		t.Errorf("answers say routing is on: %+v", answers)
	}
}

func TestInitClientRerunStartsStoppedService(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	manager := deps.Manager.(*fakeManager)
	beforeStarts := manager.starts

	// Simulate a stopped service. The next run has no file changes but must
	// still start it.
	manager.active = false
	deps.In = strings.NewReader("\n\n\n\n\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("second run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Start the crucible service.") {
		t.Errorf("stdout = %q, want the service start in the preview", stdout)
	}
	if manager.starts <= beforeStarts {
		t.Errorf("service starts = %d, want more than %d", manager.starts, beforeStarts)
	}
}

func TestInitClientRerunUpdatesUnitAndRestarts(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	_, servicePath := unit.SystemdPaths(deps.Env.ConfigHome)
	oldUnit := []byte("[Unit]\nDescription=crucible service\nRequires=crucible.socket\nAfter=crucible.socket\n")
	if err := os.WriteFile(servicePath, oldUnit, 0o644); err != nil { // #nosec G306 -- unit file mode is explicit.
		t.Fatalf("write old unit: %v", err)
	}

	manager := deps.Manager.(*fakeManager)
	beforeRestarts := manager.restarts
	// Mark the service row, keep it installed, apply.
	deps.In = strings.NewReader(strings.Repeat("\x1b[B", 4) + " \n\n\n")
	code, _, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("second run exit = %d; stderr = %q", code, stderr)
	}
	got := readFileOrEmpty(t, servicePath)
	if !bytes.Contains(got, []byte("StartLimitIntervalSec=0")) {
		t.Errorf("service unit was not updated:\n%s", got)
	}
	if !bytes.Contains(got, []byte("Restart=always")) || !bytes.Contains(got, []byte("RestartSec=1")) {
		t.Errorf("service unit lost its restart settings:\n%s", got)
	}
	if manager.restarts <= beforeRestarts {
		t.Errorf("restarts = %d, want more than %d after the unit changed", manager.restarts, beforeRestarts)
	}
}

func TestInitClientRerunShowsUnitUpdateInPreview(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	_, servicePath := unit.SystemdPaths(deps.Env.ConfigHome)
	oldUnit := []byte("[Unit]\n" +
		"Description=crucible service\n" +
		"StartLimitIntervalSec=0\n" +
		"Requires=crucible.socket\n" +
		"After=crucible.socket\n" +
		"\n" +
		"[Service]\n" +
		"ExecStart=" + deps.Env.BinaryPath + " service run\n" +
		"Restart=always\n" +
		"RestartSec=1\n" +
		"KillMode=process\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n")
	if err := os.WriteFile(servicePath, oldUnit, 0o644); err != nil { // #nosec G306 -- unit file mode is explicit.
		t.Fatalf("write old unit: %v", err)
	}

	// Mark the service row, keep it installed, apply.
	deps.In = strings.NewReader(strings.Repeat("\x1b[B", 4) + " \n\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, servicePath) {
		t.Errorf("preview does not name the service unit %s:\n%s", servicePath, stdout)
	}
	if !strings.Contains(stdout, "+TimeoutStopSec=75s") {
		t.Errorf("preview does not show the added TimeoutStopSec line:\n%s", stdout)
	}
	got := readFileOrEmpty(t, servicePath)
	if !bytes.Contains(got, []byte("TimeoutStopSec=75s")) {
		t.Errorf("rerun did not update the service unit:\n%s", got)
	}
	if !bytes.Contains(got, []byte("KillMode=process")) {
		t.Errorf("service unit lost KillMode=process:\n%s", got)
	}
}

func TestInitClientRoutingOffOnRerun(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if err := os.WriteFile(settingsPathFor(deps.Env.Home), []byte(`{"model":"opus"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	settings := readFileOrEmpty(t, settingsPathFor(deps.Env.Home))
	if !bytes.Contains(settings, []byte("HTTPS_PROXY")) {
		t.Fatal("first run did not enable routing")
	}

	// `route claude off` is the escape hatch that turns routing off and records
	// the answer; a later init client rerun keeps it off and changes nothing.
	hd := harnessDeps{
		Env:             deps.Env,
		Stdin:           strings.NewReader(""),
		StdinIsTerminal: true,
		Now:             deps.Now,
		Platform:        unit.Linux,
		Manager:         deps.Manager,
		RelayTest:       deps.RelayTest,
	}
	if code, _, stderr := runRouteCommand(t, hd, "off", "--yes"); code != 0 {
		t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
	}

	deps.In = strings.NewReader("\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("second run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Nothing changed") {
		t.Errorf("stdout = %q, want Nothing changed", stdout)
	}
	settings = readFileOrEmpty(t, settingsPathFor(deps.Env.Home))
	if bytes.Contains(settings, []byte("HTTPS_PROXY")) || bytes.Contains(settings, []byte("NODE_EXTRA_CA_CERTS")) {
		t.Errorf("routing was turned off but proxy settings remain:\n%s", settings)
	}
	if !bytes.Contains(settings, []byte("hook >/dev/null 2>&1 || true")) {
		t.Errorf("routing off removed the hooks:\n%s", settings)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.ClaudeRouting {
		t.Errorf("answers still say routing is on: %+v", answers)
	}
}

func TestInitClientGatingUnitFails(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	manager := deps.Manager.(*fakeManager)
	manager.startErr = errors.New("systemctl failed")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init client exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if strings.Contains(string(readFileOrEmpty(t, settingsPathFor(deps.Env.Home))), "HTTPS_PROXY") {
		t.Error("routing was set even though the unit failed to start")
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.ClaudeRouting {
		t.Errorf("answers say routing is on after the unit failed: %+v", answers)
	}
}

func TestInitClientGatingRelayTestFails(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	deps.RelayTest = func(context.Context, string) error { return errors.New("relay answered 502") }
	code, _, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init client exit = %d; stderr = %q", code, stderr)
	}
	if strings.Contains(string(readFileOrEmpty(t, settingsPathFor(deps.Env.Home))), "HTTPS_PROXY") {
		t.Error("routing was set even though the relay test failed")
	}
}

func TestInitClientDryRunWritesNothing(t *testing.T) {
	deps := testInitClientDeps(t, "")
	original := []byte(`{"model":"opus"}` + "\n")
	if err := os.WriteFile(settingsPathFor(deps.Env.Home), original, 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	code, stdout, stderr := runInitClientCommand(t, deps,
		"--dry-run", "--yes", "--hub", "http://localhost:8800")
	if code != 0 {
		t.Fatalf("init client --dry-run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Dry run: no changes written.") {
		t.Errorf("stdout = %q, want the dry-run line", stdout)
	}
	if got := readFileOrEmpty(t, settingsPathFor(deps.Env.Home)); !bytes.Equal(got, original) {
		t.Errorf("dry run changed the settings file:\n%s", got)
	}
	if _, err := os.Stat(configPathFor(t)); !os.IsNotExist(err) {
		t.Errorf("dry run wrote client.json (err = %v)", err)
	}
	if _, err := os.Stat(answersPathFor(t)); !os.IsNotExist(err) {
		t.Errorf("dry run wrote answers.json (err = %v)", err)
	}
	socketPath, _ := unit.SystemdPaths(deps.Env.ConfigHome)
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Errorf("dry run wrote a unit file (err = %v)", err)
	}
}

func TestInitClientYes(t *testing.T) {
	deps := testInitClientDeps(t, "")
	code, stdout, stderr := runInitClientCommand(t, deps,
		"--yes", "--hub", "http://localhost:8800")
	if code != 0 {
		t.Fatalf("init client --yes exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Done.") {
		t.Errorf("stdout = %q, want Done.", stdout)
	}
	if !bytes.Contains(readFileOrEmpty(t, settingsPathFor(deps.Env.Home)), []byte("HTTPS_PROXY")) {
		t.Error("--yes did not enable routing")
	}
}

func TestInitClientAbortDoesNotPair(t *testing.T) {
	deps := testInitClientDeps(t, "")
	original := []byte(`{"model":"opus"}` + "\n")
	if err := os.WriteFile(settingsPathFor(deps.Env.Home), original, 0o600); err != nil { // #nosec G306 -- test fixture is private.
		t.Fatalf("write settings: %v", err)
	}
	paired := false
	deps.Pair = func(ctx context.Context, out io.Writer, hub string, _ bool) (clientcfg.Config, error) {
		paired = true
		return fakePair(ctx, out, hub, false)
	}
	// Hub, harness, routing, service, terminal, apply (n).
	deps.In = strings.NewReader("\n\n\n\n\nn\n")

	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init client exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if paired {
		t.Error("declining the preview still paired this machine")
	}
	if !strings.Contains(stdout, "Aborted; nothing changed.") {
		t.Errorf("stdout = %q, want the abort notice", stdout)
	}
	if got := readFileOrEmpty(t, settingsPathFor(deps.Env.Home)); !bytes.Equal(got, original) {
		t.Errorf("aborted run changed the settings:\n got %q\nwant %q", got, original)
	}
	if _, err := os.Stat(configPathFor(t)); !os.IsNotExist(err) {
		t.Errorf("aborted run wrote client.json (err = %v)", err)
	}
}

func TestInitClientHoldsHarnessLock(t *testing.T) {
	deps := testInitClientDeps(t, "")
	deps.Env.LockTimeout = 50 * time.Millisecond

	lock, err := harness.Lock(deps.Env)
	if err != nil {
		t.Fatalf("external Lock: %v", err)
	}
	defer func() { _ = lock.Unlock() }()

	code, _, stderr := runInitClientCommand(t, deps, "--yes", "--hub", "http://localhost:8800")
	if code != 1 {
		t.Fatalf("init client exit = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "another crucible setup is running") {
		t.Errorf("stderr = %q, want the busy message", stderr)
	}
	if bytes.Contains(readFileOrEmpty(t, settingsPathFor(deps.Env.Home)), []byte("ANTHROPIC_BASE_URL")) {
		t.Error("the locked-out run changed the Claude Code settings")
	}
}

func TestInitClientUnsupportedPlatformTurnsRoutingOff(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	deps.Platform = unit.Other
	deps.Manager = &fakeManager{platform: unit.Other, active: true}
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init client exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "not available") {
		t.Errorf("stdout = %q, want a platform notice", stdout)
	}
	if bytes.Contains(readFileOrEmpty(t, settingsPathFor(deps.Env.Home)), []byte("HTTPS_PROXY")) {
		t.Error("routing was enabled on an unsupported platform")
	}
}

// --- route command -------------------------------------------------------

func runRouteCommand(t *testing.T, deps harnessDeps, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := &cobra.Command{Use: "crucible", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.AddCommand(buildRouteCommand(&out, &errOut, func() harnessDeps { return deps }))
	root.SetArgs(append([]string{"route", "claude"}, args...))
	if err := root.Execute(); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			return exitErr.Code, out.String(), errOut.String()
		}
		_, _ = fmt.Fprintf(&errOut, "crucible: %v\n", err)
		return 1, out.String(), errOut.String()
	}
	return 0, out.String(), errOut.String()
}

func setupRouteTest(t *testing.T) (harnessDeps, []byte) {
	t.Helper()
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("init client exit = %d; stderr = %q", code, stderr)
	}
	// Turn routing off so route on is a real change.
	hd := harnessDeps{
		Env:             deps.Env,
		Stdin:           strings.NewReader(""),
		StdinIsTerminal: true,
		Now:             deps.Now,
		Platform:        unit.Linux,
		Manager:         &fakeManager{platform: unit.Linux, active: true},
		RelayTest:       func(context.Context, string) error { return nil },
	}
	code, _, stderr := runRouteCommand(t, hd, "off", "--yes")
	if code != 0 {
		t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
	}
	return hd, readFileOrEmpty(t, settingsPathFor(deps.Env.Home))
}

func TestRouteOnOffRestoresByteForByte(t *testing.T) {
	hd, hooksOnly := setupRouteTest(t)
	code, stdout, stderr := runRouteCommand(t, hd, "on", "--yes")
	if code != 0 {
		t.Fatalf("route on exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !bytes.Contains(readFileOrEmpty(t, settingsPathFor(hd.Env.Home)), []byte("HTTPS_PROXY")) {
		t.Error("route on did not write the proxy route")
	}

	code, _, stderr = runRouteCommand(t, hd, "off", "--yes")
	if code != 0 {
		t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
	}
	if got := readFileOrEmpty(t, settingsPathFor(hd.Env.Home)); !bytes.Equal(got, hooksOnly) {
		t.Errorf("route off did not restore the hooks-only bytes:\n got %q\nwant %q", got, hooksOnly)
	}
}

func TestRouteOffWithoutRelayConfig(t *testing.T) {
	deps := testInitClientDeps(t, "")
	// Remove client.json so route has no relay settings. Off needs no config
	// and there is no recorded route, so it is a no-op.
	_ = os.Remove(configPathFor(t))
	hd := harnessDeps{Env: deps.Env, Stdin: strings.NewReader(""), StdinIsTerminal: true, Now: deps.Now}
	code, stdout, stderr := runRouteCommand(t, hd, "off", "--yes")
	if code != 0 {
		t.Fatalf("route off = %d %q, want exit 0", code, stderr)
	}
	if !strings.Contains(stdout, "not routed through crucible") {
		t.Errorf("stdout = %q, want the not-routed notice", stdout)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.ClaudeRouting {
		t.Errorf("answers say routing is on after route off: %+v", answers)
	}
}

func TestRouteOffWorksWithCorruptClientConfig(t *testing.T) {
	hd, hooksOnly := setupRouteTest(t)
	// The hatch must work exactly when client.json is unusable.
	if err := os.WriteFile(configPathFor(t), []byte("{"), 0o600); err != nil { // #nosec G306 -- test fixture is private.
		t.Fatalf("write corrupt client.json: %v", err)
	}
	code, _, stderr := runRouteCommand(t, hd, "off", "--yes")
	if code != 0 {
		t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
	}
	if got := readFileOrEmpty(t, settingsPathFor(hd.Env.Home)); !bytes.Equal(got, hooksOnly) {
		t.Errorf("route off did not restore the hooks-only bytes:\n got %q\nwant %q", got, hooksOnly)
	}
}

func TestRouteOnFailingGateWritesNothing(t *testing.T) {
	hd, hooksOnly := setupRouteTest(t)
	hd.RelayTest = func(context.Context, string) error { return errors.New("relay answered 502") }
	code, _, stderr := runRouteCommand(t, hd, "on", "--yes")
	if code != 1 {
		t.Fatalf("route on exit = %d, want 1", code)
	}
	if !strings.Contains(stderr, "routing not enabled") {
		t.Errorf("stderr = %q, want the gate refusal", stderr)
	}
	if got := readFileOrEmpty(t, settingsPathFor(hd.Env.Home)); !bytes.Equal(got, hooksOnly) {
		t.Errorf("route on with a failing gate changed the file:\n got %q\nwant %q", got, hooksOnly)
	}
}

func TestHarnessAddFailingGateWritesHooksOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	if err := clientcfg.SaveAnswers(clientcfg.Answers{
		Gateway:       "http://localhost:8801",
		RelayPort:     8803,
		ClaudeRouting: true,
	}); err != nil {
		t.Fatalf("SaveAnswers: %v", err)
	}
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	writeTestUnitFiles(t, deps.Env, 8803)
	deps.RelayTest = func(context.Context, string) error { return errors.New("relay answered 502") }

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "routing not enabled") {
		t.Errorf("stderr = %q, want the gate refusal", stderr)
	}
	installed := readTestSettings(t, path)
	if bytes.Contains(installed, []byte("ANTHROPIC_BASE_URL")) {
		t.Errorf("add wrote routing despite a failing gate:\n%s", installed)
	}
	if !bytes.Contains(installed, []byte("hook >/dev/null 2>&1 || true")) {
		t.Errorf("add did not install the hooks:\n%s", installed)
	}
}

func TestRouteOffSticksAcrossHarnessAddAndInitClient(t *testing.T) {
	hd, _ := setupRouteTest(t)
	if code, _, stderr := runRouteCommand(t, hd, "off", "--yes"); code != 0 {
		t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
	}

	// harness add must keep the saved off answer.
	if code, _, stderr := runHarnessCommand(t, hd, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("harness add exit = %d; stderr = %q", code, stderr)
	}
	if bytes.Contains(readFileOrEmpty(t, settingsPathFor(hd.Env.Home)), []byte("HTTPS_PROXY")) {
		t.Error("harness add turned routing back on after route off")
	}

	// init client --yes must also keep it off.
	deps := testInitClientDeps(t, "")
	deps.Env = hd.Env
	t.Setenv("XDG_CONFIG_HOME", hd.Env.ConfigHome)
	code, stdout, stderr := runInitClientCommand(t, deps, "--yes", "--hub", "http://localhost:8800")
	if code != 0 {
		t.Fatalf("init client exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if bytes.Contains(readFileOrEmpty(t, settingsPathFor(hd.Env.Home)), []byte("HTTPS_PROXY")) {
		t.Error("init client --yes turned routing back on after route off")
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.ClaudeRouting {
		t.Errorf("answers say routing is on after route off: %+v", answers)
	}
}

func TestRouteDryRun(t *testing.T) {
	hd, hooksOnly := setupRouteTest(t)
	code, stdout, stderr := runRouteCommand(t, hd, "on", "--dry-run", "--yes")
	if code != 0 {
		t.Fatalf("route on --dry-run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Dry run: no changes written.") {
		t.Errorf("stdout = %q, want the dry-run line", stdout)
	}
	if got := readFileOrEmpty(t, settingsPathFor(hd.Env.Home)); !bytes.Equal(got, hooksOnly) {
		t.Error("dry run changed the settings file")
	}
}

// --- doctor --------------------------------------------------------------

func runDoctorCommand(t *testing.T, deps doctorDeps) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	deps.Out = &out
	deps.ErrOut = &errOut
	root := &cobra.Command{Use: "crucible", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.AddCommand(buildDoctorCommand(func() doctorDeps { return deps }))
	root.SetArgs([]string{"doctor"})
	if err := root.Execute(); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			return exitErr.Code, out.String()
		}
		return 1, out.String()
	}
	return 0, out.String()
}

func doctorTestDeps(t *testing.T, relayURL, hubURL, directURL string, active bool) doctorDeps {
	t.Helper()
	home := t.TempDir()
	configHome := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", configHome)
	env := harness.Env{
		Home:                 home,
		ConfigHome:           configHome,
		BinaryPath:           filepath.Join(home, "bin", "crucible"),
		AllowTemporaryBinary: true,
	}
	port := 0
	if relayURL != "" {
		u, err := url.Parse(relayURL)
		if err == nil {
			if n, convErr := strconv.Atoi(u.Port()); convErr == nil {
				port = n
			}
		}
	}
	if err := clientcfg.Save(clientcfg.Config{
		Hub: hubURL, Name: "laptop", TokenStore: clientcfg.StoreFile,
		Gateway: hubURL, RelayPort: port,
	}); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	if _, err := clientcfg.SaveToken(hubURL, "test-machine-token", false); err != nil {
		t.Fatalf("save token: %v", err)
	}
	if port > 0 {
		files, err := unit.Files(unit.Linux, env.BinaryPath, port, configHome, home)
		if err != nil {
			t.Fatalf("unit files: %v", err)
		}
		for _, file := range files {
			if err := os.MkdirAll(filepath.Dir(file.Path), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(file.Path, file.Data, 0o644); err != nil { // #nosec G306 -- unit file mode is explicit.
				t.Fatalf("write unit: %v", err)
			}
		}
		if _, err := relay.LoadOrCreateCA(env.CADir()); err != nil {
			t.Fatalf("create CA: %v", err)
		}
		settings := `{"env":{"HTTPS_PROXY":"` + proxyURLFor(port) + `","NO_PROXY":"` + harness.DefaultNoProxy + `","NODE_EXTRA_CA_CERTS":"` + env.CACertPath() + `"}}` + "\n"
		if err := os.MkdirAll(filepath.Dir(settingsPathFor(home)), 0o700); err != nil {
			t.Fatalf("mkdir .claude: %v", err)
		}
		if err := os.WriteFile(settingsPathFor(home), []byte(settings), 0o600); err != nil { // #nosec G306 -- test fixture.
			t.Fatalf("write settings: %v", err)
		}
	}
	return doctorDeps{
		Env:       env,
		Platform:  unit.Linux,
		Manager:   &fakeManager{platform: unit.Linux, active: active},
		HTTP:      &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}},
		DirectURL: directURL,
		ProxyProbe: func(context.Context, string, string) error {
			return nil
		},
	}
}

func TestDoctorNotConfigured(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	code, stdout := runDoctorCommand(t, doctorDeps{
		Env: harness.Env{Home: t.TempDir()},
	})
	if code != 0 || !strings.Contains(stdout, "not configured") {
		t.Fatalf("doctor = %d %q, want 0 and a not-configured line", code, stdout)
	}
}

// writeDoctorRecordingOK answers the recording self-check as a hub that would
// record this machine's calls; other paths get 200.
func writeDoctorRecordingOK(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == relay.RecordingPath {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"recording":true,"cause":"","machine":"laptop"}`)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func TestDoctorAllPass(t *testing.T) {
	relaySrv := httptest.NewServer(http.HandlerFunc(writeDoctorRecordingOK))
	defer relaySrv.Close()
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer hubSrv.Close()
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer directSrv.Close()

	deps := doctorTestDeps(t, relaySrv.URL, hubSrv.URL, directSrv.URL, true)
	code, stdout := runDoctorCommand(t, deps)
	if code != 0 {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
	for _, want := range []string{"✓ unit", "✓ relay", "✓ hub path", "✓ direct"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not contain %q:\n%s", want, stdout)
		}
	}
}

func TestDoctorUnitNotRunning(t *testing.T) {
	relaySrv := httptest.NewServer(http.HandlerFunc(writeDoctorRecordingOK))
	defer relaySrv.Close()
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer hubSrv.Close()
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer directSrv.Close()

	deps := doctorTestDeps(t, relaySrv.URL, hubSrv.URL, directSrv.URL, false)
	code, stdout := runDoctorCommand(t, deps)
	if code != 1 || !strings.Contains(stdout, "✗ unit") {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
}

func TestDoctorRelayFails(t *testing.T) {
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer relaySrv.Close()
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer hubSrv.Close()
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer directSrv.Close()

	deps := doctorTestDeps(t, relaySrv.URL, hubSrv.URL, directSrv.URL, true)
	code, stdout := runDoctorCommand(t, deps)
	if code != 1 || !strings.Contains(stdout, "✗ relay") {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
}

func TestDoctorHubFails(t *testing.T) {
	relaySrv := httptest.NewServer(http.HandlerFunc(writeDoctorRecordingOK))
	defer relaySrv.Close()
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer hubSrv.Close()
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer directSrv.Close()

	deps := doctorTestDeps(t, relaySrv.URL, hubSrv.URL, directSrv.URL, true)
	code, stdout := runDoctorCommand(t, deps)
	if code != 1 || !strings.Contains(stdout, "✗ hub path") {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
}

func TestDoctorDirectFails(t *testing.T) {
	relaySrv := httptest.NewServer(http.HandlerFunc(writeDoctorRecordingOK))
	defer relaySrv.Close()
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer hubSrv.Close()
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer directSrv.Close()

	deps := doctorTestDeps(t, relaySrv.URL, hubSrv.URL, directSrv.URL, true)
	code, stdout := runDoctorCommand(t, deps)
	if code != 1 || !strings.Contains(stdout, "✗ direct") {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
}

func TestRelayGateAcceptsActiveSocketOnly(t *testing.T) {
	deps := testInitClientDeps(t, "")
	writeTestUnitFiles(t, deps.Env, 8803)
	manager := &fakeManager{
		platform:     unit.Linux,
		activeByName: map[string]bool{"crucible.socket": true, "crucible.service": false},
	}
	relayTested := false
	err := checkRelayGate(context.Background(), relayGateDeps{
		Env:       deps.Env,
		Platform:  unit.Linux,
		Manager:   manager,
		RelayTest: func(context.Context, string) error { relayTested = true; return nil },
	}, 8803)
	if err != nil {
		t.Fatalf("checkRelayGate with active socket only = %v, want nil", err)
	}
	if !relayTested {
		t.Error("relay probe was not run when only the socket was active")
	}
}

func TestRelayGateRefusesWhenServiceAndSocketInactive(t *testing.T) {
	deps := testInitClientDeps(t, "")
	writeTestUnitFiles(t, deps.Env, 8803)
	manager := &fakeManager{
		platform:     unit.Linux,
		activeByName: map[string]bool{"crucible.socket": false, "crucible.service": false},
	}
	relayTested := false
	err := checkRelayGate(context.Background(), relayGateDeps{
		Env:       deps.Env,
		Platform:  unit.Linux,
		Manager:   manager,
		RelayTest: func(context.Context, string) error { relayTested = true; return nil },
	}, 8803)
	if err == nil {
		t.Fatal("checkRelayGate succeeded with no active unit")
	}
	if !strings.Contains(err.Error(), "systemctl --user start crucible.socket") {
		t.Errorf("gate error = %q, want the socket start fix", err)
	}
	if relayTested {
		t.Error("relay probe ran even though no unit was active")
	}
}

func TestRouteClaudeOnAcceptsActiveSocketOnly(t *testing.T) {
	hd, _ := setupRouteTest(t)
	hd.Manager = &fakeManager{
		platform:     unit.Linux,
		activeByName: map[string]bool{"crucible.socket": true, "crucible.service": false},
	}
	hd.RelayTest = func(context.Context, string) error { return nil }
	code, stdout, stderr := runRouteCommand(t, hd, "on", "--yes")
	if code != 0 {
		t.Fatalf("route on with active socket = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !bytes.Contains(readFileOrEmpty(t, settingsPathFor(hd.Env.Home)), []byte("HTTPS_PROXY")) {
		t.Error("route on did not write the proxy route when the socket was active")
	}
}

func TestInitClientInstallsAliasAndUntickRemovesItByteForByte(t *testing.T) {
	deps := testInitClientDeps(t, "")
	putCrucibleOnPath(t)
	deps.Env.Shell = "/bin/bash"
	bashrc := filepath.Join(deps.Env.Home, ".bashrc")
	original := []byte("# user rc\nexport FOO=1\n")
	if err := os.WriteFile(bashrc, original, 0o644); err != nil { // #nosec G306 -- test fixture.
		t.Fatalf("write .bashrc: %v", err)
	}
	// Hub, harness, routing, alias (default), service, apply.
	deps.In = strings.NewReader("\n\n\n\n\n\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("first run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Install the claude alias") || !strings.Contains(stdout, bashrc) {
		t.Errorf("stdout = %q, want alias prompt/preview naming %s", stdout, bashrc)
	}
	installed, err := os.ReadFile(bashrc) //nolint:gosec // test fixture path.
	if err != nil {
		t.Fatalf("read .bashrc: %v", err)
	}
	if !bytes.Contains(installed, []byte("# >>> crucible >>>\nalias claude='crucible run claude'\n# <<< crucible <<<\n")) {
		t.Errorf(".bashrc = %q, want plain alias block", installed)
	}
	if bytes.Contains(installed, []byte("$-")) {
		t.Errorf(".bashrc has an interactive guard:\n%s", installed)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if !answers.ClaudeAlias {
		t.Error("answers.ClaudeAlias = false after installing alias")
	}

	// Mark Claude Code, answer no to keeping it set up, apply.
	deps.In = strings.NewReader("\x1b[B\x1b[B \nn\n\n")
	code, stdout, stderr = runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("untick exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Keep Claude Code set up?") {
		t.Errorf("stdout = %q, want Keep Claude Code wording", stdout)
	}
	if !strings.Contains(stdout, "Remove the claude shell alias from "+bashrc) {
		t.Errorf("stdout = %q, want alias removal preview with %s", stdout, bashrc)
	}
	got, err := os.ReadFile(bashrc) //nolint:gosec // test fixture path.
	if err != nil {
		t.Fatalf("read .bashrc after untick: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("untick did not restore .bashrc byte for byte:\n got %q\nwant %q", got, original)
	}
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.ClaudeAlias {
		t.Error("answers.ClaudeAlias = true after removal")
	}
}

func TestInitClientAliasChoiceKeptOnRerun(t *testing.T) {
	deps := testInitClientDeps(t, "")
	putCrucibleOnPath(t)
	deps.Env.Shell = "/bin/bash"
	bashrc := filepath.Join(deps.Env.Home, ".bashrc")
	original := []byte("# rc\n")
	if err := os.WriteFile(bashrc, original, 0o644); err != nil { // #nosec G306 -- test fixture.
		t.Fatal(err)
	}
	// Hub, harness, routing, alias (n), service, apply.
	deps.In = strings.NewReader("\n\n\nn\n\n\n\n")
	code, _, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	got, _ := os.ReadFile(bashrc) //nolint:gosec // test fixture path.
	if !bytes.Equal(got, original) {
		t.Errorf("declining alias changed .bashrc: %q", got)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatal(err)
	}
	if answers.ClaudeAlias {
		t.Error("answers.ClaudeAlias = true after declining")
	}

	// Keep Claude Code, keep service. The alias question is not asked again.
	deps.In = strings.NewReader("\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stderr = %q", code, stderr)
	}
	if strings.Contains(stdout, "Install the claude alias") {
		t.Errorf("rerun asked the alias question again:\n%s", stdout)
	}
	if !strings.Contains(stdout, "Nothing changed") {
		t.Errorf("rerun stdout = %q, want Nothing changed", stdout)
	}
	got, _ = os.ReadFile(bashrc) //nolint:gosec // test fixture path.
	if !bytes.Equal(got, original) {
		t.Errorf("rerun changed .bashrc: %q", got)
	}
}

func TestInitClientAliasSkipsOtherShells(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	deps.Env.Shell = "/bin/zsh"
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "aliases aren't set up for that shell yet") {
		t.Errorf("stdout = %q, want the non-bash skip notice", stdout)
	}
	if _, err := os.Stat(filepath.Join(deps.Env.Home, ".bashrc")); !os.IsNotExist(err) {
		t.Errorf(".bashrc was created for a zsh user: %v", err)
	}
}

func TestInitClientAliasWarnsWhenCrucibleNotOnPath(t *testing.T) {
	deps := testInitClientDeps(t, "")
	t.Setenv("PATH", t.TempDir())
	deps.Env.Shell = "/bin/bash"
	deps.In = strings.NewReader("\n\n\n\n\n\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "crucible is not on PATH") || !strings.Contains(stdout, deps.Env.BinaryPath) {
		t.Errorf("stdout = %q, want PATH warning naming %s", stdout, deps.Env.BinaryPath)
	}
	if strings.Contains(stdout, "install -m 0755") {
		t.Errorf("stdout = %q, suggested an install into ~/.local/bin although it is not on PATH", stdout)
	}
}

func TestInitClientAliasSuggestsInstallWhenLocalBinOnPath(t *testing.T) {
	deps := testInitClientDeps(t, "")
	localBin := filepath.Join(deps.Env.Home, ".local", "bin")
	t.Setenv("PATH", localBin)
	deps.Env.Shell = "/bin/bash"
	deps.In = strings.NewReader("\n\n\n\n\n\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("init exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	want := "install -m 0755 " + deps.Env.BinaryPath + " ~/.local/bin/crucible"
	if !strings.Contains(stdout, want) {
		t.Errorf("stdout = %q, want the suggested fix %q", stdout, want)
	}
	if _, err := os.Stat(filepath.Join(deps.Env.Home, ".local", "bin", "crucible")); !os.IsNotExist(err) {
		t.Errorf("init client copied the binary itself (err = %v)", err)
	}
}

func TestInitClientOldAnswersAsksAliasOnRerun(t *testing.T) {
	oldAnswers := []byte(`{"hub":"http://localhost:8800","gateway":"http://localhost:8801","relay_port":8803,"claude_harness":true,"claude_hooks":true,"claude_routing":true,"service":true}` + "\n")
	cases := []struct {
		name          string
		input         string
		wantInstalled bool
	}{
		{name: "accept", input: "\ny\n\n\n", wantInstalled: true},
		{name: "decline", input: "\nn\n\n\n", wantInstalled: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := testInitClientDeps(t, "\n\n\n\n\n\n")
			putCrucibleOnPath(t)
			if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
				t.Fatalf("setup exit = %d; stderr = %q", code, stderr)
			}
			// Simulate an answers.json written before the alias question existed.
			if err := os.WriteFile(answersPathFor(t), oldAnswers, 0o600); err != nil {
				t.Fatalf("write old answers: %v", err)
			}
			deps.Env.Shell = "/bin/bash"
			bashrc := filepath.Join(deps.Env.Home, ".bashrc")
			original := []byte("# user rc\n")
			if err := os.WriteFile(bashrc, original, 0o644); err != nil { // #nosec G306 -- test fixture.
				t.Fatalf("write .bashrc: %v", err)
			}

			deps.In = strings.NewReader(tc.input)
			code, stdout, stderr := runInitClientCommand(t, deps)
			if code != 0 {
				t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "Install the claude alias") {
				t.Errorf("stdout = %q, want the alias question on an old answers rerun", stdout)
			}
			got, err := os.ReadFile(bashrc) //nolint:gosec // test fixture path.
			if err != nil {
				t.Fatalf("read .bashrc: %v", err)
			}
			var answers clientcfg.Answers
			if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
				t.Fatalf("decode answers: %v", err)
			}
			if !answers.ClaudeAliasAsked {
				t.Error("answers.ClaudeAliasAsked = false after answering the alias question")
			}
			if answers.ClaudeAlias != tc.wantInstalled {
				t.Errorf("answers.ClaudeAlias = %v, want %v", answers.ClaudeAlias, tc.wantInstalled)
			}
			if tc.wantInstalled {
				if !bytes.Contains(got, []byte("alias claude='crucible run claude'")) {
					t.Errorf(".bashrc = %q, want the alias block", got)
				}
				return
			}
			if !bytes.Equal(got, original) {
				t.Errorf("declining the alias changed .bashrc:\n got %q\nwant %q", got, original)
			}

			// The recorded "no" is never asked again unprompted.
			deps.In = strings.NewReader("\n\n")
			code, stdout, stderr = runInitClientCommand(t, deps)
			if code != 0 {
				t.Fatalf("second rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
			}
			if strings.Contains(stdout, "Install the claude alias") {
				t.Errorf("second rerun asked the alias question again:\n%s", stdout)
			}
			if !strings.Contains(stdout, "Nothing changed") {
				t.Errorf("second rerun stdout = %q, want Nothing changed", stdout)
			}
		})
	}
}

func TestInitClientNoAliasFlagRemovesAliasByteForByte(t *testing.T) {
	deps := testInitClientDeps(t, "")
	putCrucibleOnPath(t)
	deps.Env.Shell = "/bin/bash"
	bashrc := filepath.Join(deps.Env.Home, ".bashrc")
	original := []byte("# user rc\nexport FOO=1\n")
	if err := os.WriteFile(bashrc, original, 0o644); err != nil { // #nosec G306 -- test fixture.
		t.Fatalf("write .bashrc: %v", err)
	}
	deps.In = strings.NewReader("\n\n\n\n\n\n\n")
	if code, stdout, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !bytes.Contains(readFileOrEmpty(t, bashrc), []byte("alias claude='crucible run claude'")) {
		t.Fatal("first run did not install the alias")
	}

	code, _, stderr := runInitClientCommand(t, deps, "--no-alias", "--yes")
	if code != 0 {
		t.Fatalf("--no-alias exit = %d; stderr = %q", code, stderr)
	}
	if got := readFileOrEmpty(t, bashrc); !bytes.Equal(got, original) {
		t.Errorf("--no-alias did not restore .bashrc byte for byte:\n got %q\nwant %q", got, original)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatalf("decode answers: %v", err)
	}
	if answers.ClaudeAlias || !answers.ClaudeAliasAsked {
		t.Errorf("answers after --no-alias = %+v, want decided false", answers)
	}
}

func TestInitClientRerunChecklistNoMarksAsksNothing(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	deps.In = strings.NewReader("\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Current setup — space to mark for change, Enter to continue") {
		t.Errorf("stdout = %q, want the checklist heading", stdout)
	}
	if !strings.Contains(stdout, "> [ ] Hub") || !strings.Contains(stdout, "  [ ] Service        installed, running") {
		t.Errorf("stdout = %q, want the saved setup rows", stdout)
	}
	if !strings.Contains(stdout, "✓ Nothing changed.") {
		t.Errorf("stdout = %q, want the nothing-changed notice", stdout)
	}
	if strings.Contains(stdout, "[Y/n]") || strings.Contains(stdout, "[y/N]") {
		t.Errorf("no-op rerun asked a question:\n%s", stdout)
	}
}

func TestInitClientServiceNoKeepsServiceForRouting(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	// Mark the service row and answer n to the service question.
	deps.In = strings.NewReader(strings.Repeat("\x1b[B", 4) + " \nn\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Keep the crucible service installed") {
		t.Errorf("stdout = %q, want Keep service wording", stdout)
	}
	if !strings.Contains(stdout, "the relay needs the crucible service") || !strings.Contains(stdout, "stays on") {
		t.Errorf("stdout = %q, want the routing-needs-service notice", stdout)
	}
	var answers clientcfg.Answers
	if err := json.Unmarshal(readFileOrEmpty(t, answersPathFor(t)), &answers); err != nil {
		t.Fatal(err)
	}
	if !answers.Service {
		t.Errorf("answers.Service = false; routing needs the service kept on: %+v", answers)
	}
}

func TestInitClientRevokedTokenOffersOnlyForcedRePair(t *testing.T) {
	deps := testInitClientDeps(t, "")
	var forces []bool
	deps.Pair = func(ctx context.Context, out io.Writer, hub string, force bool) (clientcfg.Config, error) {
		forces = append(forces, force)
		return fakePair(ctx, out, hub, force)
	}
	code, _, stderr := runInitClientCommand(t, deps, "--yes", "--hub", "http://localhost:8800")
	if code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	if len(forces) != 1 || forces[0] {
		t.Fatalf("initial pairing forces = %v, want [false]", forces)
	}

	deps.TokenCheck = func(context.Context, clientcfg.Config) error { return errTokenRevoked }
	// The revoked pairing row starts marked; Enter continues and confirms
	// the usual preview.
	deps.In = strings.NewReader("\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("revoked rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "token revoked on the hub") {
		t.Errorf("stdout = %q, want the revoked-token row problem", stdout)
	}
	if !strings.Contains(stdout, "[x] Pairing") {
		t.Errorf("stdout = %q, want pairing marked by default", stdout)
	}
	if !strings.Contains(stdout, "Pair this machine with the hub.") {
		t.Errorf("stdout = %q, want the pairing preview line", stdout)
	}
	if len(forces) != 2 || !forces[1] {
		t.Fatalf("re-pair forces = %v, want second pairing forced", forces)
	}
	var cfg clientcfg.Config
	if err := json.Unmarshal(readFileOrEmpty(t, configPathFor(t)), &cfg); err != nil {
		t.Fatalf("decode client.json: %v", err)
	}
	if cfg.Gateway != "http://localhost:8801" || cfg.RelayPort != 8803 {
		t.Errorf("client.json lost gateway/relay_port after re-pair: %+v", cfg)
	}
}

func TestDoctorRevokedTokenMessage(t *testing.T) {
	relaySrv := httptest.NewServer(http.HandlerFunc(writeDoctorRecordingOK))
	defer relaySrv.Close()
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/events" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hubSrv.Close()
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer directSrv.Close()

	deps := doctorTestDeps(t, relaySrv.URL, hubSrv.URL, directSrv.URL, true)
	code, stdout := runDoctorCommand(t, deps)
	if code != 1 {
		t.Fatalf("doctor = %d, want 1\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "✗ pairing") || !strings.Contains(stdout, clientcfg.RevokedTokenMessage) {
		t.Errorf("doctor output = %q, want pairing rejected with %q", stdout, clientcfg.RevokedTokenMessage)
	}
}
