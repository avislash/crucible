package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/avislash/crucible/internal/clientcfg"
)

func loadClientConfig(t *testing.T) clientcfg.Config {
	t.Helper()
	var cfg clientcfg.Config
	if err := json.Unmarshal(readFileOrEmpty(t, configPathFor(t)), &cfg); err != nil {
		t.Fatalf("decode client.json: %v", err)
	}
	return cfg
}

func TestInitClientFirstRunTerminalDefaultsOn(t *testing.T) {
	t.Run("enter means on", func(t *testing.T) {
		deps := testInitClientDeps(t, "\n\n\n\n\n\n")
		code, stdout, stderr := runInitClientCommand(t, deps)
		if code != 0 {
			t.Fatalf("init client exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "Allow browser terminal access from the hub? [Y/n]") {
			t.Errorf("stdout = %q, want the terminal question defaulting to yes", stdout)
		}
		cfg := loadClientConfig(t)
		if cfg.Terminal != clientcfg.TerminalOn || !cfg.TerminalEnabled() {
			t.Errorf("client.json terminal = %q, want on", cfg.Terminal)
		}
	})

	t.Run("n writes off", func(t *testing.T) {
		deps := testInitClientDeps(t, "\n\n\n\nn\n\n")
		code, stdout, stderr := runInitClientCommand(t, deps)
		if code != 0 {
			t.Fatalf("init client exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "Allow browser terminal access from the hub? [Y/n]") {
			t.Errorf("stdout = %q, want the terminal question", stdout)
		}
		cfg := loadClientConfig(t)
		if cfg.Terminal != clientcfg.TerminalOff || cfg.TerminalEnabled() {
			t.Errorf("client.json terminal = %q, want off", cfg.Terminal)
		}
	})
}

func TestInitClientRerunChecklistTerminalRow(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}

	// Mark the terminal row (row 5 without an alias row), answer no, apply.
	deps.In = strings.NewReader(strings.Repeat("\x1b[B", 5) + " \nn\n\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Browser terminal access from the hub on") {
		t.Errorf("rerun checklist missing terminal row:\n%s", stdout)
	}
	if !strings.Contains(stdout, "Allow browser terminal access from the hub? [Y/n]") {
		t.Errorf("rerun did not ask the terminal question when marked:\n%s", stdout)
	}
	if cfg := loadClientConfig(t); cfg.Terminal != clientcfg.TerminalOff || cfg.TerminalEnabled() {
		t.Errorf("client.json terminal after rerun = %q, want off", cfg.Terminal)
	}

	// The next rerun shows off and keeps it without asking.
	deps.In = strings.NewReader("\n")
	code, stdout, stderr = runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("second rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Browser terminal access from the hub off") {
		t.Errorf("rerun checklist did not show terminal off:\n%s", stdout)
	}
	if strings.Contains(stdout, "Allow browser terminal access from the hub?") {
		t.Errorf("no-op rerun asked the terminal question again:\n%s", stdout)
	}
	if !strings.Contains(stdout, "Nothing changed") {
		t.Errorf("no-op rerun stdout = %q, want Nothing changed", stdout)
	}

	// Mark the row again and answer yes to turn it back on (default off).
	deps.In = strings.NewReader(strings.Repeat("\x1b[B", 5) + " \ny\n\n")
	code, stdout, stderr = runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("third rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Allow browser terminal access from the hub? [y/N]") {
		t.Errorf("rerun did not show the off default when marked:\n%s", stdout)
	}
	if cfg := loadClientConfig(t); cfg.Terminal != clientcfg.TerminalOn || !cfg.TerminalEnabled() {
		t.Errorf("client.json terminal after turning it on = %q, want on", cfg.Terminal)
	}
}

func TestInitClientRerunMissingTerminalKeyKeepsOnWithoutQuestion(t *testing.T) {
	deps := testInitClientDeps(t, "\n\n\n\n\n\n")
	if code, _, stderr := runInitClientCommand(t, deps); code != 0 {
		t.Fatalf("first run exit = %d; stderr = %q", code, stderr)
	}
	// Rewrite client.json as an existing install with no terminal key.
	if err := clientcfg.Save(clientcfg.Config{
		Hub:        "http://localhost:8800",
		Name:       "test-machine",
		TokenStore: clientcfg.StoreFile,
		Gateway:    "http://localhost:8801",
		RelayPort:  8803,
	}); err != nil {
		t.Fatalf("save old client.json: %v", err)
	}

	deps.In = strings.NewReader("\n")
	code, stdout, stderr := runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if strings.Contains(stdout, "Allow browser terminal access from the hub?") {
		t.Errorf("rerun asked about a missing terminal key:\n%s", stdout)
	}
	if !strings.Contains(stdout, "Browser terminal access from the hub on") {
		t.Errorf("rerun checklist did not show terminal on for a missing key:\n%s", stdout)
	}
	if !strings.Contains(stdout, "Nothing changed") {
		t.Errorf("rerun stdout = %q, want Nothing changed", stdout)
	}
	cfg := loadClientConfig(t)
	if cfg.Terminal != "" || !cfg.TerminalEnabled() {
		t.Errorf("missing terminal key after rerun = %q (enabled=%v), want missing and on", cfg.Terminal, cfg.TerminalEnabled())
	}

	// Marking the row can still turn it off.
	deps.In = strings.NewReader(strings.Repeat("\x1b[B", 5) + " \nn\n\n")
	code, stdout, stderr = runInitClientCommand(t, deps)
	if code != 0 {
		t.Fatalf("marked rerun exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Allow browser terminal access from the hub? [Y/n]") {
		t.Errorf("marked rerun did not ask with the on default:\n%s", stdout)
	}
	if cfg := loadClientConfig(t); cfg.Terminal != clientcfg.TerminalOff || cfg.TerminalEnabled() {
		t.Errorf("client.json terminal after marking off = %q, want off", cfg.Terminal)
	}
}
