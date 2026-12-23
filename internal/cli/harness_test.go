package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/unit"
)

func testHarnessDeps(home string) harnessDeps {
	return harnessDeps{
		Env: harness.Env{
			Home:                 home,
			BinaryPath:           filepath.Join(home, "bin", "crucible"),
			AllowTemporaryBinary: true, // Test homes live under os.TempDir().
		},
		Stdin:           strings.NewReader(""),
		StdinIsTerminal: true,
		Now: func() time.Time {
			return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		},
		Platform:  unit.Linux,
		Manager:   &fakeManager{platform: unit.Linux, active: true},
		RelayTest: func(context.Context, string) error { return nil },
	}
}

func runHarnessCommand(t *testing.T, deps harnessDeps, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := &cobra.Command{Use: "crucible", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.AddCommand(buildHarnessCommand(&out, &errOut, func() harnessDeps { return deps }))
	root.SetArgs(args)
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

func writeTestSettings(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, data, mode); err != nil { // #nosec G306 -- test fixture mode is explicit.
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func readTestSettings(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test fixture path.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func defaultSettingsPath(home string) string {
	return filepath.Join(home, ".claude", "settings.json")
}

func TestHarnessAddRemoveRoundTripCLI(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	original := []byte(`{
  "model": "opus",
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "user-audit.sh"}]}
    ]
  },
  "env": {"EDITOR": "vim"}
}
`)
	writeTestSettings(t, path, original, 0o640)
	deps := testHarnessDeps(home)

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "hooks installed") {
		t.Errorf("add stdout = %q, want it to mention the installation", stdout)
	}
	installed := readTestSettings(t, path)
	if !bytes.Contains(installed, []byte("hook >/dev/null 2>&1 || true")) {
		t.Fatalf("installed file has no hook command:\n%s", installed)
	}
	statePath := filepath.Join(home, ".config", "crucible", "harnesses.json")
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state file missing: %v", err)
	}

	code, stdout, stderr = runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes")
	if code != 0 {
		t.Fatalf("remove exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("round trip changed the file:\n got %q\nwant %q", got, original)
	}

	var state struct {
		Harnesses map[string]json.RawMessage `json:"harnesses"`
	}
	if data := readTestSettings(t, statePath); len(data) > 0 {
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatalf("parse state: %v", err)
		}
		if len(state.Harnesses) != 0 {
			t.Errorf("state still records harnesses after remove: %v", state.Harnesses)
		}
	}
}

func TestHarnessAddWithFileFlag(t *testing.T) {
	home := t.TempDir()
	projectSettings := filepath.Join(home, "project", ".claude", "settings.local.json")
	original := []byte("{}\n")
	writeTestSettings(t, projectSettings, original, 0o600)
	deps := testHarnessDeps(home)

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--file", projectSettings, "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if _, err := os.Stat(defaultSettingsPath(home)); !os.IsNotExist(err) {
		t.Errorf("add --file created the default settings file (err = %v)", err)
	}
	if !bytes.Contains(readTestSettings(t, projectSettings), []byte("hook >/dev/null 2>&1 || true")) {
		t.Error("the --file target was not installed")
	}

	// Use a different binary path for list so the target is out of date and the
	// suggested command includes --file.
	outOfDate := deps
	outOfDate.Env.BinaryPath = filepath.Join(home, "other", "crucible")
	code, stdout, stderr := runHarnessCommand(t, outOfDate, "harness", "list")
	if code != 0 {
		t.Fatalf("list exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, projectSettings) || !strings.Contains(stdout, "--file") {
		t.Errorf("list output = %q, want the --file target and its command", stdout)
	}
	if !strings.Contains(stdout, "out of date") {
		t.Errorf("list output = %q, want out of date", stdout)
	}

	code, _, stderr = runHarnessCommand(t, deps, "harness", "remove", "claude", "--file", projectSettings, "--yes")
	if code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}
	if got := readTestSettings(t, projectSettings); !bytes.Equal(got, original) {
		t.Errorf("--file round trip changed the file: %q", got)
	}
}

func TestHarnessMultipleTargets(t *testing.T) {
	home := t.TempDir()
	defaultPath := defaultSettingsPath(home)
	projectPath := filepath.Join(home, "project", ".claude", "settings.local.json")
	writeTestSettings(t, defaultPath, []byte("{}\n"), 0o600)
	writeTestSettings(t, projectPath, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("global add exit = %d; stderr = %q", code, stderr)
	}
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--file", projectPath, "--yes"); code != 0 {
		t.Fatalf("local add exit = %d; stderr = %q", code, stderr)
	}

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "list", "--json")
	if code != 0 {
		t.Fatalf("list exit = %d; stderr = %q", code, stderr)
	}
	var got listOutput
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("parse list JSON: %v", err)
	}
	if len(got.Harnesses) != 1 || len(got.Harnesses[0].Targets) != 2 {
		t.Fatalf("list JSON = %+v, want two targets", got)
	}

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--file", projectPath, "--yes"); code != 0 {
		t.Fatalf("local remove exit = %d; stderr = %q", code, stderr)
	}
	if got := readTestSettings(t, projectPath); string(got) != "{}\n" {
		t.Errorf("local target was not restored: %q", got)
	}
	if !bytes.Contains(readTestSettings(t, defaultPath), []byte("hook >/dev/null 2>&1 || true")) {
		t.Error("removing the local target also removed the global one")
	}
}

func TestHarnessDryRunWritesNothing(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	original := []byte("{}\n")
	writeTestSettings(t, path, original, 0o600)
	deps := testHarnessDeps(home)
	deps.StdinIsTerminal = false

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run add exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "+++") || !strings.Contains(stdout, "Dry run") {
		t.Errorf("dry-run add stdout = %q, want a diff and a dry-run notice", stdout)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("dry-run add changed the settings file: %q", got)
	}
	configDir := filepath.Join(home, ".config", "crucible")
	if _, err := os.Stat(configDir); !os.IsNotExist(err) {
		t.Errorf("dry-run add created the config folder (err = %v)", err)
	}

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)
	stateBefore := readTestSettings(t, filepath.Join(configDir, "harnesses.json"))

	code, stdout, stderr = runHarnessCommand(t, deps, "harness", "remove", "claude", "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run remove exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "---") || !strings.Contains(stdout, "Dry run") {
		t.Errorf("dry-run remove stdout = %q, want a diff and a dry-run notice", stdout)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, installed) {
		t.Error("dry-run remove changed the settings file")
	}
	if got := readTestSettings(t, filepath.Join(configDir, "harnesses.json")); !bytes.Equal(got, stateBefore) {
		t.Error("dry-run remove changed the state file")
	}
}

func TestHarnessNonTerminalRefusal(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	original := []byte("{}\n")
	writeTestSettings(t, path, original, 0o600)
	deps := testHarnessDeps(home)
	deps.StdinIsTerminal = false

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude")
	if code != 1 {
		t.Fatalf("add without --yes exit = %d, want 1", code)
	}
	if !strings.Contains(stderr, "terminal on stdin") {
		t.Errorf("stderr = %q, want the non-terminal refusal", stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("refused add changed the file: %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "crucible")); !os.IsNotExist(err) {
		t.Errorf("refused add created the config folder (err = %v)", err)
	}

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)
	stateBefore := readTestSettings(t, filepath.Join(home, ".config", "crucible", "harnesses.json"))

	code, _, stderr = runHarnessCommand(t, deps, "harness", "remove", "claude")
	if code != 1 {
		t.Fatalf("remove without --yes exit = %d, want 1", code)
	}
	if !strings.Contains(stderr, "terminal on stdin") {
		t.Errorf("stderr = %q, want the non-terminal refusal", stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, installed) {
		t.Error("refused remove changed the settings file")
	}
	if got := readTestSettings(t, filepath.Join(home, ".config", "crucible", "harnesses.json")); !bytes.Equal(got, stateBefore) {
		t.Error("refused remove changed the state file")
	}
}

// editBeforeAnswer changes the settings file when the confirmation prompt
// reads stdin, simulating a file edited between preview and apply.
type editBeforeAnswer struct {
	path string
	data []byte
	done bool
}

func (r *editBeforeAnswer) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	if err := os.WriteFile(r.path, r.data, 0o600); err != nil { // #nosec G306 -- test fixture is private.
		return 0, err
	}
	return copy(p, "y\n"), nil
}

func TestHarnessFileChangedBetweenPreviewAndApply(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)

	edited := []byte("{\"changed\": true}\n")
	deps := testHarnessDeps(home)
	deps.Stdin = &editBeforeAnswer{path: path, data: edited}

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude")
	if code != 1 {
		t.Fatalf("add exit = %d, want 1", code)
	}
	if !strings.Contains(stderr, "changed since the preview") {
		t.Errorf("stderr = %q, want the staleness refusal", stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, edited) {
		t.Errorf("the edited file was overwritten: %q", got)
	}
	// The lock file may exist, but no state is saved.
	if _, err := os.Stat(filepath.Join(home, ".config", "crucible", "harnesses.json")); !os.IsNotExist(err) {
		t.Errorf("refused add saved state (err = %v)", err)
	}

	if code, _, stderr := runHarnessCommand(t, testHarnessDeps(home), "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	stateBefore := readTestSettings(t, filepath.Join(home, ".config", "crucible", "harnesses.json"))
	editedAgain := []byte("{\"changed\": \"again\"}\n")
	deps = testHarnessDeps(home)
	deps.Stdin = &editBeforeAnswer{path: path, data: editedAgain}

	code, _, stderr = runHarnessCommand(t, deps, "harness", "remove", "claude")
	if code != 1 {
		t.Fatalf("remove exit = %d, want 1", code)
	}
	if !strings.Contains(stderr, "changed since the preview") {
		t.Errorf("stderr = %q, want the staleness refusal", stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, editedAgain) {
		t.Errorf("the edited file was overwritten: %q", got)
	}
	if got := readTestSettings(t, filepath.Join(home, ".config", "crucible", "harnesses.json")); !bytes.Equal(got, stateBefore) {
		t.Error("refused remove changed the state file")
	}
}

func TestHarnessFileModes(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)

	t.Run("new settings file", func(t *testing.T) {
		home := t.TempDir()
		path := defaultSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		deps := testHarnessDeps(home)

		if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
			t.Fatalf("add exit = %d; stderr = %q", code, stderr)
		}
		assertMode(t, path, 0o600)
		assertMode(t, filepath.Join(home, ".config", "crucible"), 0o700)
		assertMode(t, filepath.Join(home, ".config", "crucible", "harnesses.json"), 0o600)
	})

	t.Run("existing settings file", func(t *testing.T) {
		home := t.TempDir()
		path := defaultSettingsPath(home)
		writeTestSettings(t, path, []byte("{}\n"), 0o640)
		deps := testHarnessDeps(home)

		if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
			t.Fatalf("add exit = %d; stderr = %q", code, stderr)
		}
		assertMode(t, path, 0o640)
	})

	t.Run("missing parent folder", func(t *testing.T) {
		home := t.TempDir()
		path := defaultSettingsPath(home)
		deps := testHarnessDeps(home)

		if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
			t.Fatalf("add exit = %d; stderr = %q", code, stderr)
		}
		assertMode(t, path, 0o600)
	})
}

func TestHarnessInvalidSettingsCLI(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"invalid JSON", `{"hooks": }`, "line 1, column"},
		{"wrong-typed hooks", `{"hooks": []}`, `"hooks" is an array`},
		{"wrong-typed event", `{"hooks": {"PreToolUse": {}}}`, "hooks.PreToolUse is an object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			path := defaultSettingsPath(home)
			writeTestSettings(t, path, []byte(tt.content), 0o600)
			deps := testHarnessDeps(home)

			code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
			if code != 1 {
				t.Fatalf("exit = %d, want 1; stderr = %q", code, stderr)
			}
			if !strings.Contains(stderr, tt.want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tt.want)
			}
			if got := readTestSettings(t, path); string(got) != tt.content {
				t.Errorf("the file was modified: %q", got)
			}
			if _, err := os.Stat(filepath.Join(home, ".config", "crucible")); !os.IsNotExist(err) {
				t.Errorf("a failed add created the config folder (err = %v)", err)
			}
		})
	}
}

func TestHarnessDoesNotTouchShellFiles(t *testing.T) {
	home := t.TempDir()
	shellFiles := []string{".bashrc", ".zshrc", ".profile"}
	oldTime := time.Unix(1_600_000_000, 0)
	for _, name := range shellFiles {
		path := filepath.Join(home, name)
		if err := os.WriteFile(path, []byte("# "+name+"\n"), 0o644); err != nil { // #nosec G306 -- test fixture.
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(path, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	configDir := filepath.Join(home, ".config", "crucible")
	before := snapshotHome(t, home, path, configDir)

	deps := testHarnessDeps(home)
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes"); code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}

	for _, name := range shellFiles {
		shellPath := filepath.Join(home, name)
		if got := readTestSettings(t, shellPath); string(got) != "# "+name+"\n" {
			t.Errorf("%s content changed: %q", name, got)
		}
		info, err := os.Stat(shellPath)
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if !info.ModTime().Equal(oldTime) {
			t.Errorf("%s mtime changed to %v, want %v", name, info.ModTime(), oldTime)
		}
	}

	after := snapshotHome(t, home, path, configDir)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("files outside the target and the config folder changed:\n before %v\n after  %v", before, after)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("mode of %s = %04o, want %04o", path, got, want)
	}
}

type fileState struct {
	content []byte
	modTime time.Time
}

// snapshotHome records every regular file except the target and the config
// folder, so tests can prove nothing else changed.
func snapshotHome(t *testing.T, home, target, configDir string) map[string]fileState {
	t.Helper()
	out := map[string]fileState{}
	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path == configDir {
				return filepath.SkipDir
			}
			return nil
		}
		if path == target {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path) // #nosec G304,G122 -- path comes from the test's temporary home.
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		out[rel] = fileState{content: data, modTime: info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", home, err)
	}
	return out
}

func TestHarnessList(t *testing.T) {
	t.Run("installed and set up", func(t *testing.T) {
		home := t.TempDir()
		path := defaultSettingsPath(home)
		writeTestSettings(t, path, []byte("{}\n"), 0o600)
		deps := testHarnessDeps(home)
		if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
			t.Fatalf("add exit = %d; stderr = %q", code, stderr)
		}

		code, stdout, stderr := runHarnessCommand(t, deps, "harness", "list")
		if code != 0 {
			t.Fatalf("list exit = %d; stderr = %q", code, stderr)
		}
		if !strings.Contains(stdout, "claude  installed") || !strings.Contains(stdout, "set up") {
			t.Errorf("list output = %q, want installed and set up", stdout)
		}

		code, stdout, stderr = runHarnessCommand(t, deps, "harness", "list", "--json")
		if code != 0 {
			t.Fatalf("list --json exit = %d; stderr = %q", code, stderr)
		}
		var got listOutput
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("parse list JSON %q: %v", stdout, err)
		}
		if len(got.Harnesses) != 1 || got.Harnesses[0].Name != "claude" || !got.Harnesses[0].Installed {
			t.Fatalf("list JSON = %+v, want one installed claude", got)
		}
		if len(got.Harnesses[0].Targets) != 1 || got.Harnesses[0].Targets[0].Status != "set up" {
			t.Errorf("targets = %+v, want one set-up target", got.Harnesses[0].Targets)
		}
	})

	t.Run("installed but not set up", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		deps := testHarnessDeps(home)

		code, stdout, stderr := runHarnessCommand(t, deps, "harness", "list")
		if code != 0 {
			t.Fatalf("list exit = %d; stderr = %q", code, stderr)
		}
		if !strings.Contains(stdout, "not set up → crucible harness add claude") {
			t.Errorf("list output = %q, want the not-set-up command", stdout)
		}

		code, stdout, stderr = runHarnessCommand(t, deps, "harness", "list", "--json")
		if code != 0 {
			t.Fatalf("list --json exit = %d; stderr = %q", code, stderr)
		}
		var got listOutput
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("parse list JSON: %v", err)
		}
		if len(got.Harnesses) != 1 || len(got.Harnesses[0].Targets) != 0 || got.Harnesses[0].Command == "" {
			t.Errorf("list JSON = %+v, want no targets and a command", got)
		}
	})

	t.Run("not installed", func(t *testing.T) {
		home := t.TempDir()
		deps := testHarnessDeps(home)
		code, stdout, stderr := runHarnessCommand(t, deps, "harness", "list")
		if code != 0 {
			t.Fatalf("list exit = %d; stderr = %q", code, stderr)
		}
		if !strings.Contains(stdout, "claude  not installed") {
			t.Errorf("list output = %q, want not installed", stdout)
		}
	})

	t.Run("missing, damaged and out of date", func(t *testing.T) {
		home := t.TempDir()
		path := defaultSettingsPath(home)
		original := []byte("{}\n")
		writeTestSettings(t, path, original, 0o600)
		depsA := testHarnessDeps(home)
		if code, _, stderr := runHarnessCommand(t, depsA, "harness", "add", "claude", "--yes"); code != 0 {
			t.Fatalf("add exit = %d; stderr = %q", code, stderr)
		}

		depsB := depsA
		depsB.Env.BinaryPath = filepath.Join(home, "other", "crucible")
		_, stdout, _ := runHarnessCommand(t, depsB, "harness", "list")
		if !strings.Contains(stdout, "out of date") || !strings.Contains(stdout, "crucible harness add claude") {
			t.Errorf("list output = %q, want out of date and a fix command", stdout)
		}

		writeTestSettings(t, path, original, 0o600)
		_, stdout, _ = runHarnessCommand(t, depsA, "harness", "list")
		if !strings.Contains(stdout, "missing") || !strings.Contains(stdout, "crucible harness add claude") {
			t.Errorf("list output = %q, want missing and a fix command", stdout)
		}

		writeTestSettings(t, path, []byte("{"), 0o600)
		_, stdout, _ = runHarnessCommand(t, depsA, "harness", "list")
		if !strings.Contains(stdout, "damaged") || !strings.Contains(stdout, "fix the JSON") {
			t.Errorf("list output = %q, want damaged and a fix command", stdout)
		}
	})
}

func TestHarnessUnknownAndNotAvailable(t *testing.T) {
	home := t.TempDir()
	deps := testHarnessDeps(home)

	tests := []struct {
		name string
		args []string
		want string
	}{
		{"hermes", []string{"harness", "add", "hermes"}, "not available yet (M7)"},
		{"generic", []string{"harness", "add", "--generic", "claude"}, "not available yet (M7)"},
		{"unknown", []string{"harness", "add", "nope"}, "known harnesses: claude"},
		{"remove hermes", []string{"harness", "remove", "hermes"}, "not available yet (M7)"},
		{"missing name", []string{"harness", "add"}, "accepts 1 arg"},
		{"list extra arg", []string{"harness", "list", "--", "extra"}, "unknown command"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := runHarnessCommand(t, deps, tt.args...)
			if code != 1 {
				t.Fatalf("exit = %d, want 1; stderr = %q", code, stderr)
			}
			if !strings.Contains(stderr, tt.want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tt.want)
			}
		})
	}
}

func TestHarnessIdempotentAddCLI(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)
	statePath := filepath.Join(home, ".config", "crucible", "harnesses.json")
	stateBefore := readTestSettings(t, statePath)

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("second add exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "already set up") {
		t.Errorf("second add stdout = %q, want it to say already set up", stdout)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, installed) {
		t.Error("idempotent add changed the settings file")
	}
	if got := readTestSettings(t, statePath); !bytes.Equal(got, stateBefore) {
		t.Error("idempotent add rewrote the state file")
	}
}

func TestHarnessRemoveAfterUserEditCLI(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}

	installed := readTestSettings(t, path)
	edited := bytes.Replace(installed, []byte("{\n"), []byte("{\n  \"model\": \"opus\",\n"), 1)
	writeTestSettings(t, path, edited, 0o600)

	code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes")
	if code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}
	got := readTestSettings(t, path)
	if strings.Contains(string(got), "hook >/dev/null 2>&1 || true") {
		t.Errorf("crucible's hooks are still present:\n%s", got)
	}
	if !strings.Contains(string(got), `"model": "opus"`) {
		t.Errorf("the user's edit was lost:\n%s", got)
	}
}

func TestHarnessRefusesTemporaryBinary(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Env.AllowTemporaryBinary = false // testHarnessDeps normally allows temp paths

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 1 {
		t.Fatalf("add exit = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "install crucible first") {
		t.Errorf("stderr = %q, want the install-first message", stderr)
	}
	if got := readTestSettings(t, path); string(got) != "{}\n" {
		t.Errorf("the refused add changed the file: %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "crucible")); !os.IsNotExist(err) {
		t.Errorf("the refused add created the config folder (err = %v)", err)
	}

	// list does not refuse; it reports health as usual.
	code, _, stderr = runHarnessCommand(t, deps, "harness", "list")
	if code != 0 {
		t.Fatalf("list exit = %d; stderr = %q", code, stderr)
	}
}

func TestHarnessAddReformatNote(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantNote bool
	}{
		{
			name: "compact user hook",
			content: `{
  "model": "opus",
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "user-audit.sh"}]}
    ]
  }
}
`,
			wantNote: true,
		},
		{
			name: "already canonical",
			content: `{
  "model": "opus",
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": "user-audit.sh"
          }
        ]
      }
    ]
  }
}
`,
			wantNote: false,
		},
		{
			name: "compact crucible group only",
			content: `{
  "model": "opus",
  "hooks": {
    "PreToolUse": [
      {"matcher": "*", "hooks": [{"type": "command", "command": "'/old/crucible' hook >/dev/null 2>&1 || true", "timeout": 5}]}
    ]
  }
}
`,
			wantNote: false,
		},
	}

	const note = "Note: the file will be reformatted (2-space indentation); remove restores it exactly."
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			path := defaultSettingsPath(home)
			writeTestSettings(t, path, []byte(tt.content), 0o600)
			deps := testHarnessDeps(home)
			deps.StdinIsTerminal = false // --dry-run must not need a terminal

			code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--dry-run")
			if code != 0 {
				t.Fatalf("add --dry-run exit = %d; stderr = %q", code, stderr)
			}
			if got := strings.Contains(stdout, note); got != tt.wantNote {
				t.Errorf("note present = %v, want %v; stdout =\n%s", got, tt.wantNote, stdout)
			}
		})
	}
}

func TestHarnessGeneratedCommandRuns(t *testing.T) {
	tests := []struct {
		name string
		bin  string
	}{
		{name: "plain path", bin: "crucible"},
		{name: "path with a space", bin: "crucible bin"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binPath := buildCrucibleBinary(t, tt.bin)
			home := t.TempDir()
			deps := harnessDeps{
				Env: harness.Env{
					Home:                 home,
					BinaryPath:           binPath,
					AllowTemporaryBinary: true, // The test binary is built under os.TempDir().
				},
				Stdin:           strings.NewReader(""),
				StdinIsTerminal: true,
				Now:             func() time.Time { return time.Now().UTC() },
			}

			if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
				t.Fatalf("add exit = %d; stderr = %q", code, stderr)
			}

			settings := readTestSettings(t, defaultSettingsPath(home))
			var doc struct {
				Hooks map[string][]struct {
					Hooks []struct {
						Command string `json:"command"`
					} `json:"hooks"`
				} `json:"hooks"`
			}
			if err := json.Unmarshal(settings, &doc); err != nil {
				t.Fatalf("parse settings: %v", err)
			}
			groups := doc.Hooks["PreToolUse"]
			if len(groups) != 1 || len(groups[0].Hooks) != 1 {
				t.Fatalf("PreToolUse groups = %+v, want one command hook", groups)
			}
			command := groups[0].Hooks[0].Command
			if !strings.Contains(command, binPath) {
				t.Errorf("command %q does not name the binary %q", command, binPath)
			}

			runtimeDir := t.TempDir()
			const runs = 5
			durations := make([]time.Duration, 0, runs)
			for i := 0; i < runs; i++ {
				cmd := exec.CommandContext(context.Background(), "sh", "-c", command) // #nosec G204 -- fixed shell, test-controlled command.
				cmd.Stdin = strings.NewReader(`{"session_id":"test-session","hook_event_name":"PreToolUse","cwd":"/tmp"}`)
				cmd.Env = []string{
					"HOME=" + home,
					"XDG_RUNTIME_DIR=" + runtimeDir,
					"PATH=" + os.Getenv("PATH"),
				}
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr

				start := time.Now()
				err := cmd.Run()
				elapsed := time.Since(start)

				if err != nil {
					t.Fatalf("generated command failed: %v; stdout = %q; stderr = %q", err, stdout.String(), stderr.String())
				}
				if stdout.Len() != 0 || stderr.Len() != 0 {
					t.Errorf("generated command wrote output: stdout = %q; stderr = %q", stdout.String(), stderr.String())
				}
				durations = append(durations, elapsed)
			}

			median := medianDuration(durations)
			t.Logf("generated command: median %v over %d runs", median, runs)
			if median >= 50*time.Millisecond {
				t.Errorf("generated command median = %v, want under 50ms", median)
			}
		})
	}
}

func TestHarnessDeclineDoesNotApply(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	original := []byte("{}\n")
	writeTestSettings(t, path, original, 0o600)
	deps := testHarnessDeps(home)
	deps.Stdin = strings.NewReader("n\n")

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "Aborted; nothing changed.") {
		t.Errorf("stdout = %q, want the abort notice", stdout)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("declined add changed the file: %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "crucible")); !os.IsNotExist(err) {
		t.Errorf("declined add created the config folder (err = %v)", err)
	}
}

func TestHarnessEmptyAnswerApplies(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Stdin = strings.NewReader("\n")

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "hooks installed") {
		t.Errorf("stdout = %q, want the install message", stdout)
	}
	if !bytes.Contains(readTestSettings(t, path), []byte("hook >/dev/null 2>&1 || true")) {
		t.Error("the empty answer did not apply the add")
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "crucible", "harnesses.json")); err != nil {
		t.Errorf("state file missing after the empty answer: %v", err)
	}
}

func TestHarnessDryRunAlreadySetUpWritesNoState(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)
	statePath := filepath.Join(home, ".config", "crucible", "harnesses.json")
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("remove state: %v", err)
	}

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run add exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "already set up") {
		t.Errorf("stdout = %q, want it to say already set up", stdout)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Errorf("dry-run add saved state (err = %v)", err)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, installed) {
		t.Error("dry-run add changed the settings file")
	}
}

func TestResolveSettingsPathIsAbsolute(t *testing.T) {
	home := t.TempDir()
	adapter := harness.NewClaude(harness.Env{Home: home, BinaryPath: "/usr/local/bin/crucible"})

	got, err := resolveSettingsPath(adapter, "relative/settings.json")
	if err != nil {
		t.Fatalf("resolveSettingsPath: %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Errorf("resolveSettingsPath = %q, want an absolute path", got)
	}
	if want, absErr := filepath.Abs("relative/settings.json"); absErr == nil && got != filepath.Clean(want) {
		t.Errorf("resolveSettingsPath = %q, want %q", got, filepath.Clean(want))
	}

	def, err := resolveSettingsPath(adapter, "")
	if err != nil {
		t.Fatalf("resolveSettingsPath default: %v", err)
	}
	if !filepath.IsAbs(def) {
		t.Errorf("default settings path = %q, want an absolute path", def)
	}
}

func TestHarnessRemoveNotInstalledDropsRecord(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}

	// Remove crucible's hooks by hand, leaving a valid but hookless file.
	writeTestSettings(t, path, []byte("{}\n"), 0o600)

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes")
	if code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "No crucible hooks found") {
		t.Errorf("stdout = %q, want the not-installed notice", stdout)
	}

	state, err := harness.LoadState(deps.Env)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if state.Target("claude", path) != nil {
		t.Errorf("remove kept the record for %s although no hooks were present", path)
	}
}

func TestHarnessRemoveMissingBackupNote(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	original := []byte("{\"model\": \"opus\"}\n")
	writeTestSettings(t, path, original, 0o600)
	deps := testHarnessDeps(home)

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	backups, err := filepath.Glob(filepath.Join(home, ".config", "crucible", "backups", "*.bak"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v (err = %v), want one", backups, err)
	}
	if err := os.Remove(backups[0]); err != nil {
		t.Fatalf("remove backup: %v", err)
	}

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes")
	if code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "missing or unreadable") {
		t.Errorf("stdout = %q, want the missing-backup note", stdout)
	}
	got := readTestSettings(t, path)
	if bytes.Contains(got, []byte("hook >/dev/null 2>&1 || true")) {
		t.Errorf("crucible hooks remain:\n%s", got)
	}
	if !bytes.Contains(got, []byte(`"model": "opus"`)) {
		t.Errorf("the user's model was lost:\n%s", got)
	}
}

func TestHarnessRemoveDirtyBackupSequenceCLI(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	deps := testHarnessDeps(home)

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("first add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)
	edited := bytes.Replace(installed, []byte("{\n"), []byte("{\n  \"model\": \"opus\",\n"), 1)
	writeTestSettings(t, path, edited, 0o600)

	second := deps
	second.Env.BinaryPath = filepath.Join(home, "second", "crucible")
	if code, _, stderr := runHarnessCommand(t, second, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("second add exit = %d; stderr = %q", code, stderr)
	}

	code, stdout, stderr := runHarnessCommand(t, second, "harness", "remove", "claude", "--yes")
	if code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "still contains crucible hooks") {
		t.Errorf("stdout = %q, want the dirty-backup note", stdout)
	}
	got := readTestSettings(t, path)
	if bytes.Contains(got, []byte("hook >/dev/null 2>&1 || true")) {
		t.Errorf("crucible hooks remain after remove:\n%s", got)
	}
	if !bytes.Contains(got, []byte(`"model": "opus"`)) {
		t.Errorf("the hand edit was lost:\n%s", got)
	}

	code, stdout, stderr = runHarnessCommand(t, second, "harness", "list")
	if code != 0 {
		t.Fatalf("list exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "not set up") {
		t.Errorf("list stdout = %q, want the harness to be reported not set up", stdout)
	}
	for _, bad := range []string{"damaged", "missing", "out of date"} {
		if strings.Contains(stdout, bad) {
			t.Errorf("list stdout = %q, want it to be clean", stdout)
		}
	}
}

func TestHarnessAddRemoveEmptyFile(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte{}, 0o600)
	deps := testHarnessDeps(home)

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if !bytes.Contains(readTestSettings(t, path), []byte("hook >/dev/null 2>&1 || true")) {
		t.Error("add did not fill the empty file")
	}
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes"); code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}
	if got := readTestSettings(t, path); len(got) != 0 {
		t.Errorf("remove restored %d bytes, want 0: %q", len(got), got)
	}
}

func TestHarnessAddRejectsBOM(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	content := append([]byte{0xef, 0xbb, 0xbf}, []byte("{}")...)
	writeTestSettings(t, path, content, 0o600)
	deps := testHarnessDeps(home)

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 1 {
		t.Fatalf("add exit = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "byte-order mark") {
		t.Errorf("stderr = %q, want a BOM message", stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, content) {
		t.Errorf("the file was modified: %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "crucible")); !os.IsNotExist(err) {
		t.Errorf("the refused add created the config folder (err = %v)", err)
	}
}

func TestHarnessRefusesUnsetHome(t *testing.T) {
	tests := []struct {
		name string
		home string
	}{
		{"empty home", ""},
		{"relative home", "relative-home-test"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := testHarnessDeps(t.TempDir())
			deps.Env.Home = tt.home
			deps.Env.BinaryPath = "/usr/local/bin/crucible"
			deps.Env.AllowTemporaryBinary = false

			for _, args := range [][]string{
				{"harness", "add", "claude", "--yes"},
				{"harness", "remove", "claude", "--yes"},
				{"harness", "list"},
			} {
				code, _, stderr := runHarnessCommand(t, deps, args...)
				if code != 1 {
					t.Errorf("%v exit = %d, want 1; stderr = %q", args, code, stderr)
				}
				if !strings.Contains(stderr, "home directory") {
					t.Errorf("%v stderr = %q, want a home-directory message", args, stderr)
				}
			}

			created := ".config"
			if tt.home != "" {
				created = tt.home
			}
			if _, err := os.Stat(created); !os.IsNotExist(err) {
				t.Errorf("%q was created despite the refused home (err = %v)", created, err)
			}
			if _, err := os.Stat(".claude"); !os.IsNotExist(err) {
				t.Errorf(".claude was created despite the refused home (err = %v)", err)
			}
		})
	}
}

func TestHarnessIgnoresRelativeXDGConfigHome(t *testing.T) {
	home := t.TempDir()
	deps := testHarnessDeps(home)
	deps.Env.ConfigHome = "relative-xdg-test"
	t.Cleanup(func() { _ = os.RemoveAll("relative-xdg-test") })

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	statePath := filepath.Join(home, ".config", "crucible", "harnesses.json")
	if _, err := os.Stat(statePath); err != nil {
		t.Errorf("state file missing under the home fallback: %v", err)
	}
	if _, err := os.Stat("relative-xdg-test"); !os.IsNotExist(err) {
		t.Errorf("a relative XDG_CONFIG_HOME was used (err = %v)", err)
	}
}

func TestHarnessListNullState(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{"null harness", `{"version":1,"harnesses":{"claude":null}}`},
		{"null target", `{"version":1,"harnesses":{"claude":{"targets":{"/x":null}}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			writeRawCLIState(t, home, tt.data)
			deps := testHarnessDeps(home)

			code, stdout, stderr := runHarnessCommand(t, deps, "harness", "list")
			if code != 0 {
				t.Fatalf("list exit = %d; stderr = %q", code, stderr)
			}
			if !strings.Contains(stdout, "not set up") {
				t.Errorf("stdout = %q, want the harness to be reported not set up", stdout)
			}
		})
	}
}

func TestHarnessAddWithNullState(t *testing.T) {
	home := t.TempDir()
	writeRawCLIState(t, home, `{"version":1,"harnesses":{"claude":{"targets":{"/x":null}}}}`)
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if !bytes.Contains(readTestSettings(t, path), []byte("hook >/dev/null 2>&1 || true")) {
		t.Error("add did not install the hooks")
	}
}

func TestHarnessLockTimeout(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	original := []byte("{}\n")
	writeTestSettings(t, path, original, 0o600)
	deps := testHarnessDeps(home)
	deps.Env.LockTimeout = 50 * time.Millisecond

	lock, err := harness.Lock(deps.Env)
	if err != nil {
		t.Fatalf("external Lock: %v", err)
	}

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 1 {
		t.Fatalf("add exit = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "another crucible setup is running") {
		t.Errorf("stderr = %q, want the busy message", stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("the locked-out add changed the file: %q", got)
	}

	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add after unlock exit = %d; stderr = %q", code, stderr)
	}
}

func TestHarnessRemoveLockTimeout(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Env.LockTimeout = 50 * time.Millisecond

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	installed := readTestSettings(t, path)

	lock, err := harness.Lock(deps.Env)
	if err != nil {
		t.Fatalf("external Lock: %v", err)
	}

	code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes")
	if code != 1 {
		t.Fatalf("remove exit = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "another crucible setup is running") {
		t.Errorf("stderr = %q, want the busy message", stderr)
	}
	if got := readTestSettings(t, path); !bytes.Equal(got, installed) {
		t.Error("the locked-out remove changed the settings file")
	}

	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes"); code != 0 {
		t.Fatalf("remove after unlock exit = %d; stderr = %q", code, stderr)
	}
}

func TestHarnessConcurrentAdds(t *testing.T) {
	home := t.TempDir()
	first := filepath.Join(home, "first", "settings.json")
	second := filepath.Join(home, "second", "settings.json")
	writeTestSettings(t, first, []byte("{}\n"), 0o600)
	writeTestSettings(t, second, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)

	type result struct {
		code   int
		stderr string
	}
	results := make([]result, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, path := range []string{first, second} {
		wg.Add(1)
		go func(i int, path string) {
			defer wg.Done()
			<-start
			code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--file", path, "--yes")
			results[i] = result{code: code, stderr: stderr}
		}(i, path)
	}
	close(start)
	wg.Wait()

	for i, res := range results {
		if res.code != 0 {
			t.Fatalf("concurrent add %d exit = %d; stderr = %q", i, res.code, res.stderr)
		}
	}

	state, err := harness.LoadState(deps.Env)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	for _, path := range []string{first, second} {
		if state.Target("claude", path) == nil {
			t.Errorf("concurrent adds lost the record for %s", path)
		}
	}
}

// TestHarnessRemoveRemovesCreatedParentFolder checks that remove deletes the
// empty settings folder only when crucible created it.
func TestHarnessRemoveRemovesCreatedParentFolder(t *testing.T) {
	t.Run("crucible created the folder", func(t *testing.T) {
		home := t.TempDir()
		parent := filepath.Join(home, ".claude")
		path := filepath.Join(parent, "settings.json")
		if _, err := os.Stat(parent); !os.IsNotExist(err) {
			t.Fatalf("the test folder exists before add (err = %v)", err)
		}
		deps := testHarnessDeps(home)

		if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
			t.Fatalf("add exit = %d; stderr = %q", code, stderr)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("add did not create %s: %v", path, err)
		}
		if code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes"); code != 0 {
			t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("the settings file still exists (err = %v)", err)
		}
		if _, err := os.Stat(parent); !os.IsNotExist(err) {
			t.Errorf("remove left the empty folder it created (err = %v)", err)
		}
	})

	t.Run("user created the folder", func(t *testing.T) {
		home := t.TempDir()
		parent := filepath.Join(home, ".claude")
		path := filepath.Join(parent, "settings.json")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		deps := testHarnessDeps(home)

		if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
			t.Fatalf("add exit = %d; stderr = %q", code, stderr)
		}
		if code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes"); code != 0 {
			t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("the settings file still exists (err = %v)", err)
		}
		if _, err := os.Stat(parent); err != nil {
			t.Errorf("remove deleted the user's folder: %v", err)
		}
	})
}

// TestHarnessAddSaveStateFailureMessage checks that a failed state save after
// the settings file was written says so plainly, and that a second add repairs
// the missing record.
func TestHarnessAddSaveStateFailureMessage(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.SaveState = func(harness.Env, *harness.State) error {
		return errors.New("simulated state save failure")
	}

	code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 1 {
		t.Fatalf("add exit = %d, want 1; stderr = %q", code, stderr)
	}
	for _, want := range []string{"hooks are installed", "record", "again"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", stderr, want)
		}
	}
	if !bytes.Contains(readTestSettings(t, path), []byte("hook >/dev/null 2>&1 || true")) {
		t.Error("the hooks were not installed before the state save failed")
	}
	state, err := harness.LoadState(deps.Env)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if state.Target("claude", path) != nil {
		t.Error("a failed state save left a record")
	}

	deps.SaveState = nil
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("repair add exit = %d; stderr = %q", code, stderr)
	}
	state, err = harness.LoadState(deps.Env)
	if err != nil {
		t.Fatalf("LoadState after repair: %v", err)
	}
	if state.Target("claude", path) == nil {
		t.Error("the second add did not save the missing record")
	}
}

// TestHarnessAddPrunesOldBackups checks that add prunes old backups no record
// points at and keeps newer ones.
func TestHarnessAddPrunesOldBackups(t *testing.T) {
	home := t.TempDir()
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)

	backupDir := filepath.Join(home, ".config", "crucible", "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("mkdir backups: %v", err)
	}
	stale := filepath.Join(backupDir, "settings.json.stale.bak")
	fresh := filepath.Join(backupDir, "settings.json.fresh.bak")
	for _, fixture := range []string{stale, fresh} {
		if err := os.WriteFile(fixture, []byte("backup\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", fixture, err)
		}
	}
	old := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatalf("chtimes stale: %v", err)
	}
	recent := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(fresh, recent, recent); err != nil {
		t.Fatalf("chtimes fresh: %v", err)
	}

	deps := testHarnessDeps(home)
	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the old unreferenced backup still exists (err = %v)", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("the newer backup was pruned: %v", err)
	}
}

func writeRawCLIState(t *testing.T, home, data string) {
	t.Helper()
	path := filepath.Join(home, ".config", "crucible", "harnesses.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
}

// buildCrucibleBinary builds ./cmd/crucible into a temporary folder and
// returns its path.
func buildCrucibleBinary(t *testing.T, name string) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	path := filepath.Join(t.TempDir(), name)
	cmd := exec.CommandContext(context.Background(), "go", "build", "-o", path, "./cmd/crucible") // #nosec G204 -- fixed build command.
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	return path
}

// putCrucibleOnPath makes the `crucible` name resolve through PATH for alias
// tests without building a binary. Tests using it must not run in parallel.
func putCrucibleOnPath(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	exe := filepath.Join(bin, "crucible")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { // #nosec G306 -- test fixture must be executable.
		t.Fatalf("write fake crucible: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestHarnessAddAliasInstallsAndRemoveRestoresByteForByte(t *testing.T) {
	home := t.TempDir()
	putCrucibleOnPath(t)
	bashrc := filepath.Join(home, ".bashrc")
	original := []byte("# user rc\nexport FOO=1\nalias ll='ls -l'\n")
	writeTestSettings(t, bashrc, original, 0o644)
	path := defaultSettingsPath(home)
	writeTestSettings(t, path, []byte("{}\n"), 0o600)

	deps := testHarnessDeps(home)
	deps.Env.Shell = "/bin/bash"
	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "alias") || !strings.Contains(stdout, bashrc) {
		t.Errorf("add stdout = %q, want alias install preview with %s", stdout, bashrc)
	}
	installed := readTestSettings(t, bashrc)
	wantBlock := "# >>> crucible >>>\nalias claude='crucible run claude'\n# <<< crucible <<<\n"
	if !bytes.Contains(installed, []byte(wantBlock)) {
		t.Errorf(".bashrc = %q, want plain alias block %q", installed, wantBlock)
	}
	if bytes.Contains(installed, []byte("$-")) {
		t.Errorf(".bashrc has an interactive guard:\n%s", installed)
	}
	if !bytes.HasPrefix(installed, original) {
		t.Errorf(".bashrc lost the user's lines:\n got %q\nwant prefix %q", installed, original)
	}
	// The original file was backed up before editing.
	backups, err := os.ReadDir(filepath.Join(home, ".config", "crucible", "backups"))
	if err != nil {
		t.Fatalf("read backups: %v", err)
	}
	foundBackup := false
	for _, entry := range backups {
		if strings.HasPrefix(entry.Name(), ".bashrc.") && strings.HasSuffix(entry.Name(), ".bak") {
			data, readErr := os.ReadFile(filepath.Join(home, ".config", "crucible", "backups", entry.Name())) // #nosec G304 -- test path
			if readErr == nil && bytes.Equal(data, original) {
				foundBackup = true
			}
		}
	}
	if !foundBackup {
		t.Error("no .bashrc backup matching the original was written")
	}
	answers, err := clientcfg.LoadAnswers()
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	if !answers.ClaudeAlias {
		t.Errorf("answers.ClaudeAlias = false, want the installation choice recorded")
	}

	code, stdout, stderr = runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes")
	if code != 0 {
		t.Fatalf("remove exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if got := readTestSettings(t, bashrc); !bytes.Equal(got, original) {
		t.Errorf("remove did not restore .bashrc byte for byte:\n got %q\nwant %q", got, original)
	}
	stateData := readFileOrEmpty(t, filepath.Join(home, ".config", "crucible", "harnesses.json"))
	var state struct {
		Harnesses map[string]json.RawMessage `json:"harnesses"`
	}
	if len(stateData) > 0 {
		if err := json.Unmarshal(stateData, &state); err != nil {
			t.Fatalf("decode state: %v", err)
		}
		if _, ok := state.Harnesses["claude"]; ok {
			t.Errorf("state still records claude after remove: %s", stateData)
		}
	}
}

func TestHarnessAliasUsesBashAliasesWhenSourced(t *testing.T) {
	home := t.TempDir()
	putCrucibleOnPath(t)
	bashrc := filepath.Join(home, ".bashrc")
	original := []byte("if [ -f ~/.bash_aliases ]; then\n    . ~/.bash_aliases\nfi\n")
	writeTestSettings(t, bashrc, original, 0o644)
	writeTestSettings(t, defaultSettingsPath(home), []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Env.Shell = "/bin/bash"

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes"); code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if got := readTestSettings(t, bashrc); !bytes.Equal(got, original) {
		t.Errorf(".bashrc changed although it sources .bash_aliases:\n%q", got)
	}
	aliases := filepath.Join(home, ".bash_aliases")
	data, err := os.ReadFile(aliases) //nolint:gosec // test fixture path.
	if err != nil {
		t.Fatalf("read .bash_aliases: %v", err)
	}
	if !bytes.Contains(data, []byte("alias claude='crucible run claude'")) {
		t.Errorf(".bash_aliases = %q, want the alias block", data)
	}

	if code, _, stderr := runHarnessCommand(t, deps, "harness", "remove", "claude", "--yes"); code != 0 {
		t.Fatalf("remove exit = %d; stderr = %q", code, stderr)
	}
	if _, err := os.Stat(aliases); !os.IsNotExist(err) {
		t.Errorf(".bash_aliases still exists after remove: %v", err)
	}
}

func TestHarnessAliasSkipsOtherShells(t *testing.T) {
	home := t.TempDir()
	bashrc := filepath.Join(home, ".bashrc")
	original := []byte("# user rc\n")
	writeTestSettings(t, bashrc, original, 0o644)
	writeTestSettings(t, defaultSettingsPath(home), []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Env.Shell = "/bin/zsh"

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "aliases aren't set up for that shell yet") {
		t.Errorf("stdout = %q, want the non-bash skip notice", stdout)
	}
	if got := readTestSettings(t, bashrc); !bytes.Equal(got, original) {
		t.Errorf(".bashrc changed for a zsh user: %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".bash_aliases")); !os.IsNotExist(err) {
		t.Errorf(".bash_aliases was created for a zsh user: %v", err)
	}
}

func TestHarnessAliasPromptRecordsChoice(t *testing.T) {
	home := t.TempDir()
	putCrucibleOnPath(t)
	bashrc := filepath.Join(home, ".bashrc")
	original := []byte("# rc\n")
	writeTestSettings(t, bashrc, original, 0o644)
	writeTestSettings(t, defaultSettingsPath(home), []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Env.Shell = "/bin/bash"
	deps.Stdin = strings.NewReader("n\ny\n")

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude")
	if code != 0 {
		t.Fatalf("add exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if got := readTestSettings(t, bashrc); !bytes.Equal(got, original) {
		t.Errorf("declining the alias changed .bashrc: %q", got)
	}
	answers, err := clientcfg.LoadAnswers()
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	if answers.ClaudeAlias {
		t.Error("answers.ClaudeAlias = true after declining")
	}

	// A second interactive add offers it again and records yes.
	deps.Stdin = strings.NewReader("y\n\n")
	code, stdout, stderr = runHarnessCommand(t, deps, "harness", "add", "claude")
	if code != 0 {
		t.Fatalf("second add exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if got := readTestSettings(t, bashrc); !bytes.Contains(got, []byte("alias claude='crucible run claude'")) {
		t.Errorf(".bashrc = %q, want alias after accepting", got)
	}
	answers, err = clientcfg.LoadAnswers()
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	if !answers.ClaudeAlias {
		t.Error("answers.ClaudeAlias = false after accepting")
	}
}

func TestHarnessAliasWarnsWhenCrucibleNotOnPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	writeTestSettings(t, filepath.Join(home, ".bashrc"), []byte("# rc\n"), 0o644)
	writeTestSettings(t, defaultSettingsPath(home), []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Env.Shell = "/bin/bash"
	deps.Env.BinaryPath = "/opt/crucible/bin/crucible"

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "crucible is not on PATH") || !strings.Contains(stdout, "/opt/crucible/bin/crucible") {
		t.Errorf("stdout = %q, want a PATH warning naming %s", stdout, "/opt/crucible/bin/crucible")
	}
	if strings.Contains(stdout, "install -m 0755") {
		t.Errorf("stdout = %q, suggested an install into ~/.local/bin although it is not on PATH", stdout)
	}
}

func TestHarnessAliasSuggestsInstallWhenLocalBinOnPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", filepath.Join(home, ".local", "bin"))
	writeTestSettings(t, filepath.Join(home, ".bashrc"), []byte("# rc\n"), 0o644)
	writeTestSettings(t, defaultSettingsPath(home), []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Env.Shell = "/bin/bash"
	deps.Env.BinaryPath = "/opt/crucible/bin/crucible"

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--yes")
	if code != 0 {
		t.Fatalf("add exit = %d; stderr = %q", code, stderr)
	}
	want := "install -m 0755 /opt/crucible/bin/crucible ~/.local/bin/crucible"
	if !strings.Contains(stdout, want) {
		t.Errorf("stdout = %q, want the suggested fix %q", stdout, want)
	}
}

func TestHarnessAliasFlagsChangeChoiceAndRestoreByteForByte(t *testing.T) {
	home := t.TempDir()
	putCrucibleOnPath(t)
	bashrc := filepath.Join(home, ".bashrc")
	original := []byte("# user rc\nexport FOO=1\n")
	writeTestSettings(t, bashrc, original, 0o644)
	writeTestSettings(t, defaultSettingsPath(home), []byte("{}\n"), 0o600)
	deps := testHarnessDeps(home)
	deps.Env.Shell = "/bin/bash"

	code, stdout, stderr := runHarnessCommand(t, deps, "harness", "add", "claude", "--alias", "--yes")
	if code != 0 {
		t.Fatalf("--alias exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !bytes.Contains(readTestSettings(t, bashrc), []byte("alias claude='crucible run claude'")) {
		t.Errorf(".bashrc = %q, want the alias block", readTestSettings(t, bashrc))
	}
	answers, err := clientcfg.LoadAnswers()
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	if !answers.ClaudeAlias || !answers.ClaudeAliasAsked {
		t.Errorf("answers after --alias = %+v, want decided true", answers)
	}

	code, stdout, stderr = runHarnessCommand(t, deps, "harness", "add", "claude", "--no-alias", "--yes")
	if code != 0 {
		t.Fatalf("--no-alias exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Remove the claude shell alias from "+bashrc) {
		t.Errorf("stdout = %q, want alias removal preview naming %s", stdout, bashrc)
	}
	if got := readTestSettings(t, bashrc); !bytes.Equal(got, original) {
		t.Errorf("--no-alias did not restore .bashrc byte for byte:\n got %q\nwant %q", got, original)
	}
	answers, err = clientcfg.LoadAnswers()
	if err != nil {
		t.Fatalf("load answers: %v", err)
	}
	if answers.ClaudeAlias || !answers.ClaudeAliasAsked {
		t.Errorf("answers after --no-alias = %+v, want decided false", answers)
	}
}
