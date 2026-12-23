package harness

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/setup"
)

// applyRoutePlan applies changes and records the backups, mirroring the CLI.
func applyRoutePlan(t *testing.T, env Env, changes []setup.Change, record Record, path string) *Target {
	t.Helper()
	target := record.Targets[path]
	if target == nil {
		t.Fatalf("record has no target for %s", path)
	}
	for _, change := range changes {
		backup, err := setup.Apply(change, env.BackupDir(), time.Now())
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if target.Route != nil && fileHashForTest(change.New) == target.Route.AfterSHA256 &&
			target.Route.BackupPath == "" {
			target.Route.BackupPath = backup
		} else if target.BackupPath == "" && change.Old != nil && target.BeforeSHA256 != "" {
			target.BackupPath = backup
		}
	}
	return target
}

func fileHashForTest(data []byte) string {
	return hashBytes(data)
}

func TestClaudeAddRouteAndRemoveRoundTrip(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte(`{
  "model": "opus",
  "env": {"EDITOR": "vim"}
}
`)
	writeSettings(t, path, original, 0o640)

	adapter := NewClaude(env)
	baseURL := "http://127.0.0.1:8803/anthropic"
	changes, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true, BaseURL: baseURL},
		Now:          time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	if len(changes) != 2 {
		t.Fatalf("PlanAdd returned %d changes, want 2 (hooks, then base URL)", len(changes))
	}
	target := applyRoutePlan(t, env, changes, record, path)

	installed := readSettings(t, path)
	if !bytes.Contains(installed, []byte(claudeHookSuffix)) {
		t.Fatalf("installed file has no hook command:\n%s", installed)
	}
	if !bytes.Contains(installed, []byte(`"ANTHROPIC_BASE_URL": "`+baseURL+`"`)) {
		t.Fatalf("installed file has no base URL:\n%s", installed)
	}
	if !bytes.Contains(installed, []byte(`"EDITOR": "vim"`)) {
		t.Errorf("installed file lost the user's env value:\n%s", installed)
	}

	removeChanges, err := adapter.PlanRemove(Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path})
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	for _, change := range removeChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply remove: %v", applyErr)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("round trip changed the file:\n got %q\nwant %q", got, original)
	}
}

func TestClaudeRouteOnOffRestoresHooksOnly(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte(`{"model":"opus"}` + "\n")
	writeSettings(t, path, original, 0o640)

	adapter := NewClaude(env)
	hooksChanges, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd hooks: %v", err)
	}
	target := applyRoutePlan(t, env, hooksChanges, record, path)
	hooksOnly := readSettings(t, path)

	baseURL := "http://127.0.0.1:8803/anthropic"
	onChanges, updated, err := adapter.PlanSetBaseURL(target, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: true,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL on: %v", err)
	}
	if len(onChanges) != 1 {
		t.Fatalf("route on returned %d changes, want 1", len(onChanges))
	}
	target = applyRoutePlan(t, env, onChanges, Record{Targets: map[string]*Target{path: updated}}, path)
	if !bytes.Contains(readSettings(t, path), []byte(baseURL)) {
		t.Fatal("route on did not write the base URL")
	}

	offChanges, updatedOff, err := adapter.PlanSetBaseURL(target, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: false,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL off: %v", err)
	}
	if len(offChanges) != 1 {
		t.Fatalf("route off returned %d changes, want 1", len(offChanges))
	}
	for _, change := range offChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply route off: %v", applyErr)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, hooksOnly) {
		t.Errorf("route off did not restore the hooks-only bytes:\n got %q\nwant %q", got, hooksOnly)
	}
	if updatedOff == nil || updatedOff.Route != nil {
		t.Errorf("updated target after route off = %+v, want no Route", updatedOff)
	}

	removeChanges, err := adapter.PlanRemove(Record{Targets: map[string]*Target{path: updatedOff}},
		RemoveOptions{SettingsPath: path})
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	for _, change := range removeChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply remove: %v", applyErr)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("remove did not restore the original bytes:\n got %q\nwant %q", got, original)
	}
}

func TestClaudeRouteOnPreservesFormatting(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte("{\n    \"model\": \"opus\",\n    \"env\": {\n        \"EDITOR\": \"vim\"\n    }\n}\n")
	writeSettings(t, path, original, 0o640)

	adapter := NewClaude(env)
	baseURL := "http://127.0.0.1:8803/anthropic"
	changes, updated, err := adapter.PlanSetBaseURL(nil, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: true,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL on: %v", err)
	}
	target := applyRoutePlan(t, env, changes, Record{Targets: map[string]*Target{path: updated}}, path)

	offChanges, _, err := adapter.PlanSetBaseURL(target, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: false,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL off: %v", err)
	}
	for _, change := range offChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply route off: %v", applyErr)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("route on/off did not restore the original bytes:\n got %q\nwant %q", got, original)
	}
}

func TestClaudeRouteOnRefusesDifferentValue(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://example.invalid"}}`+"\n"), 0o600)

	adapter := NewClaude(env)
	_, _, err := adapter.PlanSetBaseURL(nil, RouteOptions{
		SettingsPath: path, Value: "http://127.0.0.1:8803/anthropic", Enable: true,
	})
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("PlanSetBaseURL = %v, want a refusal", err)
	}
}

func TestClaudePlanAddReplacesOwnedURLWhenHooksChange(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"model":"opus"}`+"\n"), 0o640)

	adapter := NewClaude(env)
	first := "http://127.0.0.1:8803/anthropic"
	changes, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true, BaseURL: first},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("first PlanAdd: %v", err)
	}
	target := applyRoutePlan(t, env, changes, record, path)

	// A different binary makes the installed hooks stale, so the new plan
	// carries no route of its own; the previous record still owns the value.
	upgraded := env
	upgraded.BinaryPath = filepath.Join(env.Home, "new", "crucible")
	second := "http://127.0.0.1:8804/anthropic"
	changes, _, err = NewClaude(upgraded).PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     target,
		Answers:      Answers{Hooks: true, BaseURL: second},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("replacement PlanAdd: %v", err)
	}
	for _, change := range changes {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
	}
	got := readSettings(t, path)
	if !bytes.Contains(got, []byte(second)) || bytes.Contains(got, []byte(first)) {
		t.Errorf("owned URL was not replaced:\n%s", got)
	}
}

func TestClaudePlanAddRefusesForeignBaseURL(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://example.invalid"}}` + "\n")
	writeSettings(t, path, original, 0o600)

	adapter := NewClaude(env)
	_, _, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true, BaseURL: "http://127.0.0.1:8803/anthropic"},
		Now:          time.Now(),
	})
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("PlanAdd = %v, want a refusal", err)
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("refused PlanAdd changed the file:\n got %q\nwant %q", got, original)
	}
}

func TestClaudeRouteOffLeavesDifferentValue(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://example.invalid"}}`+"\n"), 0o600)

	adapter := NewClaude(env)
	changes, _, err := adapter.PlanSetBaseURL(nil, RouteOptions{
		SettingsPath: path, Value: "http://127.0.0.1:8803/anthropic", Enable: false,
	})
	if err == nil || !strings.Contains(err.Error(), "not the value crucible set") {
		t.Fatalf("PlanSetBaseURL off = %v, want a refusal", err)
	}
	if len(changes) != 0 {
		t.Errorf("route off returned changes for a foreign value: %v", changes)
	}
}

func TestClaudeRouteOffAfterUserEditRemovesOnlyTheKey(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte(`{"model":"opus"}` + "\n")
	writeSettings(t, path, original, 0o640)

	adapter := NewClaude(env)
	baseURL := "http://127.0.0.1:8803/anthropic"
	changes, updated, err := adapter.PlanSetBaseURL(nil, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: true,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL on: %v", err)
	}
	target := applyRoutePlan(t, env, changes, Record{Targets: map[string]*Target{path: updated}}, path)

	// The user edits an unrelated value after crucible wrote the base URL.
	edited := readSettings(t, path)
	edited = bytes.Replace(edited, []byte(`"model": "opus"`), []byte(`"model": "sonnet"`), 1)
	writeSettings(t, path, edited, 0o640)

	offChanges, updatedOff, err := adapter.PlanSetBaseURL(target, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: false,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL off: %v", err)
	}
	if len(offChanges) != 1 {
		t.Fatalf("route off returned %d changes, want 1", len(offChanges))
	}
	for _, change := range offChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply route off: %v", applyErr)
		}
	}
	got := readSettings(t, path)
	if bytes.Contains(got, []byte(baseURL)) {
		t.Errorf("route off left the base URL:\n%s", got)
	}
	if !bytes.Contains(got, []byte(`"model": "sonnet"`)) {
		t.Errorf("route off lost the user's edit:\n%s", got)
	}
	if updatedOff == nil || updatedOff.AfterSHA256 != fileHashForTest(got) {
		t.Errorf("updated target does not match the written file")
	}
}

func TestClaudeRouteAddIsIdempotent(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"model":"opus"}`+"\n"), 0o640)

	adapter := NewClaude(env)
	baseURL := "http://127.0.0.1:8803/anthropic"
	changes, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true, BaseURL: baseURL},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	target := applyRoutePlan(t, env, changes, record, path)
	before := readSettings(t, path)

	again, againRecord, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     target,
		Answers:      Answers{Hooks: true, BaseURL: baseURL},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("second PlanAdd: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("second PlanAdd returned %d changes, want none", len(again))
	}
	if againRecord.Targets[path] == nil {
		t.Error("second PlanAdd returned no target")
	}
	if got := readSettings(t, path); !bytes.Equal(got, before) {
		t.Error("idempotent add changed the file")
	}
}

func TestClaudeRemoveRemovesRouteAfterUserEdit(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte(`{"model":"opus"}` + "\n")
	writeSettings(t, path, original, 0o640)

	adapter := NewClaude(env)
	baseURL := "http://127.0.0.1:8803/anthropic"
	changes, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true, BaseURL: baseURL},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	target := applyRoutePlan(t, env, changes, record, path)

	// Edit the file so the byte-exact backup no longer applies.
	edited := readSettings(t, path)
	edited = bytes.Replace(edited, []byte(`"model": "opus"`), []byte(`"model": "sonnet"`), 1)
	writeSettings(t, path, edited, 0o640)

	removeChanges, err := adapter.PlanRemove(Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path})
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	for _, change := range removeChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply remove: %v", applyErr)
		}
	}
	got := readSettings(t, path)
	if bytes.Contains(got, []byte(claudeHookSuffix)) {
		t.Errorf("remove left crucible hooks:\n%s", got)
	}
	if bytes.Contains(got, []byte(baseURL)) {
		t.Errorf("remove left the base URL:\n%s", got)
	}
	if !bytes.Contains(got, []byte(`"model": "sonnet"`)) {
		t.Errorf("remove lost the user's edit:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(env.Home, ".claude", "settings.json")); err != nil {
		t.Errorf("settings file is gone: %v", err)
	}
}

func TestClaudeRemoveAfterRouteOffWithUserEdit(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"model":"opus"}`+"\n"), 0o640)

	adapter := NewClaude(env)
	baseURL := "http://127.0.0.1:8803/anthropic"
	changes, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true, BaseURL: baseURL},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	target := applyRoutePlan(t, env, changes, record, path)

	// Edit the file, then turn routing off by content.
	edited := readSettings(t, path)
	edited = bytes.Replace(edited, []byte(`"model": "opus"`), []byte(`"model": "sonnet"`), 1)
	writeSettings(t, path, edited, 0o640)

	offChanges, updated, err := adapter.PlanSetBaseURL(target, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: false,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL off: %v", err)
	}
	target = applyRoutePlan(t, env, offChanges, Record{Targets: map[string]*Target{path: updated}}, path)

	// Removing now must not restore the pre-route-off backup, which still
	// contains the base URL.
	removeChanges, err := adapter.PlanRemove(Record{Targets: map[string]*Target{path: target}},
		RemoveOptions{SettingsPath: path})
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	for _, change := range removeChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply remove: %v", applyErr)
		}
	}
	got := readSettings(t, path)
	if bytes.Contains(got, []byte(claudeHookSuffix)) {
		t.Errorf("remove left crucible hooks:\n%s", got)
	}
	if bytes.Contains(got, []byte(baseURL)) {
		t.Errorf("remove restored the relay base URL:\n%s", got)
	}
	if !bytes.Contains(got, []byte(`"model": "sonnet"`)) {
		t.Errorf("remove lost the user's edit:\n%s", got)
	}
}

func TestClaudeRouteReplaceThenOffDoesNotRestoreOldURL(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte(`{"model":"opus"}` + "\n")
	writeSettings(t, path, original, 0o640)

	adapter := NewClaude(env)
	first := "http://127.0.0.1:8803/anthropic"
	changes, record, err := adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Answers:      Answers{Hooks: true, BaseURL: first},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	target := applyRoutePlan(t, env, changes, record, path)

	second := "http://127.0.0.1:8804/anthropic"
	changes, record, err = adapter.PlanAdd(AddOptions{
		SettingsPath: path,
		Previous:     target,
		Answers:      Answers{Hooks: true, BaseURL: second},
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("replace PlanAdd: %v", err)
	}
	if len(changes) == 0 {
		t.Fatal("replacing the relay URL planned no change")
	}
	target = applyRoutePlan(t, env, changes, record, path)
	replaced := readSettings(t, path)
	if !bytes.Contains(replaced, []byte(second)) || bytes.Contains(replaced, []byte(first)) {
		t.Fatalf("replace did not update the base URL:\n%s", replaced)
	}

	offChanges, _, err := adapter.PlanSetBaseURL(target, RouteOptions{
		SettingsPath: path, Value: second, Enable: false,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL off: %v", err)
	}
	for _, change := range offChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply route off: %v", applyErr)
		}
	}
	got := readSettings(t, path)
	if bytes.Contains(got, []byte(first)) || bytes.Contains(got, []byte(second)) {
		t.Errorf("route off restored an old relay URL:\n%s", got)
	}
	if !bytes.Contains(got, []byte(claudeHookSuffix)) {
		t.Errorf("route off removed the hooks:\n%s", got)
	}
}

func TestClaudeCheckReportsRouteOnlyTarget(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte(`{"model":"opus"}`+"\n"), 0o640)

	adapter := NewClaude(env)
	baseURL := "http://127.0.0.1:8803/anthropic"
	changes, updated, err := adapter.PlanSetBaseURL(nil, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: true,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL on: %v", err)
	}
	target := applyRoutePlan(t, env, changes, Record{Targets: map[string]*Target{path: updated}}, path)

	statuses := adapter.Check(Record{Targets: map[string]*Target{path: target}})
	if len(statuses) != 1 || statuses[0].Status.State != StateSetUp {
		t.Fatalf("Check = %+v, want set up", statuses)
	}

	// Remove the setting by hand.
	writeSettings(t, path, []byte(`{"model":"opus"}`+"\n"), 0o640)
	statuses = adapter.Check(Record{Targets: map[string]*Target{path: target}})
	if len(statuses) != 1 || statuses[0].Status.State != StateMissing {
		t.Fatalf("Check after manual removal = %+v, want missing", statuses)
	}
}

func TestClaudeRouteOnCreatesAndRemovesEnvObject(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte(`{"model":"opus"}` + "\n")
	writeSettings(t, path, original, 0o640)

	adapter := NewClaude(env)
	baseURL := "http://127.0.0.1:8803/anthropic"
	changes, updated, err := adapter.PlanSetBaseURL(nil, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: true,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL on: %v", err)
	}
	target := applyRoutePlan(t, env, changes, Record{Targets: map[string]*Target{path: updated}}, path)
	if !bytes.Contains(readSettings(t, path), []byte(`"env"`)) {
		t.Fatal("route on did not create the env object")
	}

	offChanges, _, err := adapter.PlanSetBaseURL(target, RouteOptions{
		SettingsPath: path, Value: baseURL, Enable: false,
	})
	if err != nil {
		t.Fatalf("PlanSetBaseURL off: %v", err)
	}
	for _, change := range offChanges {
		if _, applyErr := setup.Apply(change, env.BackupDir(), time.Now()); applyErr != nil {
			t.Fatalf("Apply route off: %v", applyErr)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("route on/off did not restore the original bytes:\n got %q\nwant %q", got, original)
	}
}
