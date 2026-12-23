package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/avislash/crucible/internal/clientcfg"
)

func TestHarnessAddUsesSavedRoutingAnswer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	if err := clientcfg.SaveAnswers(clientcfg.Answers{
		Hub:           "http://localhost:8800",
		Gateway:       "http://localhost:8801",
		RelayPort:     8803,
		ClaudeHarness: true,
		ClaudeHooks:   true,
		ClaudeRouting: true,
		Service:       true,
	}); err != nil {
		t.Fatalf("SaveAnswers: %v", err)
	}

	path := defaultSettingsPath(home)
	original := []byte(`{"model":"opus"}` + "\n")
	writeTestSettings(t, path, original, 0o600)
	deps := testHarnessDeps(home)
	writeTestUnitFiles(t, deps.Env, 8803)

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)
	if !bytes.Contains(installed, []byte("hook >/dev/null 2>&1 || true")) {
		t.Errorf("add did not install hooks:\n%s", installed)
	}
	if !bytes.Contains(installed, []byte(`"HTTPS_PROXY": "http://127.0.0.1:8803"`)) {
		t.Errorf("add did not use the saved routing answer:\n%s", installed)
	}
	if !bytes.Contains(installed, []byte(`"NODE_EXTRA_CA_CERTS": "`+deps.Env.CACertPath()+`"`)) {
		t.Errorf("add did not write the absolute CA path:\n%s", installed)
	}

	code, _, stderr = runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes")
	if code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("remove did not restore the original bytes:\n got %q\nwant %q", got, original)
	}
}

func TestHarnessAddWithoutSavedAnswersInstallsHooksOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	path := defaultSettingsPath(home)
	original := []byte(`{"model":"opus"}` + "\n")
	writeTestSettings(t, path, original, 0o600)
	deps := testHarnessDeps(home)

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)
	if bytes.Contains(installed, []byte("ANTHROPIC_BASE_URL")) {
		t.Errorf("add routed model traffic without a saved answer:\n%s", installed)
	}
}

func TestHarnessAddRemovesRouteWhenSavedAnswerIsOff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	if err := clientcfg.SaveAnswers(clientcfg.Answers{
		Gateway:       "http://localhost:8801",
		RelayPort:     8803,
		ClaudeRouting: false,
	}); err != nil {
		t.Fatalf("SaveAnswers: %v", err)
	}

	path := defaultSettingsPath(home)
	original := []byte(`{"model":"opus"}` + "\n")
	writeTestSettings(t, path, original, 0o600)
	deps := testHarnessDeps(home)
	writeTestUnitFiles(t, deps.Env, 8803)

	// First add with routing on, then add again with the saved answer off.
	onAnswers := clientcfg.Answers{
		Gateway:       "http://localhost:8801",
		RelayPort:     8803,
		ClaudeRouting: true,
	}
	if err := clientcfg.SaveAnswers(onAnswers); err != nil {
		t.Fatalf("SaveAnswers on: %v", err)
	}
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("first add exit = %d; stderr = %q", code, stderr)
	}

	offAnswers := onAnswers
	offAnswers.ClaudeRouting = false
	if err := clientcfg.SaveAnswers(offAnswers); err != nil {
		t.Fatalf("SaveAnswers off: %v", err)
	}
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("second add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)
	if bytes.Contains(installed, []byte("ANTHROPIC_BASE_URL")) {
		t.Errorf("add with routing off left the base URL:\n%s", installed)
	}
	if !bytes.Contains(installed, []byte("hook >/dev/null 2>&1 || true")) {
		t.Errorf("add with routing off removed the hooks:\n%s", installed)
	}

	if _, err := os.Stat(filepath.Join(deps.Env.ConfigDir(), "harnesses.json")); err != nil {
		t.Errorf("harness state missing: %v", err)
	}
}
