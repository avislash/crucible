package clientcfg

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAnswersRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	want := Answers{
		Hub:           "http://localhost:8800",
		Gateway:       "http://localhost:8801",
		RelayPort:     8803,
		ClaudeHarness: true,
		ClaudeHooks:   true,
		ClaudeRouting: true,
		Service:       true,
	}
	if err := SaveAnswers(want); err != nil {
		t.Fatalf("SaveAnswers: %v", err)
	}
	path, err := AnswersPath()
	if err != nil {
		t.Fatalf("AnswersPath: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat answers: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("answers mode = %04o, want 0600", perm)
	}

	got, err := LoadAnswers()
	if err != nil {
		t.Fatalf("LoadAnswers: %v", err)
	}
	if got != want {
		t.Errorf("LoadAnswers = %+v, want %+v", got, want)
	}
}

func TestLoadAnswersMissing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := LoadAnswers(); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("LoadAnswers = %v, want ErrNotConfigured", err)
	}
}

func TestAnswersRejectInvalidValues(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	cases := []Answers{
		{Gateway: "http://hub.example:8801"},
		{Gateway: "ftp://localhost:8801"},
		{Gateway: "http://localhost:8801/base"},
		{RelayPort: 70000},
	}
	for _, answers := range cases {
		if err := SaveAnswers(answers); err == nil {
			t.Errorf("SaveAnswers(%+v) accepted an invalid value", answers)
		}
	}
}

func TestConfigGatewayAndRelayPort(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	cfg := Config{
		Hub:        "http://localhost:8800",
		Name:       "laptop",
		TokenStore: StoreFile,
		Gateway:    "http://localhost:8801",
		RelayPort:  8803,
	}
	if err := Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Gateway != cfg.Gateway || got.RelayPort != cfg.RelayPort {
		t.Errorf("Load = %+v, want gateway %q and relay port %d", got, cfg.Gateway, cfg.RelayPort)
	}
	if got.Hub != cfg.Hub {
		t.Errorf("hub = %q, want %q", got.Hub, cfg.Hub)
	}

	if err := Save(Config{Hub: "http://localhost:8800", Gateway: "http://hub.example:8801"}); err == nil {
		t.Error("Save accepted plain http for a non-loopback gateway")
	}
	if err := Save(Config{Hub: "http://localhost:8800", Gateway: "http://localhost:8801/base"}); err == nil {
		t.Error("Save accepted a gateway path")
	}
	if err := Save(Config{Hub: "http://localhost:8800", RelayPort: 0}); err != nil {
		t.Errorf("Save rejected relay port 0 (not configured): %v", err)
	}
}

func TestAnswersPathUnderConfigDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	path, err := AnswersPath()
	if err != nil {
		t.Fatalf("AnswersPath: %v", err)
	}
	if want := filepath.Join(dir, "crucible", "answers.json"); path != want {
		t.Errorf("AnswersPath = %q, want %q", path, want)
	}
}

func TestLoadAnswersOldFileWithoutAliasDecision(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := AnswersPath()
	if err != nil {
		t.Fatalf("AnswersPath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	old := `{"hub":"http://localhost:8800","gateway":"http://localhost:8801","relay_port":8803,"claude_harness":true,"claude_hooks":true,"claude_routing":true,"service":true}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatalf("write old answers: %v", err)
	}

	got, err := LoadAnswers()
	if err != nil {
		t.Fatalf("LoadAnswers: %v", err)
	}
	want := Answers{
		Hub:           "http://localhost:8800",
		Gateway:       "http://localhost:8801",
		RelayPort:     8803,
		ClaudeHarness: true,
		ClaudeHooks:   true,
		ClaudeRouting: true,
		Service:       true,
	}
	if got != want {
		t.Errorf("LoadAnswers = %+v, want %+v", got, want)
	}
	if got.ClaudeAlias {
		t.Error("old answers file without claude_alias loaded ClaudeAlias = true")
	}
	if got.ClaudeAliasAsked {
		t.Error("old answers file without claude_alias_asked loaded ClaudeAliasAsked = true")
	}
}

func TestAnswersAliasDecisionRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	want := Answers{ClaudeAlias: false, ClaudeAliasAsked: true}
	if err := SaveAnswers(want); err != nil {
		t.Fatalf("SaveAnswers: %v", err)
	}
	got, err := LoadAnswers()
	if err != nil {
		t.Fatalf("LoadAnswers: %v", err)
	}
	if got != want {
		t.Errorf("LoadAnswers = %+v, want %+v", got, want)
	}
}
