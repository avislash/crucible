package clientcfg

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigTerminalSettingAndDefault(t *testing.T) {
	useTempConfig(t)

	// A missing key means on (opt-out), so existing installs keep working.
	if err := Save(Config{Hub: "http://localhost:8800", Name: "laptop", TokenStore: StoreFile}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Terminal != "" || !cfg.TerminalEnabled() {
		t.Errorf("missing terminal key loaded as %q (enabled=%v), want on", cfg.Terminal, cfg.TerminalEnabled())
	}
	// The raw file really omits the key when Terminal is empty.
	path, pathErr := ConfigPath()
	if pathErr != nil {
		t.Fatalf("ConfigPath: %v", pathErr)
	}
	raw, readErr := os.ReadFile(path) // #nosec G304 -- path is the test's own config file.
	if readErr != nil {
		t.Fatalf("read client.json: %v", readErr)
	}
	if strings.Contains(string(raw), "\"terminal\"") {
		t.Errorf("empty terminal setting wrote a key: %s", raw)
	}

	// Explicit on/off round trips.
	for _, tc := range []struct {
		value   string
		enabled bool
	}{
		{TerminalOn, true},
		{TerminalOff, false},
	} {
		if err := Save(Config{Hub: "http://localhost:8800", Name: "laptop", TokenStore: StoreFile, Terminal: tc.value}); err != nil {
			t.Fatalf("Save(%s): %v", tc.value, err)
		}
		got, loadErr := Load()
		if loadErr != nil {
			t.Fatalf("Load(%s): %v", tc.value, loadErr)
		}
		if got.Terminal != tc.value || got.TerminalEnabled() != tc.enabled {
			t.Errorf("Load(%s) = terminal %q enabled %v, want %q enabled %v", tc.value, got.Terminal, got.TerminalEnabled(), tc.value, tc.enabled)
		}
	}

	// Unknown values are rejected on save, marshal and load.
	bad := Config{Hub: "http://localhost:8800", Name: "laptop", TokenStore: StoreFile, Terminal: "maybe"}
	if err := Save(bad); err == nil {
		t.Error("Save accepted an unknown terminal setting")
	}
	if _, err := MarshalConfig(bad); err == nil {
		t.Error("MarshalConfig accepted an unknown terminal setting")
	}
	path, pathErr = ConfigPath()
	if pathErr != nil {
		t.Fatalf("ConfigPath: %v", pathErr)
	}
	if err := os.WriteFile(path, []byte(`{"hub":"http://localhost:8800","name":"laptop","token_store":"file","terminal":"maybe"}`), 0o600); err != nil {
		t.Fatalf("write invalid client.json: %v", err)
	}
	if _, err := Load(); err == nil {
		t.Error("Load accepted an unknown terminal setting")
	}
}

func TestSetTerminalPreservesOtherFields(t *testing.T) {
	useTempConfig(t)
	if err := Save(Config{
		Hub:        "http://localhost:8800",
		Name:       "laptop",
		TokenStore: StoreFile,
		Gateway:    "http://localhost:8801",
		RelayPort:  8803,
		Terminal:   TerminalOff,
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	path, err := ConfigPath()
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- path is the test's own config file.
	if err != nil {
		t.Fatalf("read client.json: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode client.json: %v", err)
	}
	obj["future_field"] = json.RawMessage(`"keep-me"`)
	raw, _ = json.Marshal(obj)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write client.json: %v", err)
	}

	if err := SetTerminal(true); err != nil {
		t.Fatalf("SetTerminal(true): %v", err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Terminal != TerminalOn || !cfg.TerminalEnabled() {
		t.Errorf("after SetTerminal(true) terminal = %q, want on", cfg.Terminal)
	}
	if cfg.Gateway != "http://localhost:8801" || cfg.RelayPort != 8803 || cfg.Name != "laptop" {
		t.Errorf("SetTerminal dropped other fields: %+v", cfg)
	}
	raw, err = os.ReadFile(path) // #nosec G304 -- path is the test's own config file.
	if err != nil {
		t.Fatalf("read client.json: %v", err)
	}
	obj = map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode client.json: %v", err)
	}
	if string(obj["future_field"]) != `"keep-me"` {
		t.Errorf("SetTerminal dropped unknown future_field: %s", raw)
	}

	if err := SetTerminal(false); err != nil {
		t.Fatalf("SetTerminal(false): %v", err)
	}
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Terminal != TerminalOff || cfg.TerminalEnabled() {
		t.Errorf("after SetTerminal(false) terminal = %q, want off", cfg.Terminal)
	}
}

func TestSetTerminalNotConfigured(t *testing.T) {
	useTempConfig(t)
	if err := SetTerminal(true); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("SetTerminal without client.json = %v, want ErrNotConfigured", err)
	}
	dir := mustDir(t)
	if _, statErr := os.Stat(filepath.Join(dir, "client.json")); !os.IsNotExist(statErr) {
		t.Errorf("SetTerminal created client.json: %v", statErr)
	}
}
