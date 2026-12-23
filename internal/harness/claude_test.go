package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/setup"
)

func testEnv(t *testing.T) Env {
	t.Helper()
	home := t.TempDir()
	return Env{
		Home:                 home,
		BinaryPath:           filepath.Join(home, "bin", "crucible"),
		AllowTemporaryBinary: true, // Test folders live under os.TempDir().
	}
}

func testPath(env Env) string {
	return filepath.Join(env.Home, ".claude", "settings.json")
}

func writeSettings(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, mode); err != nil { // #nosec G306 -- test fixture mode is explicit.
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func readSettings(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test fixture path.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func applyAddPlan(t *testing.T, env Env, adapter Adapter, path string, previous *Target) *Target {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	changes, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     previous,
		Answers:      Answers{Hooks: true},
		Now:          time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	target := record.Targets[path]
	if target == nil {
		t.Fatalf("PlanAdd returned no target for %s", path)
	}
	for _, change := range changes {
		backup, applyErr := setup.Apply(change, env.BackupDir(), time.Now())
		if applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
		if target.BackupPath == "" {
			target.BackupPath = backup
		}
	}
	return target
}

func applyRemove(t *testing.T, env Env, adapter Adapter, path string, target *Target) {
	t.Helper()
	changes, err := adapter.PlanRemove(
		Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path},
	)
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	for _, change := range changes {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
	}
}

func TestClaudeAddRemoveRoundTrip(t *testing.T) {
	tests := []struct {
		name    string
		content []byte
		missing bool
		symlink bool
	}{
		{
			name:    "empty object",
			content: []byte("{}\n"),
		},
		{
			name: "user hooks for the same events",
			content: []byte(`{
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "user-audit.sh"}]}
    ],
    "Stop": [
      {"hooks": [{"type": "command", "command": "notify-send done"}]}
    ]
  }
}
`),
		},
		{
			name: "unrelated keys in a particular order",
			content: []byte(`{
  "zeta": 1,
  "alpha": {"b": 2, "a": 3},
  "hooks": {"PreToolUse": []},
  "middle": [1, 2, 3]
}
`),
		},
		{
			name:    "unicode",
			content: []byte("{\"name\": \"café ☕\", \"note\": \"日本語\"}\n"),
		},
		{
			name:    "symlinked file",
			content: []byte("{\"model\": \"opus\"}\n"),
			symlink: true,
		},
		{
			name:    "missing file",
			missing: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testEnv(t)
			path := testPath(env)
			realPath := path

			switch {
			case tt.missing:
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
			case tt.symlink:
				realPath = filepath.Join(env.Home, "dotfiles", "settings.json")
				writeSettings(t, realPath, tt.content, 0o600)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.Symlink(realPath, path); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			default:
				writeSettings(t, path, tt.content, 0o640)
			}

			adapter := NewClaude(env)
			target := applyAddPlan(t, env, adapter, path, nil)

			installed := readSettings(t, realPath)
			if !bytes.Contains(installed, []byte(claudeHookSuffix)) {
				t.Fatalf("installed file does not contain the hook command:\n%s", installed)
			}

			applyRemove(t, env, adapter, path, target)

			if tt.missing {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("missing file was not deleted (err = %v)", err)
				}
				return
			}

			got := readSettings(t, realPath)
			if !bytes.Equal(got, tt.content) {
				t.Errorf("round trip changed the file:\n got %q\nwant %q", got, tt.content)
			}
			if tt.symlink {
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatalf("lstat: %v", err)
				}
				if info.Mode()&os.ModeSymlink == 0 {
					t.Error("the symlink was replaced by a regular file")
				}
			}
		})
	}
}

func TestClaudeAddPreservesOrderAndValues(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte(`{
  "zeta": 1,
  "alpha": {"b": 2, "a": 3},
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "user-hook"}]}
    ],
    "Stop": []
  },
  "middle": [1, 2, 3],
  "unicode": "café ☕",
  "flag": true,
  "nothing": null
}
`)
	writeSettings(t, path, original, 0o640)

	originalDoc, err := parseJSON(original)
	if err != nil {
		t.Fatalf("parse original: %v", err)
	}

	adapter := NewClaude(env)
	changes, _, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanAdd returned %d changes, want 1", len(changes))
	}
	newDoc, err := parseJSON(changes[0].New)
	if err != nil {
		t.Fatalf("parse new: %v", err)
	}

	if got, want := objectKeys(newDoc), objectKeys(originalDoc); !reflect.DeepEqual(got, want) {
		t.Errorf("top-level key order = %v, want %v", got, want)
	}
	for _, key := range objectKeys(originalDoc) {
		if key == "hooks" {
			continue
		}
		originalValue, _ := originalDoc.member(key)
		newValue, _ := newDoc.member(key)
		if got, want := encodeJSON(originalValue), encodeJSON(newValue); !bytes.Equal(got, want) {
			t.Errorf("value of %q changed:\n got %s\nwant %s", key, got, want)
		}
	}

	// Compare the decoded token streams, so a reordering that leaves the same
	// values would still fail.
	originalKeys, originalTokens := topLevelTokenValues(t, original)
	newKeys, newTokens := topLevelTokenValues(t, changes[0].New)
	if !reflect.DeepEqual(newKeys, originalKeys) {
		t.Errorf("top-level token key order = %v, want %v", newKeys, originalKeys)
	}
	for _, key := range originalKeys {
		if key == "hooks" {
			continue
		}
		if !reflect.DeepEqual(newTokens[key], originalTokens[key]) {
			t.Errorf("token stream of %q changed:\n got %v\nwant %v", key, newTokens[key], originalTokens[key])
		}
	}

	originalHooks, _ := originalDoc.member("hooks")
	newHooks, _ := newDoc.member("hooks")
	if got, want := objectKeys(newHooks)[:len(objectKeys(originalHooks))], objectKeys(originalHooks); !reflect.DeepEqual(got, want) {
		t.Errorf("original event keys are no longer first: got %v, want %v", got, want)
	}
	originalGroup := originalHooks.obj[0].val.arr[0]
	newGroup := newHooks.obj[0].val.arr[0]
	if got, want := encodeJSON(originalGroup), encodeJSON(newGroup); !bytes.Equal(got, want) {
		t.Errorf("the user's hook group changed:\n got %s\nwant %s", got, want)
	}
}

func TestClaudeAddIsIdempotent(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{\"model\": \"opus\"}\n"), 0o640)

	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)
	before := readSettings(t, path)

	changes, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     target,
		Answers:      Answers{Hooks: true},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("second PlanAdd: %v", err)
	}
	if len(changes) != 0 {
		t.Errorf("second PlanAdd returned %d changes, want none", len(changes))
	}
	if got := readSettings(t, path); !bytes.Equal(got, before) {
		t.Error("idempotent add changed the file")
	}
	if record.Targets[path] == nil {
		t.Error("second PlanAdd returned no record")
	}
}

func TestClaudeAddReplacesOutOfDateEntry(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "user-hook"}]}
    ]
  }
}
`), 0o640)

	adapterA := NewClaude(Env{Home: env.Home, BinaryPath: filepath.Join(env.Home, "a", "crucible"), AllowTemporaryBinary: true})
	targetA := applyAddPlan(t, env, adapterA, path, nil)

	adapterB := NewClaude(Env{Home: env.Home, BinaryPath: filepath.Join(env.Home, "b", "crucible"), AllowTemporaryBinary: true})
	changes, record, err := adapterB.PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     targetA,
		Answers:      Answers{Hooks: true},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanAdd returned %d changes, want 1", len(changes))
	}

	newData := string(changes[0].New)
	if strings.Contains(newData, "a/crucible") {
		t.Error("the old binary path is still present")
	}
	if !strings.Contains(newData, "b/crucible") {
		t.Error("the new binary path is missing")
	}
	if !strings.Contains(newData, "user-hook") {
		t.Error("the user's hook was removed")
	}

	targetB := record.Targets[path]
	if targetB == nil {
		t.Fatal("PlanAdd returned no target")
	}
	if targetB.BackupPath != targetA.BackupPath {
		t.Errorf("replacement lost the original backup: got %q, want %q", targetB.BackupPath, targetA.BackupPath)
	}
	if targetB.BeforeSHA256 != targetA.BeforeSHA256 {
		t.Errorf("replacement lost the original before-hash: got %q, want %q",
			targetB.BeforeSHA256, targetA.BeforeSHA256)
	}
}

func TestClaudeAddRejectsInvalidJSON(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"unterminated object", "{"},
		{"missing value", `{"a":}`},
		{"trailing comma", `{"a":1,}`},
		{"comment", "// comment\n{}"},
		{"trailing content", `{"a":1} junk`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testEnv(t)
			path := testPath(env)
			writeSettings(t, path, []byte(tt.content), 0o600)

			adapter := NewClaude(env)
			_, _, err := adapter.PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()})
			if err == nil {
				t.Fatal("PlanAdd accepted invalid JSON")
			}
			if !strings.Contains(err.Error(), "line") || !strings.Contains(err.Error(), "column") {
				t.Errorf("error %q does not name a line and column", err)
			}
			if got := readSettings(t, path); string(got) != tt.content {
				t.Errorf("invalid JSON file was modified: %q", got)
			}
		})
	}
}

func TestClaudeAddRejectsWrongTypes(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"hooks is an array", `{"hooks": []}`, `"hooks" is an array`},
		{"hooks is a string", `{"hooks": "x"}`, `"hooks" is a string`},
		{"event is an object", `{"hooks": {"PreToolUse": {}}}`, "hooks.PreToolUse is an object"},
		{"event element is a number", `{"hooks": {"PreToolUse": [1]}}`, "hooks.PreToolUse[0] is a number"},
		{"group hooks is an object", `{"hooks": {"PreToolUse": [{"hooks": {}}]}}`, "hooks.PreToolUse[0].hooks is an object"},
		{"hook is a string", `{"hooks": {"PreToolUse": [{"hooks": ["x"]}]}}`, "hooks.PreToolUse[0].hooks[0] is a string"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testEnv(t)
			path := testPath(env)
			writeSettings(t, path, []byte(tt.content), 0o600)

			adapter := NewClaude(env)
			_, _, err := adapter.PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()})
			if err == nil {
				t.Fatal("PlanAdd accepted a wrong-typed settings file")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to contain %q", err, tt.want)
			}
			if got := readSettings(t, path); string(got) != tt.content {
				t.Errorf("wrong-typed file was modified: %q", got)
			}
		})
	}
}

func TestClaudeRemoveAfterUserEdit(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{}\n"), 0o600)

	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	// The user edits the file while crucible's hooks are installed: a new
	// top-level key, a hook in one of crucible's event arrays, and a whole new
	// event.
	installed := readSettings(t, path)
	edited, err := parseJSON(installed)
	if err != nil {
		t.Fatalf("parse installed file: %v", err)
	}
	edited.setMember("model", stringValue("opus"))
	hooks, _ := edited.member("hooks")
	preToolUse, _ := hooks.member("PreToolUse")
	preToolUse.arr = append(preToolUse.arr, objectValue(
		jsonMember{key: "matcher", val: stringValue("Bash")},
		jsonMember{key: "hooks", val: arrayValue(objectValue(
			jsonMember{key: "type", val: stringValue("command")},
			jsonMember{key: "command", val: stringValue("user-hook")},
		))},
	))
	hooks.setMember("Notification", arrayValue(objectValue(
		jsonMember{key: "hooks", val: arrayValue(objectValue(
			jsonMember{key: "type", val: stringValue("command")},
			jsonMember{key: "command", val: stringValue("notify")},
		))},
	)))
	writeSettings(t, path, encodeJSON(edited), 0o600)

	applyRemove(t, env, adapter, path, target)

	got := readSettings(t, path)
	if strings.Contains(string(got), claudeHookSuffix) {
		t.Errorf("crucible's hooks are still present:\n%s", got)
	}

	doc, err := parseJSON(got)
	if err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if value, ok := doc.member("model"); !ok || value.str != "opus" {
		t.Errorf("the user's model key was lost: %#v", value)
	}
	hooks, ok := doc.member("hooks")
	if !ok {
		t.Fatal("the user's hooks object was removed")
	}
	if _, ok := hooks.member("Notification"); !ok {
		t.Error("the user's Notification hook was removed")
	}
	preToolUse, ok = hooks.member("PreToolUse")
	if !ok || len(preToolUse.arr) != 1 {
		t.Fatalf("PreToolUse = %#v, want the user's single group", preToolUse)
	}
	groupHooks, _ := preToolUse.arr[0].member("hooks")
	if len(groupHooks.arr) != 1 {
		t.Fatalf("PreToolUse group hooks = %d, want 1", len(groupHooks.arr))
	}
	if cmd, _ := hookCommandOf(groupHooks.arr[0]); cmd != "user-hook" {
		t.Errorf("remaining PreToolUse command = %q, want user-hook", cmd)
	}
	for _, event := range []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "Stop"} {
		if _, ok := hooks.member(event); ok {
			t.Errorf("empty crucible event %s was left behind", event)
		}
	}
}

func TestClaudeRemoveNotInstalled(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte("{\"model\": \"opus\"}\n")
	writeSettings(t, path, original, 0o600)

	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	// The user removes crucible's entries by hand.
	writeSettings(t, path, original, 0o600)

	_, err := adapter.PlanRemove(
		Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path},
	)
	if !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("PlanRemove error = %v, want ErrNotInstalled", err)
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("file changed although nothing was removed: %q", got)
	}
}

func TestClaudeCheckStatuses(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{\"model\": \"opus\"}\n"), 0o600)

	adapterA := NewClaude(Env{Home: env.Home, BinaryPath: filepath.Join(env.Home, "a", "crucible"), AllowTemporaryBinary: true})
	target := applyAddPlan(t, env, adapterA, path, nil)

	if status := checkTarget(t, adapterA, path, target); status.State != StateSetUp {
		t.Errorf("status = %v (%s), want set up", status.State, status.Detail)
	}

	adapterB := NewClaude(Env{Home: env.Home, BinaryPath: filepath.Join(env.Home, "b", "crucible"), AllowTemporaryBinary: true})
	if status := checkTarget(t, adapterB, path, target); status.State != StateOutOfDate {
		t.Errorf("status = %v (%s), want out of date", status.State, status.Detail)
	}

	writeSettings(t, path, []byte("{\"model\": \"opus\"}\n"), 0o600)
	if status := checkTarget(t, adapterA, path, target); status.State != StateMissing {
		t.Errorf("status = %v (%s), want missing", status.State, status.Detail)
	}

	writeSettings(t, path, []byte("{"), 0o600)
	if status := checkTarget(t, adapterA, path, target); status.State != StateDamaged {
		t.Errorf("status = %v (%s), want damaged", status.State, status.Detail)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if status := checkTarget(t, adapterA, path, target); status.State != StateMissing {
		t.Errorf("status = %v (%s), want missing for a missing file", status.State, status.Detail)
	}
}

func checkTarget(t *testing.T, adapter Adapter, path string, target *Target) Status {
	t.Helper()
	statuses := adapter.Check(Record{Targets: map[string]*Target{path: target}})
	if len(statuses) != 1 {
		t.Fatalf("Check returned %d statuses, want 1", len(statuses))
	}
	return statuses[0].Status
}

func TestClaudeDetect(t *testing.T) {
	env := testEnv(t)
	adapter := NewClaude(env)
	if got := adapter.Detect(); got.Installed {
		t.Errorf("Detect = %+v, want not installed", got)
	}

	writeSettings(t, testPath(env), []byte("{}\n"), 0o600)
	got := adapter.Detect()
	if !got.Installed {
		t.Errorf("Detect = %+v, want installed", got)
	}
	if want := filepath.Join(env.Home, ".claude"); got.Location != want {
		t.Errorf("Location = %q, want %q", got.Location, want)
	}
}

func TestShellQuote(t *testing.T) {
	tests := map[string]string{
		"/usr/local/bin/crucible":  "'/usr/local/bin/crucible'",
		"/home/me/my bin/crucible": "'/home/me/my bin/crucible'",
		"/home/me/it's/crucible":   `'/home/me/it'\''s/crucible'`,
		"":                         "''",
	}
	for in, want := range tests {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClaudeCommandRequiresAbsoluteBinary(t *testing.T) {
	adapter := NewClaude(Env{Home: t.TempDir(), BinaryPath: "crucible"})
	_, _, err := adapter.PlanAdd(AddOptions{SettingsPath: testPath(adapter.env)})
	if err == nil {
		t.Fatal("PlanAdd accepted a relative binary path")
	}
	if !strings.Contains(err.Error(), "not absolute") {
		t.Errorf("error = %q, want it to say the path is not absolute", err)
	}
}

func TestIsCrucibleCommand(t *testing.T) {
	suffix := claudeHookSuffix
	tests := []struct {
		name    string
		command string
		want    bool
	}{
		{"quoted crucible", "'/usr/local/bin/crucible'" + suffix, true},
		{"versioned crucible", "'/opt/crucible/0.2.0/bin/crucible'" + suffix, true},
		{"windows-style name", "'/opt/crucible.exe'" + suffix, true},
		{"release artifact name", "'/opt/crucible-linux-amd64'" + suffix, true},
		{"release artifact underscore", "'/opt/crucible_darwin_arm64'" + suffix, true},
		{"release artifact exe", "'/opt/crucible-windows-amd64.exe'" + suffix, true},
		{"escaped quote", `'/home/me/it'\''s/crucible'` + suffix, true},
		{"unquoted", "/usr/local/bin/crucible" + suffix, false},
		{"different program", "'/opt/x/not-crucible'" + suffix, false},
		{"different program with artifact name", "'/opt/x/not-crucible-linux-amd64'" + suffix, false},
		{"crucible-like without separator", "'/opt/crucible2'" + suffix, false},
		{"other program", "'/usr/bin/other'" + suffix, false},
		{"relative path", "'relative/crucible'" + suffix, false},
		{"extra space", "'/usr/local/bin/crucible'  hook >/dev/null 2>&1 || true", false},
		{"old suffix quoted crucible", "'/usr/local/bin/crucible'" + claudeHookOldSuffix, true},
		{"old suffix unquoted", "/usr/local/bin/crucible" + claudeHookOldSuffix, false},
		{"no suffix", "'/usr/local/bin/crucible'", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isCrucibleCommand(tt.command); got != tt.want {
				t.Errorf("isCrucibleCommand(%q) = %v, want %v", tt.command, got, tt.want)
			}
		})
	}
}

// TestClaudeVersionedBinaryNameIsCurrentAndRemovable checks a binary whose
// file name is a release artifact (crucible-linux-amd64) rather than plain
// crucible: a second add is a no-op, and remove recognises the hooks by their
// command shape even without the saved entries.
func TestClaudeVersionedBinaryNameIsCurrentAndRemovable(t *testing.T) {
	env := testEnv(t)
	env.BinaryPath = filepath.Join(env.Home, "bin", "crucible-linux-amd64")
	path := testPath(env)
	writeSettings(t, path, []byte("{}\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	changes, _, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     target,
		Answers:      Answers{Hooks: true},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("second PlanAdd: %v", err)
	}
	if len(changes) != 0 {
		t.Errorf("second PlanAdd returned %d changes, want none", len(changes))
	}
	backups, err := filepath.Glob(filepath.Join(env.BackupDir(), "*.bak"))
	if err != nil {
		t.Fatalf("glob backups: %v", err)
	}
	if len(backups) != 1 {
		t.Errorf("backups = %v, want one; a second add must not write another", backups)
	}

	// Clear the recorded entries: the installed command shape alone must let
	// remove find and delete the hooks.
	noEntries := *target
	noEntries.Entries = nil
	noEntries.BackupPath = ""
	changes, err = adapter.PlanRemove(
		Record{Targets: map[string]*Target{path: &noEntries}},
		RemoveOptions{SettingsPath: path},
	)
	if err != nil {
		t.Fatalf("PlanRemove without entries: %v", err)
	}
	for _, change := range changes {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
	}
	if got := readSettings(t, path); bytes.Contains(got, []byte(claudeHookSuffix)) {
		t.Errorf("hooks remain after remove by command shape:\n%s", got)
	}
}

func TestClaudeLeavesUserHooksWithTheSuffix(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	userCommands := []string{
		"/usr/bin/other" + claudeHookOldSuffix,
		"/usr/local/bin/crucible" + claudeHookOldSuffix,
		"'/opt/x/not-crucible'" + claudeHookOldSuffix,
		"/usr/bin/other" + claudeHookSuffix,
		"/usr/local/bin/crucible" + claudeHookSuffix,
		"'/opt/x/not-crucible'" + claudeHookSuffix,
	}

	groups := make([]*jsonValue, 0, len(userCommands))
	for _, command := range userCommands {
		groups = append(groups, objectValue(
			jsonMember{key: "matcher", val: stringValue("*")},
			jsonMember{key: "hooks", val: arrayValue(objectValue(
				jsonMember{key: "type", val: stringValue("command")},
				jsonMember{key: "command", val: stringValue(command)},
			))},
		))
	}
	doc := objectValue(jsonMember{key: "hooks", val: objectValue(
		jsonMember{key: "PreToolUse", val: arrayValue(groups...)},
	)})
	writeSettings(t, path, encodeJSON(doc), 0o600)

	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	installed := readSettings(t, path)
	for _, command := range userCommands {
		if !bytes.Contains(installed, []byte(command)) {
			t.Errorf("add removed the user's hook %q:\n%s", command, installed)
		}
	}

	// Force the targeted removal path by editing the file after add.
	edited, err := parseJSON(installed)
	if err != nil {
		t.Fatalf("parse installed: %v", err)
	}
	edited.setMember("model", stringValue("opus"))
	writeSettings(t, path, encodeJSON(edited), 0o600)

	applyRemove(t, env, adapter, path, target)
	removed := readSettings(t, path)
	for _, command := range userCommands {
		if !bytes.Contains(removed, []byte(command)) {
			t.Errorf("remove removed the user's hook %q:\n%s", command, removed)
		}
	}
}

func TestClaudeReplacesQuotedCruciblePath(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	oldCommand := "'/opt/old/crucible' hook 2>/dev/null || true"
	doc := objectValue(jsonMember{key: "hooks", val: objectValue(
		jsonMember{key: "PreToolUse", val: arrayValue(objectValue(
			jsonMember{key: "matcher", val: stringValue("*")},
			jsonMember{key: "hooks", val: arrayValue(objectValue(
				jsonMember{key: "type", val: stringValue("command")},
				jsonMember{key: "command", val: stringValue(oldCommand)},
				jsonMember{key: "timeout", val: numberValue("5")},
			))},
		))},
	)})
	writeSettings(t, path, encodeJSON(doc), 0o600)

	adapter := NewClaude(env)
	changes, _, err := adapter.PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanAdd returned %d changes, want 1", len(changes))
	}
	newData := string(changes[0].New)
	if strings.Contains(newData, "/opt/old/crucible") {
		t.Error("the old crucible path was not replaced")
	}
	if !strings.Contains(newData, env.BinaryPath) {
		t.Errorf("the new binary path %q is missing:\n%s", env.BinaryPath, newData)
	}
	if strings.Contains(newData, claudeHookOldSuffix) {
		t.Errorf("the old hook suffix was not replaced:\n%s", newData)
	}
	if !strings.Contains(newData, claudeHookSuffix) {
		t.Errorf("the new hook suffix is missing:\n%s", newData)
	}
}

// TestClaudeCheckOldSuffixIsOutOfDate verifies that the round-2 suffix is still
// recognized as crucible's, so add replaces it, but Check calls it out of date.
func TestClaudeCheckOldSuffixIsOutOfDate(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	oldCommand := shellQuote(env.BinaryPath) + claudeHookOldSuffix
	doc := objectValue(jsonMember{key: "hooks", val: objectValue(
		jsonMember{key: "PreToolUse", val: arrayValue(objectValue(
			jsonMember{key: "matcher", val: stringValue("*")},
			jsonMember{key: "hooks", val: arrayValue(objectValue(
				jsonMember{key: "type", val: stringValue(claudeHookType)},
				jsonMember{key: "command", val: stringValue(oldCommand)},
				jsonMember{key: "timeout", val: numberValue("5")},
			))},
		))},
	)})
	writeSettings(t, path, encodeJSON(doc), 0o600)

	target := Target{
		Path:    path,
		Entries: []Entry{{Event: "PreToolUse", Matcher: "*", Command: oldCommand, Timeout: 5}},
	}
	statuses := NewClaude(env).Check(Record{Targets: map[string]*Target{path: &target}})
	if len(statuses) != 1 {
		t.Fatalf("Check returned %d statuses, want 1", len(statuses))
	}
	if statuses[0].Status.State != StateOutOfDate {
		t.Errorf("state = %s, want %s", statuses[0].Status.State, StateOutOfDate)
	}
}

// TestClaudeInstallsEveryEventAndMatcher checks the full event set and each
// matcher, so a missing Stop event or a PreToolUse without "*" fails.
func TestClaudeInstallsEveryEventAndMatcher(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{}\n"), 0o600)

	applyAddPlan(t, env, NewClaude(env), path, nil)

	doc, err := parseJSON(readSettings(t, path))
	if err != nil {
		t.Fatalf("parse installed file: %v", err)
	}
	hooks, err := settingsHooks(doc)
	if err != nil {
		t.Fatalf("settingsHooks: %v", err)
	}
	// The expected set is written out here rather than read from claudeEvents,
	// so dropping an event from the production list fails the test.
	wantEvents := []claudeEvent{
		{name: "SessionStart"},
		{name: "SessionEnd"},
		{name: "UserPromptSubmit"},
		{name: "PreToolUse", matcher: "*"},
		{name: "PostToolUse", matcher: "*"},
		{name: "PostToolUseFailure", matcher: "*"},
		{name: "SubagentStart"},
		{name: "SubagentStop"},
		{name: "Stop"},
	}
	wantCommand := shellQuote(env.BinaryPath) + claudeHookSuffix
	for _, ev := range wantEvents {
		arr, ok := hooks.member(ev.name)
		if !ok {
			t.Errorf("%s is not installed", ev.name)
			continue
		}
		found := false
		for _, group := range arr.arr {
			groupHooks, ok := group.member("hooks")
			if !ok {
				continue
			}
			for _, hook := range groupHooks.arr {
				cmd, ok := hookCommandOf(hook)
				if !ok || cmd != wantCommand {
					continue
				}
				if !groupHasMatcher(group, ev.matcher) {
					t.Errorf("%s hook has the wrong matcher; want %q", ev.name, ev.matcher)
					continue
				}
				timeout, ok := hook.member("timeout")
				if !ok || timeout.kind != jsonNumber || timeout.number != "5" {
					t.Errorf("%s hook has the wrong timeout", ev.name)
				}
				found = true
			}
		}
		if !found {
			t.Errorf("%s has no current crucible hook", ev.name)
		}
	}
}

func TestIsTemporaryBinaryPath(t *testing.T) {
	const home = "/home/test-user"
	tests := []struct {
		name   string
		home   string
		tmpdir string
		path   string
		want   bool
	}{
		{"under temp", home, "/tmp", filepath.Join("/tmp", "crucible"), true},
		{"go-build under temp", home, "/tmp", filepath.Join("/tmp", "go-build123", "exe", "crucible"), true},
		{"go-build elsewhere", home, "/tmp", "/opt/go-build123/exe/crucible", true},
		{"go-builder folder", home, "/tmp", "/home/user/src/go-builder/bin/crucible", false},
		{"go-build without digits", home, "/tmp", "/opt/go-build/exe/crucible", false},
		{"go-build with letters", home, "/tmp", "/opt/go-buildXYZ/exe/crucible", false},
		{"tmp", home, "/tmp", "/tmp/crucible", true},
		{"var tmp", home, "/tmp", "/var/tmp/crucible", true},
		{"private tmp", home, "/tmp", "/private/tmp/crucible", true},
		{"private var folders", home, "/tmp", "/private/var/folders/xy/crucible", true},
		{"var folders", home, "/tmp", "/var/folders/xy/crucible", true},
		{"dev shm", home, "/tmp", "/dev/shm/crucible", true},
		{"run user", home, "/tmp", filepath.Join("/run/user", strconv.Itoa(currentUID()), "crucible"), true},
		{"normal path", home, "/tmp", "/usr/local/bin/crucible", false},
		{"versioned path", home, "/tmp", "/opt/crucible/0.2.0/bin/crucible", false},
		// When TMPDIR names the home folder itself, the home folder is not
		// temporary: otherwise every binary under home would be refused. A
		// binary elsewhere under a hard-coded temp folder is still refused.
		{"home equals tmpdir", "/tmp", "/tmp", "/tmp/crucible", false},
		{"home equals tmpdir normal path", "/tmp", "/tmp", "/usr/local/bin/crucible", false},
		{"home equals tmpdir var tmp", "/tmp", "/tmp", "/var/tmp/crucible", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", tt.home)
			t.Setenv("TMPDIR", tt.tmpdir)
			if got := isTemporaryBinaryPath(tt.path); got != tt.want {
				t.Errorf("isTemporaryBinaryPath(%q) with HOME=%q TMPDIR=%q = %v, want %v", tt.path, tt.home, tt.tmpdir, got, tt.want)
			}
		})
	}
}

// TestIsTemporaryBinaryPathFixedDirs checks that the usual temporary folders
// are refused even when TMPDIR points somewhere else.
func TestIsTemporaryBinaryPathFixedDirs(t *testing.T) {
	base, err := os.MkdirTemp("/dev/shm", "crucible-tmpdir-")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	defer func() { _ = os.RemoveAll(base) }()
	t.Setenv("HOME", "/home/test-user")
	t.Setenv("TMPDIR", base)

	if !isTemporaryBinaryPath(filepath.Join(base, "crucible")) {
		t.Errorf("isTemporaryBinaryPath under TMPDIR %q = false", base)
	}
	// Hard-coded so dropping a folder from the production list fails here.
	for _, dir := range []string{"/tmp", "/var/tmp", "/private/tmp", "/private/var/folders", "/var/folders"} {
		if !isTemporaryBinaryPath(filepath.Join(dir, "crucible")) {
			t.Errorf("isTemporaryBinaryPath under %q = false while TMPDIR is %q", dir, base)
		}
	}
	if isTemporaryBinaryPath("/usr/local/bin/crucible") {
		t.Error("isTemporaryBinaryPath accepted a normal path")
	}
}

// TestIsTemporaryBinaryPathResolved checks a binary reached through a symlinked
// temporary folder that TMPDIR names by its other path.
func TestIsTemporaryBinaryPathResolved(t *testing.T) {
	base, err := os.MkdirTemp("/dev/shm", "crucible-resolve-")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	defer func() { _ = os.RemoveAll(base) }()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	t.Setenv("HOME", "/home/test-user")
	t.Setenv("TMPDIR", linkDir)

	binary := filepath.Join(realDir, "crucible")
	if !isTemporaryBinaryPath(binary) {
		t.Errorf("isTemporaryBinaryPath(%q) = false; TMPDIR resolves to %q", binary, realDir)
	}
}

// TestIsTemporaryBinaryPathResolvedBinary checks a binary that is itself a
// symlink from outside a temporary folder into one.
func TestIsTemporaryBinaryPathResolvedBinary(t *testing.T) {
	linkDir, err := os.MkdirTemp("/dev/shm", "crucible-link-")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	defer func() { _ = os.RemoveAll(linkDir) }()
	t.Setenv("HOME", "/home/test-user")
	t.Setenv("TMPDIR", "/tmp")

	target := filepath.Join(t.TempDir(), "crucible")
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil { // #nosec G306 -- test executable.
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(linkDir, "crucible")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if !isTemporaryBinaryPath(link) {
		t.Errorf("isTemporaryBinaryPath(%q) = false; it resolves to %q", link, target)
	}
}

// TestIsTemporaryBinaryPathIgnoresRootAndHomeTMPDIR checks that a TMPDIR of
// "/" or of the home folder does not make every binary temporary.
func TestIsTemporaryBinaryPathIgnoresRootAndHomeTMPDIR(t *testing.T) {
	const home = "/home/test-user"
	tempHome := t.TempDir()

	t.Setenv("TMPDIR", string(filepath.Separator))
	if isTemporaryBinaryPathForHome(filepath.Join(home, "bin", "crucible"), home) {
		t.Error("a binary under home was refused while TMPDIR was /")
	}
	if isTemporaryBinaryPathForHome("/usr/local/bin/crucible", home) {
		t.Error("a binary outside home was refused while TMPDIR was /")
	}

	t.Setenv("TMPDIR", home)
	if isTemporaryBinaryPathForHome(filepath.Join(home, "bin", "crucible"), home) {
		t.Error("a binary under home was refused while TMPDIR was the home folder")
	}

	// A real temporary folder under home is still refused.
	tmp := filepath.Join(home, "tmp")
	t.Setenv("TMPDIR", tmp)
	if !isTemporaryBinaryPathForHome(filepath.Join(tmp, "crucible"), home) {
		t.Errorf("a binary under TMPDIR %q was not refused", tmp)
	}

	// A home folder that itself sits under a temporary folder (as t.TempDir
	// does) must still be usable.
	for _, dir := range []string{string(filepath.Separator), tempHome} {
		t.Setenv("TMPDIR", dir)
		if isTemporaryBinaryPathForHome(filepath.Join(tempHome, "bin", "crucible"), tempHome) {
			t.Errorf("a binary under temp home %q was refused while TMPDIR was %q", tempHome, dir)
		}
	}
}

// TestClaudeAllowsBinaryWhenTMPDIRIsRootOrHome checks the adapter end to end
// with a TMPDIR that would otherwise refuse its binary.
func TestClaudeAllowsBinaryWhenTMPDIRIsRootOrHome(t *testing.T) {
	const home = "/home/test-user"
	binary := filepath.Join(home, "bin", "crucible")
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	tempHome := t.TempDir()

	for _, tmp := range []string{string(filepath.Separator), home} {
		t.Run("TMPDIR="+tmp, func(t *testing.T) {
			t.Setenv("TMPDIR", tmp)
			adapter := NewClaude(Env{Home: home, BinaryPath: binary})
			if _, _, err := adapter.PlanAdd(AddOptions{SettingsPath: settingsPath, Now: time.Now()}); err != nil {
				t.Fatalf("PlanAdd with TMPDIR %q: %v", tmp, err)
			}
		})
	}

	// The same holds when the home folder is itself under a temporary folder.
	t.Setenv("TMPDIR", tempHome)
	adapter := NewClaude(Env{
		Home:       tempHome,
		BinaryPath: filepath.Join(tempHome, "bin", "crucible"),
	})
	if _, _, err := adapter.PlanAdd(AddOptions{
		SettingsPath: filepath.Join(tempHome, ".claude", "settings.json"),
		Now:          time.Now(),
	}); err != nil {
		t.Fatalf("PlanAdd with a temp home and TMPDIR=home: %v", err)
	}
}

func TestClaudeRefusesTemporaryBinary(t *testing.T) {
	home := t.TempDir()
	path := testPath(Env{Home: home})
	writeSettings(t, path, []byte("{}\n"), 0o600)

	tests := []struct {
		name string
		bin  string
	}{
		{"under temp", filepath.Join(t.TempDir(), "crucible")},
		{"go-build element", "/opt/go-build123/exe/crucible"},
		{"dev shm", "/dev/shm/crucible"},
		{"run user", filepath.Join("/run/user", strconv.Itoa(currentUID()), "crucible")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter := NewClaude(Env{Home: home, BinaryPath: tt.bin})
			_, _, err := adapter.PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()})
			if err == nil {
				t.Fatal("PlanAdd accepted a temporary binary path")
			}
			if !strings.Contains(err.Error(), "install crucible first") {
				t.Errorf("error = %q, want the install-first message", err)
			}
			if got := readSettings(t, path); string(got) != "{}\n" {
				t.Errorf("the file was modified: %q", got)
			}
		})
	}

	t.Run("tmp while TMPDIR is elsewhere", func(t *testing.T) {
		base, err := os.MkdirTemp("/dev/shm", "crucible-refuse-")
		if err != nil {
			t.Skipf("no /dev/shm: %v", err)
		}
		defer func() { _ = os.RemoveAll(base) }()
		t.Setenv("TMPDIR", base)

		adapter := NewClaude(Env{Home: home, BinaryPath: "/tmp/crucible"})
		_, _, err = adapter.PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()})
		if err == nil {
			t.Fatal("PlanAdd accepted /tmp/crucible while TMPDIR was elsewhere")
		}
	})

	adapter := NewClaude(Env{Home: home, BinaryPath: filepath.Join(t.TempDir(), "crucible"), AllowTemporaryBinary: true})
	if _, _, err := adapter.PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()}); err != nil {
		t.Errorf("PlanAdd with AllowTemporaryBinary: %v", err)
	}
}

func TestExecutablePathPrefersPATH(t *testing.T) {
	oldExecutable := osExecutable
	t.Cleanup(func() { osExecutable = oldExecutable })

	root := t.TempDir()
	realPath := filepath.Join(root, "real", "crucible")
	writeExecutable(t, realPath)
	pathDir := filepath.Join(root, "path")
	if err := os.MkdirAll(pathDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	linkPath := filepath.Join(pathDir, "crucible")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	osExecutable = func() (string, error) { return realPath, nil }
	t.Setenv("PATH", pathDir)

	if got := executablePath(); got != linkPath {
		t.Errorf("executablePath = %q, want the PATH location %q", got, linkPath)
	}

	// A PATH entry that is a different file is not used.
	otherPath := filepath.Join(root, "other", "crucible")
	writeExecutable(t, otherPath)
	if err := os.Remove(linkPath); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.Symlink(otherPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if got := executablePath(); got != realPath {
		t.Errorf("executablePath = %q, want the running path %q", got, realPath)
	}
}

func TestClaudeSymlinkBinaryIsHealthy(t *testing.T) {
	root := t.TempDir()
	realPath := filepath.Join(root, "real", "crucible")
	writeExecutable(t, realPath)
	linkPath := filepath.Join(root, "link", "crucible")
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	env := Env{Home: t.TempDir(), BinaryPath: realPath, AllowTemporaryBinary: true}
	path := testPath(env)
	writeSettings(t, path, []byte("{}\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	linkEnv := env
	linkEnv.BinaryPath = linkPath
	if status := checkTarget(t, NewClaude(linkEnv), path, target); status.State != StateSetUp {
		t.Errorf("status via symlink = %v (%s), want set up", status.State, status.Detail)
	}

	changes, _, err := NewClaude(linkEnv).PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     target,
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd via symlink: %v", err)
	}
	if len(changes) != 0 {
		t.Errorf("PlanAdd via symlink returned %d changes, want none", len(changes))
	}

	otherPath := filepath.Join(root, "other", "crucible")
	writeExecutable(t, otherPath)
	otherEnv := env
	otherEnv.BinaryPath = otherPath
	if status := checkTarget(t, NewClaude(otherEnv), path, target); status.State != StateOutOfDate {
		t.Errorf("status via another binary = %v (%s), want out of date", status.State, status.Detail)
	}
}

func TestClaudeReformatDetection(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		wantReform bool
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
			wantReform: true,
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
			wantReform: false,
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
			wantReform: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testEnv(t)
			path := testPath(env)
			writeSettings(t, path, []byte(tt.content), 0o600)

			changes, record, err := NewClaude(env).PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()})
			if err != nil {
				t.Fatalf("PlanAdd: %v", err)
			}
			if len(changes) == 0 {
				t.Fatal("PlanAdd returned no changes")
			}
			if record.Reformat != tt.wantReform {
				t.Errorf("Reformat = %v, want %v", record.Reformat, tt.wantReform)
			}
		})
	}
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil { // #nosec G306 -- test executable.
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o755); err != nil { // #nosec G302 -- test executable.
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func objectKeys(v *jsonValue) []string {
	keys := make([]string, len(v.obj))
	for i, m := range v.obj {
		keys[i] = m.key
	}
	return keys
}

func TestHasGoBuildElement(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{"real build cache", "/tmp/go-build1234567/b001/exe/crucible", true},
		{"go-builder folder", "/home/user/src/go-builder/bin/crucible", false},
		{"literal go-build", "/opt/go-build/exe/crucible", false},
		{"letters after go-build", "/opt/go-buildXYZ/exe/crucible", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasGoBuildElement(tt.path); got != tt.want {
				t.Errorf("hasGoBuildElement(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

// TestClaudeRemoveAfterSecondAddDropsCreatedStructures is the round-4 item 1
// case: a content-based remove after a second add must still remove the hooks
// object and event arrays the first add created.
func TestClaudeRemoveAfterSecondAddDropsCreatedStructures(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)

	adapterA := NewClaude(Env{
		Home:                 env.Home,
		BinaryPath:           filepath.Join(env.Home, "a", "crucible"),
		AllowTemporaryBinary: true,
	})
	targetA := applyAddPlan(t, env, adapterA, path, nil)
	if !targetA.CreatedHooksObject {
		t.Fatal("the first add did not record that it created the hooks object")
	}
	if len(targetA.CreatedEventGroups) != len(claudeEvents) {
		t.Fatalf("the first add recorded %d created events, want %d", len(targetA.CreatedEventGroups), len(claudeEvents))
	}

	doc := readSettingsDoc(t, path)
	doc.setMember("model", stringValue("opus"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	adapterB := NewClaude(Env{
		Home:                 env.Home,
		BinaryPath:           filepath.Join(env.Home, "b", "crucible"),
		AllowTemporaryBinary: true,
	})
	targetB := applyAddPlan(t, env, adapterB, path, targetA)
	if !targetB.CreatedHooksObject {
		t.Error("the second add lost created_hooks_object")
	}
	if len(targetB.CreatedEventGroups) != len(claudeEvents) {
		t.Errorf("the second add recorded %d created events, want %d", len(targetB.CreatedEventGroups), len(claudeEvents))
	}

	applyRemove(t, env, adapterB, path, targetB)

	got := readSettings(t, path)
	removed := readSettingsDoc(t, path)
	if _, ok := removed.member("hooks"); ok {
		t.Errorf("the hooks object remains with empty arrays:\n%s", got)
	}
	if model, ok := removed.member("model"); !ok || model.str != "opus" {
		t.Errorf("the hand edit was lost:\n%s", got)
	}
}

// TestClaudeRemoveAfterSecondAddKeepsUserStop checks that a user's own Stop
// hook survives the same sequence, and only the eight arrays crucible created
// are removed.
func TestClaudeRemoveAfterSecondAddKeepsUserStop(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	userCommand := "notify-send done"
	writeSettings(t, path, []byte(`{
  "hooks": {
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "notify-send done"
          }
        ]
      }
    ]
  }
}
`), 0o600)

	adapterA := NewClaude(Env{
		Home:                 env.Home,
		BinaryPath:           filepath.Join(env.Home, "a", "crucible"),
		AllowTemporaryBinary: true,
	})
	targetA := applyAddPlan(t, env, adapterA, path, nil)
	if targetA.CreatedHooksObject {
		t.Error("the first add recorded that it created the hooks object although the user had one")
	}
	if contains(targetA.CreatedEventGroups, "Stop") {
		t.Error("the first add recorded Stop as created although the user had it")
	}
	if len(targetA.CreatedEventGroups) != len(claudeEvents)-1 {
		t.Errorf("the first add recorded %d created events, want %d", len(targetA.CreatedEventGroups), len(claudeEvents)-1)
	}

	doc := readSettingsDoc(t, path)
	doc.setMember("model", stringValue("opus"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	adapterB := NewClaude(Env{
		Home:                 env.Home,
		BinaryPath:           filepath.Join(env.Home, "b", "crucible"),
		AllowTemporaryBinary: true,
	})
	targetB := applyAddPlan(t, env, adapterB, path, targetA)
	if targetB.CreatedHooksObject {
		t.Error("the second add lost the fact that the user owned the hooks object")
	}
	if contains(targetB.CreatedEventGroups, "Stop") {
		t.Error("the second add marked the user's Stop as created")
	}
	for _, ev := range claudeEvents {
		if ev.name == "Stop" {
			continue
		}
		if !contains(targetB.CreatedEventGroups, ev.name) {
			t.Errorf("the second add lost the created marker for %s", ev.name)
		}
	}

	applyRemove(t, env, adapterB, path, targetB)

	got := readSettings(t, path)
	removed := readSettingsDoc(t, path)
	hooks, ok := removed.member("hooks")
	if !ok {
		t.Fatalf("remove dropped the user's hooks object:\n%s", got)
	}
	stop, ok := hooks.member("Stop")
	if !ok {
		t.Fatalf("remove dropped the user's Stop array:\n%s", got)
	}
	if len(stop.arr) == 0 {
		t.Errorf("remove emptied the user's Stop array:\n%s", got)
	}
	if !strings.Contains(string(got), userCommand) {
		t.Errorf("remove dropped the user's Stop hook:\n%s", got)
	}
	for _, ev := range claudeEvents {
		if ev.name == "Stop" {
			continue
		}
		if _, ok := hooks.member(ev.name); ok {
			t.Errorf("the %s array crucible created remains:\n%s", ev.name, got)
		}
	}
	if model, ok := removed.member("model"); !ok || model.str != "opus" {
		t.Errorf("the hand edit was lost:\n%s", got)
	}
}

// TestClaudeAddRewritesOldSuffixForSameBinary kills the mutant that treats an
// old-suffix entry as current when the binary path matches.
func TestClaudeAddRewritesOldSuffixForSameBinary(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	oldCommand := shellQuote(env.BinaryPath) + claudeHookOldSuffix

	doc := objectValue(jsonMember{key: "hooks", val: objectValue()})
	hooks, _ := doc.member("hooks")
	for _, ev := range claudeEvents {
		hooks.setMember(ev.name, arrayValue(hookGroup(ev.matcher, oldCommand)))
	}
	writeSettings(t, path, encodeJSON(doc), 0o600)

	changes, _, err := NewClaude(env).PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanAdd returned %d changes, want 1; the old-suffix entries must be rewritten", len(changes))
	}
	newData := string(changes[0].New)
	if strings.Contains(newData, claudeHookOldSuffix) {
		t.Errorf("the old suffix remains:\n%s", newData)
	}
	if !strings.Contains(newData, claudeHookSuffix) {
		t.Errorf("the new suffix is missing:\n%s", newData)
	}
}

// TestClaudeRemoveUnrecordedCrucibleShapedHook kills the mutant that removes
// only recorded entries during content removal.
func TestClaudeRemoveUnrecordedCrucibleShapedHook(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{}\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	otherPath := "/opt/other/crucible"
	otherCommand := shellQuote(otherPath) + claudeHookSuffix
	doc := readSettingsDoc(t, path)
	hooks, _ := doc.member("hooks")
	pre, _ := hooks.member("PreToolUse")
	pre.arr = append(pre.arr, hookGroup("*", otherCommand))
	// Force the content-removal path by editing after add.
	doc.setMember("model", stringValue("opus"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	changes, err := adapter.PlanRemove(
		Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path},
	)
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanRemove returned %d changes, want 1", len(changes))
	}
	for _, change := range changes {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
	}

	got := readSettings(t, path)
	if strings.Contains(string(got), otherPath) {
		t.Errorf("the unrecorded crucible-shaped hook remains:\n%s", got)
	}
}

// TestClaudeRemoveRecordedNonCrucibleHook kills the mutant that removes only
// crucible-shaped entries during content removal.
func TestClaudeRemoveRecordedNonCrucibleHook(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	userCommand := "user-audit.sh"
	writeSettings(t, path, []byte(`{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"user-audit.sh"}]}]}}`+"\n"), 0o600)

	target := &Target{
		Path:        path,
		AfterSHA256: "not-the-current-hash",
		Entries:     []Entry{{Event: "PreToolUse", Matcher: "Bash", Command: userCommand, Timeout: 5}},
	}
	changes, err := NewClaude(env).PlanRemove(
		Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path},
	)
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanRemove returned %d changes, want 1", len(changes))
	}
	for _, change := range changes {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
	}

	got := readSettings(t, path)
	if strings.Contains(string(got), userCommand) {
		t.Errorf("the recorded non-crucible hook remains:\n%s", got)
	}
}

// readSettingsDoc parses the settings file into the ordered tree.
func readSettingsDoc(t *testing.T, path string) *jsonValue {
	t.Helper()
	doc, err := parseJSON(readSettings(t, path))
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return doc
}

// hasCrucibleHook reports whether doc contains a hook that matches crucible's
// installed command shape.
func hasCrucibleHook(doc *jsonValue) bool {
	hooks, ok := doc.member("hooks")
	if !ok {
		return false
	}
	for _, m := range hooks.obj {
		for _, group := range m.val.arr {
			groupHooks, ok := group.member("hooks")
			if !ok {
				continue
			}
			for _, hook := range groupHooks.arr {
				if cmd, ok := hookCommandOf(hook); ok && isCrucibleCommand(cmd) {
					return true
				}
			}
		}
	}
	return false
}

// hasEmptyGroup reports whether event has a group whose hooks array is empty.
func hasEmptyGroup(doc *jsonValue, event string) bool {
	hooks, ok := doc.member("hooks")
	if !ok {
		return false
	}
	arr, ok := hooks.member(event)
	if !ok {
		return false
	}
	for _, group := range arr.arr {
		groupHooks, ok := group.member("hooks")
		if ok && len(groupHooks.arr) == 0 {
			return true
		}
	}
	return false
}

func TestContainsCrucibleEntries(t *testing.T) {
	crucibleCommand := "'/opt/crucible' hook >/dev/null 2>&1 || true"
	tests := []struct {
		name   string
		data   []byte
		target *Target
		want   bool
	}{
		{
			name:   "clean backup",
			data:   []byte(`{"model": "opus"}`),
			target: &Target{},
			want:   false,
		},
		{
			name:   "crucible-shaped hook",
			data:   []byte(`{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"` + crucibleCommand + `"}]}]}}`),
			target: &Target{},
			want:   true,
		},
		{
			name:   "empty backup",
			data:   []byte{},
			target: &Target{},
			want:   false,
		},
		{
			name:   "unparsable backup",
			data:   []byte("{"),
			target: &Target{},
			want:   true,
		},
		{
			name:   "recorded user hook",
			data:   []byte(`{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"user-audit.sh"}]}]}}`),
			target: &Target{Entries: []Entry{{Event: "PreToolUse", Command: "user-audit.sh"}}},
			want:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containsCrucibleEntries(tt.data, tt.target); got != tt.want {
				t.Errorf("containsCrucibleEntries = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestClaudeRemoveAfterDirtyBackupSequence is the round-3 H1 case: add on a new
// file, hand edit it, add from a second binary (whose backup contains the first
// binary's hooks), then remove. The backup must not be restored, because that
// would put the first binary's hooks back and lose the hand edit.
func TestClaudeRemoveAfterDirtyBackupSequence(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)

	adapterA := NewClaude(Env{
		Home:                 env.Home,
		BinaryPath:           filepath.Join(env.Home, "a", "crucible"),
		AllowTemporaryBinary: true,
	})
	targetA := applyAddPlan(t, env, adapterA, path, nil)

	doc := readSettingsDoc(t, path)
	doc.setMember("model", stringValue("opus"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	adapterB := NewClaude(Env{
		Home:                 env.Home,
		BinaryPath:           filepath.Join(env.Home, "b", "crucible"),
		AllowTemporaryBinary: true,
	})
	targetB := applyAddPlan(t, env, adapterB, path, targetA)
	if targetB.BackupPath == "" {
		t.Fatal("the second add recorded no backup")
	}
	if !containsCrucibleEntries(readSettings(t, targetB.BackupPath), targetB) {
		t.Fatal("test setup: the second add's backup should contain the first binary's hooks")
	}

	applyRemove(t, env, adapterB, path, targetB)

	got := readSettings(t, path)
	removed := readSettingsDoc(t, path)
	if model, ok := removed.member("model"); !ok || model.str != "opus" {
		t.Errorf("the hand edit was lost:\n%s", got)
	}
	if hasCrucibleHook(removed) {
		t.Errorf("crucible hooks remain after remove:\n%s", got)
	}
}

func TestClaudeRemoveDirtyBackupNote(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)

	adapterA := NewClaude(Env{
		Home:                 env.Home,
		BinaryPath:           filepath.Join(env.Home, "a", "crucible"),
		AllowTemporaryBinary: true,
	})
	targetA := applyAddPlan(t, env, adapterA, path, nil)

	doc := readSettingsDoc(t, path)
	doc.setMember("model", stringValue("opus"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	adapterB := NewClaude(Env{
		Home:                 env.Home,
		BinaryPath:           filepath.Join(env.Home, "b", "crucible"),
		AllowTemporaryBinary: true,
	})
	targetB := applyAddPlan(t, env, adapterB, path, targetA)

	var note string
	changes, err := adapterB.PlanRemove(
		Record{Targets: map[string]*Target{path: targetB}},
		RemoveOptions{SettingsPath: path, Note: &note},
	)
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	if !strings.Contains(note, "still contains crucible hooks") {
		t.Errorf("note = %q, want a dirty-backup note", note)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanRemove returned %d changes, want 1", len(changes))
	}
}

func TestClaudeRemoveMissingBackup(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{\"model\": \"opus\"}\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)
	if target.BackupPath == "" {
		t.Fatal("add recorded no backup")
	}
	if err := os.Remove(target.BackupPath); err != nil {
		t.Fatalf("remove backup: %v", err)
	}

	var note string
	changes, err := adapter.PlanRemove(
		Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path, Note: &note},
	)
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	if !strings.Contains(note, "missing or unreadable") {
		t.Errorf("note = %q, want a missing-backup note", note)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanRemove returned %d changes, want 1", len(changes))
	}
	for _, change := range changes {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
	}

	got := readSettings(t, path)
	doc := readSettingsDoc(t, path)
	if hasCrucibleHook(doc) {
		t.Errorf("crucible hooks remain after remove:\n%s", got)
	}
	if model, ok := doc.member("model"); !ok || model.str != "opus" {
		t.Errorf("the user content was lost:\n%s", got)
	}
}

func TestClaudeRemoveMismatchedBackup(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{\"model\": \"opus\"}\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)
	if target.BackupPath == "" {
		t.Fatal("add recorded no backup")
	}
	writeSettings(t, target.BackupPath, []byte("{\"bogus\": true}\n"), 0o600)

	var note string
	changes, err := adapter.PlanRemove(
		Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path, Note: &note},
	)
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	if !strings.Contains(note, "does not match") {
		t.Errorf("note = %q, want a mismatched-backup note", note)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanRemove returned %d changes, want 1", len(changes))
	}
	for _, change := range changes {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
	}

	got := readSettings(t, path)
	doc := readSettingsDoc(t, path)
	if hasCrucibleHook(doc) {
		t.Errorf("crucible hooks remain after remove:\n%s", got)
	}
	if _, ok := doc.member("bogus"); ok {
		t.Errorf("remove restored the mismatched backup:\n%s", got)
	}
	if model, ok := doc.member("model"); !ok || model.str != "opus" {
		t.Errorf("the user content was lost:\n%s", got)
	}
}

func TestClaudeAddKeepsUserEmptyGroup(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"hooks":{"PreToolUse":[{"hooks":[]}]}}`+"\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	if !hasEmptyGroup(readSettingsDoc(t, path), "PreToolUse") {
		t.Error("add removed the user's empty group")
	}

	// Force the targeted removal path by editing the file after add.
	doc := readSettingsDoc(t, path)
	doc.setMember("model", stringValue("opus"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	applyRemove(t, env, adapter, path, target)
	if !hasEmptyGroup(readSettingsDoc(t, path), "PreToolUse") {
		t.Error("remove removed the user's empty group")
	}
}

func TestClaudeRemoveKeepsUserEmptyEventArray(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"model":"opus","hooks":{"PreToolUse":[]}}`+"\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	doc := readSettingsDoc(t, path)
	doc.setMember("extra", stringValue("kept"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	applyRemove(t, env, adapter, path, target)

	doc = readSettingsDoc(t, path)
	hooks, ok := doc.member("hooks")
	if !ok {
		t.Fatal("remove dropped the hooks object")
	}
	arr, ok := hooks.member("PreToolUse")
	if !ok {
		t.Fatal("remove dropped the user's empty PreToolUse array")
	}
	if len(arr.arr) != 0 {
		t.Errorf("PreToolUse has %d groups, want 0", len(arr.arr))
	}
	if extra, ok := doc.member("extra"); !ok || extra.str != "kept" {
		t.Errorf("the user's extra key was lost:\n%s", readSettings(t, path))
	}
}

func TestClaudeRemoveKeepsUserEmptyHooksObject(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"model":"opus","hooks":{}}`+"\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	doc := readSettingsDoc(t, path)
	doc.setMember("extra", stringValue("kept"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	applyRemove(t, env, adapter, path, target)

	doc = readSettingsDoc(t, path)
	hooks, ok := doc.member("hooks")
	if !ok {
		t.Fatal("remove dropped the user's hooks object")
	}
	if len(hooks.obj) != 0 {
		t.Errorf("hooks has %d members, want 0", len(hooks.obj))
	}
}

func TestClaudeRemoveDropsCreatedEmptyStructures(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"model":"opus"}`+"\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	doc := readSettingsDoc(t, path)
	doc.setMember("extra", stringValue("kept"))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	applyRemove(t, env, adapter, path, target)

	doc = readSettingsDoc(t, path)
	if _, ok := doc.member("hooks"); ok {
		t.Error("remove kept a hooks object crucible created")
	}
	if model, ok := doc.member("model"); !ok || model.str != "opus" {
		t.Error("the user's model was lost")
	}
	if extra, ok := doc.member("extra"); !ok || extra.str != "kept" {
		t.Error("the user's extra key was lost")
	}
}

func TestClaudeAddRejectsBOM(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	content := append([]byte{0xef, 0xbb, 0xbf}, []byte("{}")...)
	writeSettings(t, path, content, 0o600)

	_, _, err := NewClaude(env).PlanAdd(AddOptions{SettingsPath: path, Now: time.Now()})
	if err == nil {
		t.Fatal("PlanAdd accepted a byte-order mark")
	}
	if !strings.Contains(err.Error(), "byte-order mark") {
		t.Errorf("error = %q, want a BOM message", err)
	}
	if got := readSettings(t, path); !bytes.Equal(got, content) {
		t.Errorf("the file was modified: %q", got)
	}
}

func TestClaudeAddRemoveEmptyFile(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte{}, 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	if installed := readSettings(t, path); !bytes.Contains(installed, []byte("hook")) {
		t.Fatalf("add did not fill the empty file:\n%s", installed)
	}
	applyRemove(t, env, adapter, path, target)
	if got := readSettings(t, path); len(got) != 0 {
		t.Errorf("remove restored %d bytes, want 0: %q", len(got), got)
	}
}

func TestClaudeAddRemoveWhitespaceFile(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte("  \n\t\n")
	writeSettings(t, path, original, 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	applyRemove(t, env, adapter, path, target)
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("remove restored %q, want %q", got, original)
	}
}

func TestClaudeAddRemovesStaleEntryEvenWhenCurrentPresent(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{}\n"), 0o600)
	adapter := NewClaude(env)
	target := applyAddPlan(t, env, adapter, path, nil)

	stalePath := "/opt/old/crucible"
	staleCommand := shellQuote(stalePath) + claudeHookSuffix
	doc := readSettingsDoc(t, path)
	hooks, _ := doc.member("hooks")
	pre, _ := hooks.member("PreToolUse")
	pre.arr = append(pre.arr, objectValue(
		jsonMember{key: "matcher", val: stringValue("*")},
		jsonMember{key: "hooks", val: arrayValue(objectValue(
			jsonMember{key: "type", val: stringValue(claudeHookType)},
			jsonMember{key: "command", val: stringValue(staleCommand)},
			jsonMember{key: "timeout", val: numberValue("5")},
		))},
	))
	writeSettings(t, path, encodeJSON(doc), 0o600)

	changes, _, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     target,
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("PlanAdd returned %d changes, want 1 (the stale entry must be removed)", len(changes))
	}
	newData := string(changes[0].New)
	if strings.Contains(newData, stalePath) {
		t.Errorf("the stale crucible entry was kept:\n%s", newData)
	}
	if !strings.Contains(newData, shellQuote(env.BinaryPath)) {
		t.Errorf("the current binary path is missing:\n%s", newData)
	}
}

// topLevelTokenValues decodes data with json.Decoder.Token and returns the
// top-level keys in order, with each value's token stream. Unlike comparing
// decoded maps, this catches a changed key order.
func topLevelTokenValues(t *testing.T, data []byte) (keys []string, values map[string][]json.Token) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		t.Fatalf("decode %q: top-level token = %v, %v; want '{'", data, tok, err)
	}
	values = map[string][]json.Token{}
	for dec.More() {
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			t.Fatalf("decode key: %v", keyErr)
		}
		key, ok := keyTok.(string)
		if !ok {
			t.Fatalf("key token = %T, want a string", keyTok)
		}
		keys = append(keys, key)
		values[key] = valueTokens(t, dec)
	}
	if _, err := dec.Token(); err != nil {
		t.Fatalf("decode closing brace: %v", err)
	}
	return keys, values
}

// valueTokens reads one complete JSON value's tokens.
func valueTokens(t *testing.T, dec *json.Decoder) []json.Token {
	t.Helper()
	var tokens []json.Token
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("decode value: %v", err)
		}
		tokens = append(tokens, tok)
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
		if depth == 0 {
			return tokens
		}
	}
}
