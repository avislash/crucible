package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/setup"
)

func testProxyKeys(t *testing.T) map[string]string {
	t.Helper()
	return Answers{
		RouteMode: ProxyRouteMode,
		ProxyURL:  "http://127.0.0.1:8803",
		CAPath:    "/tmp/crucible-test/ca/ca.crt",
	}.RouteKeys()
}

func applyChanges(t *testing.T, env Env, changes []setup.Change, target *Target, record Record, path string) *Target {
	t.Helper()
	if target == nil && record.Targets != nil {
		target = record.Targets[path]
	}
	for _, change := range changes {
		backup, err := setup.Apply(change, env.BackupDir(), time.Now())
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if target != nil {
			if target.Route != nil && target.Route.BackupPath == "" && fileHashForTest(change.New) == target.Route.AfterSHA256 {
				target.Route.BackupPath = backup
			}
			if target.BackupPath == "" && change.Old != nil && target.BeforeSHA256 != "" {
				target.BackupPath = backup
			}
		}
	}
	return target
}

func TestClaudeProxyRouteOnOffRoundTrip(t *testing.T) {
	tests := []struct {
		name     string
		original []byte
	}{
		{"preserves user env", []byte("{\n  \"model\": \"opus\",\n  \"env\": {\"EDITOR\": \"vim\"}\n}\n")},
		{"creates env object", []byte("{\"model\":\"opus\"}\n")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := testEnv(t)
			path := testPath(env)
			writeSettings(t, path, tc.original, 0o640)
			adapter := NewClaude(env)
			keys := testProxyKeys(t)

			changes, updated, err := adapter.PlanSetRoute(nil, RouteOptions{
				SettingsPath: path,
				Mode:         ProxyRouteMode,
				Keys:         keys,
				Enable:       true,
			})
			if err != nil {
				t.Fatalf("PlanSetRoute on: %v", err)
			}
			if len(changes) != 1 {
				t.Fatalf("route on returned %d changes, want 1 atomic change", len(changes))
			}
			newData := changes[0].New
			for key, want := range keys {
				if !bytes.Contains(newData, []byte(`"`+key+`": "`+want+`"`)) {
					t.Errorf("settings missing %s=%s:\n%s", key, want, newData)
				}
			}
			if !filepath.IsAbs(updated.Route.Keys[NodeExtraCAKey]) {
				t.Errorf("CA path is not absolute: %q", updated.Route.Keys[NodeExtraCAKey])
			}
			if updated.Route.Mode != ProxyRouteMode {
				t.Errorf("Route.Mode = %q, want proxy", updated.Route.Mode)
			}
			target := applyChanges(t, env, changes, updated, Record{}, path)

			offChanges, offTarget, err := adapter.PlanSetRoute(target, RouteOptions{SettingsPath: path, Enable: false})
			if err != nil {
				t.Fatalf("PlanSetRoute off: %v", err)
			}
			if len(offChanges) != 1 {
				t.Fatalf("route off returned %d changes, want 1", len(offChanges))
			}
			for _, change := range offChanges {
				if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
					t.Fatalf("apply off: %v", err)
				}
			}
			if offTarget != nil && offTarget.Route != nil {
				t.Errorf("route off left Route recorded: %+v", offTarget.Route)
			}
			if got := readSettings(t, path); !bytes.Equal(got, tc.original) {
				t.Errorf("on/off did not restore original bytes:\n got %q\nwant %q", got, tc.original)
			}
		})
	}
}

func TestClaudeProxyRouteRefusesInvalidAndConflictingSettings(t *testing.T) {
	t.Run("relative CA path refused", func(t *testing.T) {
		env := testEnv(t)
		path := testPath(env)
		writeSettings(t, path, []byte("{}\n"), 0o600)
		_, _, err := NewClaude(env).PlanSetRoute(nil, RouteOptions{
			SettingsPath: path,
			Mode:         ProxyRouteMode,
			Keys: map[string]string{
				HTTPSProxyKey:  "http://127.0.0.1:8803",
				NoProxyKey:     DefaultNoProxy,
				NodeExtraCAKey: "relative/ca.crt",
			},
			Enable: true,
		})
		if err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Fatalf("relative CA path error = %v, want absolute-path refusal", err)
		}
	})

	conflicts := []struct {
		name    string
		content string
		key     string
	}{
		{"HTTPS_PROXY foreign", `{"env":{"HTTPS_PROXY":"http://proxy.corp:3128"}}` + "\n", HTTPSProxyKey},
		{"NO_PROXY foreign", `{"env":{"NO_PROXY":"corp.example"}}` + "\n", NoProxyKey},
		{"CA path foreign", `{"env":{"NODE_EXTRA_CA_CERTS":"/etc/ssl/corp.pem"}}` + "\n", NodeExtraCAKey},
		{"base URL foreign", `{"env":{"ANTHROPIC_BASE_URL":"https://gateway.example/v1"}}` + "\n", BaseURLKey},
		{"base URL not crucible", `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:9999/other"}}` + "\n", BaseURLKey},
	}
	for _, tc := range conflicts {
		t.Run(tc.name, func(t *testing.T) {
			env := testEnv(t)
			path := testPath(env)
			writeSettings(t, path, []byte(tc.content), 0o640)
			adapter := NewClaude(env)
			_, _, err := adapter.PlanSetRoute(nil, RouteOptions{
				SettingsPath: path,
				Mode:         ProxyRouteMode,
				Keys:         testProxyKeys(t),
				Enable:       true,
			})
			if err == nil {
				t.Fatalf("conflict %s was accepted", tc.key)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Errorf("error = %q, want it to name %s", err, tc.key)
			}
			if got := readSettings(t, path); string(got) != tc.content {
				t.Errorf("refused plan changed the file:\n got %q\nwant %q", got, tc.content)
			}
		})
	}

	t.Run("env is not an object", func(t *testing.T) {
		env := testEnv(t)
		path := testPath(env)
		writeSettings(t, path, []byte(`{"env":[]}`+"\n"), 0o600)
		_, _, err := NewClaude(env).PlanSetRoute(nil, RouteOptions{
			SettingsPath: path, Mode: ProxyRouteMode, Keys: testProxyKeys(t), Enable: true,
		})
		if err == nil {
			t.Fatal("env array was accepted")
		}
	})

	t.Run("env key is not a string", func(t *testing.T) {
		env := testEnv(t)
		path := testPath(env)
		writeSettings(t, path, []byte(`{"env":{"HTTPS_PROXY":5}}`+"\n"), 0o600)
		_, _, err := NewClaude(env).PlanSetRoute(nil, RouteOptions{
			SettingsPath: path, Mode: ProxyRouteMode, Keys: testProxyKeys(t), Enable: true,
		})
		if err == nil {
			t.Fatal("non-string env key was accepted")
		}
	})

	t.Run("off refuses a user-changed key", func(t *testing.T) {
		env := testEnv(t)
		path := testPath(env)
		writeSettings(t, path, []byte("{}\n"), 0o600)
		adapter := NewClaude(env)
		changes, target, err := adapter.PlanSetRoute(nil, RouteOptions{
			SettingsPath: path, Mode: ProxyRouteMode, Keys: testProxyKeys(t), Enable: true,
		})
		if err != nil {
			t.Fatalf("on: %v", err)
		}
		target = applyChanges(t, env, changes, target, Record{}, path)
		edited := bytes.Replace(readSettings(t, path), []byte("http://127.0.0.1:8803"), []byte("http://127.0.0.1:9999"), 1)
		writeSettings(t, path, edited, 0o600)
		_, _, err = adapter.PlanSetRoute(target, RouteOptions{SettingsPath: path, Enable: false})
		if err == nil || !strings.Contains(err.Error(), HTTPSProxyKey) {
			t.Fatalf("off error = %v, want refusal naming %s", err, HTTPSProxyKey)
		}
		if got := readSettings(t, path); !bytes.Equal(got, edited) {
			t.Error("refused off changed the file")
		}
	})
}

func TestClaudeProxyRouteReplacesOwnedValuesAndKeepsBaseline(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte("{\"model\":\"opus\"}\n")
	writeSettings(t, path, original, 0o600)
	adapter := NewClaude(env)

	first := Answers{RouteMode: ProxyRouteMode, ProxyURL: "http://127.0.0.1:8803", CAPath: "/tmp/a/ca.crt"}.RouteKeys()
	changes, target, err := adapter.PlanSetRoute(nil, RouteOptions{
		SettingsPath: path, Mode: ProxyRouteMode, Keys: first, Enable: true,
	})
	if err != nil {
		t.Fatalf("first on: %v", err)
	}
	target = applyChanges(t, env, changes, target, Record{}, path)

	second := Answers{RouteMode: ProxyRouteMode, ProxyURL: "http://127.0.0.1:8804", CAPath: "/tmp/b/ca.crt"}.RouteKeys()
	changes, target2, err := adapter.PlanSetRoute(target, RouteOptions{
		SettingsPath: path, Mode: ProxyRouteMode, Keys: second, Enable: true,
	})
	if err != nil {
		t.Fatalf("replacement on: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("replacement returned %d changes, want 1", len(changes))
	}
	target2 = applyChanges(t, env, changes, target2, Record{}, path)
	installed := readSettings(t, path)
	for key, want := range second {
		if !bytes.Contains(installed, []byte(`"`+key+`": "`+want+`"`)) {
			t.Errorf("replacement missing %s=%s:\n%s", key, want, installed)
		}
	}
	offChanges, _, err := adapter.PlanSetRoute(target2, RouteOptions{SettingsPath: path, Enable: false})
	if err != nil {
		t.Fatalf("off: %v", err)
	}
	for _, change := range offChanges {
		if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
			t.Fatalf("apply off: %v", err)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("off did not restore the original baseline:\n got %q\nwant %q", got, original)
	}
}

func TestClaudeProxyRouteMigratesCrucibleBaseURL(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte("{\n  \"model\": \"opus\",\n  \"env\": {\"EDITOR\": \"vim\"}\n}\n")
	writeSettings(t, path, original, 0o640)
	adapter := NewClaude(env)

	// Legacy base-URL route installed by crucible.
	legacyURL := "http://127.0.0.1:8803/anthropic"
	changes, target, err := adapter.PlanSetBaseURL(nil, RouteOptions{
		SettingsPath: path, Value: legacyURL, Enable: true,
	})
	if err != nil {
		t.Fatalf("legacy on: %v", err)
	}
	target = applyChanges(t, env, changes, target, Record{}, path)
	if !bytes.Contains(readSettings(t, path), []byte(legacyURL)) {
		t.Fatal("legacy base URL was not written")
	}

	// Migrate to the proxy route.
	keys := testProxyKeys(t)
	changes, target2, err := adapter.PlanSetRoute(target, RouteOptions{
		SettingsPath: path, Mode: ProxyRouteMode, Keys: keys, Enable: true,
	})
	if err != nil {
		t.Fatalf("migrate on: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("migration returned %d changes, want 1 atomic change", len(changes))
	}
	target2 = applyChanges(t, env, changes, target2, Record{}, path)
	migrated := readSettings(t, path)
	if bytes.Contains(migrated, []byte(legacyURL)) || bytes.Contains(migrated, []byte(BaseURLKey)) {
		t.Errorf("migration left ANTHROPIC_BASE_URL:\n%s", migrated)
	}
	for key, want := range keys {
		if !bytes.Contains(migrated, []byte(`"`+key+`": "`+want+`"`)) {
			t.Errorf("migration missing %s=%s:\n%s", key, want, migrated)
		}
	}
	if !bytes.Contains(migrated, []byte(`"EDITOR": "vim"`)) {
		t.Errorf("migration lost user env:\n%s", migrated)
	}

	// Turning off restores the pre-crucible bytes.
	offChanges, _, err := adapter.PlanSetRoute(target2, RouteOptions{SettingsPath: path, Enable: false})
	if err != nil {
		t.Fatalf("off after migration: %v", err)
	}
	for _, change := range offChanges {
		if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
			t.Fatalf("apply off: %v", err)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("off after migration did not restore pre-crucible bytes:\n got %q\nwant %q", got, original)
	}
}

func TestClaudeProxyRouteMigratesBaseURLWithUserEdit(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	writeSettings(t, path, []byte("{\"model\":\"opus\"}\n"), 0o640)
	adapter := NewClaude(env)
	legacyURL := "http://127.0.0.1:8803/anthropic"
	changes, target, err := adapter.PlanSetBaseURL(nil, RouteOptions{SettingsPath: path, Value: legacyURL, Enable: true})
	if err != nil {
		t.Fatalf("legacy on: %v", err)
	}
	target = applyChanges(t, env, changes, target, Record{}, path)

	changes, target, err = adapter.PlanSetRoute(target, RouteOptions{
		SettingsPath: path, Mode: ProxyRouteMode, Keys: testProxyKeys(t), Enable: true,
	})
	if err != nil {
		t.Fatalf("migrate on: %v", err)
	}
	target = applyChanges(t, env, changes, target, Record{}, path)

	// User edits an unrelated value after migration.
	edited := bytes.Replace(readSettings(t, path), []byte(`"opus"`), []byte(`"sonnet"`), 1)
	writeSettings(t, path, edited, 0o640)

	offChanges, updated, err := adapter.PlanSetRoute(target, RouteOptions{SettingsPath: path, Enable: false})
	if err != nil {
		t.Fatalf("off: %v", err)
	}
	if updated == nil || updated.Route != nil {
		t.Fatalf("off target = %+v, want route cleared", updated)
	}
	for _, change := range offChanges {
		if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
			t.Fatalf("apply off: %v", err)
		}
	}
	got := readSettings(t, path)
	if bytes.Contains(got, []byte(BaseURLKey)) || bytes.Contains(got, []byte(HTTPSProxyKey)) || bytes.Contains(got, []byte(NodeExtraCAKey)) {
		t.Errorf("off left route settings:\n%s", got)
	}
	if !bytes.Contains(got, []byte(`"sonnet"`)) {
		t.Errorf("off lost the user's edit:\n%s", got)
	}
}

func TestClaudePlanAddProxyRouteAtomicAndRemove(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte("{\n  \"model\": \"opus\"\n}\n")
	writeSettings(t, path, original, 0o640)
	adapter := NewClaude(env)
	answers := Answers{
		Hooks:     true,
		RouteMode: ProxyRouteMode,
		ProxyURL:  "http://127.0.0.1:8803",
		CAPath:    "/tmp/crucible-test/ca/ca.crt",
	}
	changes, record, err := adapter.PlanAdd(AddOptions{SettingsPath: path, Answers: answers, Now: time.Now()})
	if err != nil {
		t.Fatalf("PlanAdd: %v", err)
	}
	if len(changes) != 2 {
		t.Fatalf("PlanAdd returned %d changes, want 2 (hooks, then one atomic proxy route change)", len(changes))
	}
	routeChange := changes[1]
	// All three env keys are in a single route change.
	for _, key := range []string{HTTPSProxyKey, NoProxyKey, NodeExtraCAKey} {
		if !bytes.Contains(routeChange.New, []byte(`"`+key+`"`)) {
			t.Errorf("route change missing %s:\n%s", key, routeChange.New)
		}
	}
	if bytes.Contains(routeChange.Old, []byte(HTTPSProxyKey)) {
		t.Errorf("route change old data unexpectedly already has HTTPS_PROXY")
	}
	target := applyChanges(t, env, changes, nil, record, path)
	if target.Route == nil || target.Route.Mode != ProxyRouteMode {
		t.Fatalf("target route = %+v, want proxy route", target.Route)
	}
	installed := readSettings(t, path)
	if !bytes.Contains(installed, []byte(`"`+HTTPSProxyKey+`"`)) {
		t.Fatalf("installed settings missing proxy route:\n%s", installed)
	}

	// Idempotent second add.
	again, againRecord, err := adapter.PlanAdd(AddOptions{SettingsPath: path, Previous: target, Answers: answers, Now: time.Now()})
	if err != nil {
		t.Fatalf("second PlanAdd: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("second PlanAdd returned %d changes, want none", len(again))
	}
	if againRecord.Targets[path] == nil {
		t.Error("second PlanAdd returned no target")
	}

	// Check reports setup, and missing when a key is deleted.
	statuses := adapter.Check(Record{Targets: map[string]*Target{path: target}})
	if len(statuses) != 1 || statuses[0].Status.State != StateSetUp {
		t.Fatalf("Check = %+v, want set up", statuses)
	}
	gutted := bytes.Replace(installed, []byte(`"`+HTTPSProxyKey+`"`), []byte(`"X-Other"`), 1)
	writeSettings(t, path, gutted, 0o600)
	statuses = adapter.Check(Record{Targets: map[string]*Target{path: target}})
	if len(statuses) != 1 || statuses[0].Status.State != StateMissing {
		t.Fatalf("Check after removing key = %+v, want missing", statuses)
	}
	// Restore and use PlanRemove to restore original bytes.
	writeSettings(t, path, installed, 0o600)
	removeChanges, err := adapter.PlanRemove(Record{Targets: map[string]*Target{path: target}}, RemoveOptions{SettingsPath: path})
	if err != nil {
		t.Fatalf("PlanRemove: %v", err)
	}
	for _, change := range removeChanges {
		if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
			t.Fatalf("apply remove: %v", err)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("PlanRemove did not restore original bytes:\n got %q\nwant %q", got, original)
	}
}

func TestClaudeProxyBackupGuardChecksAllNewKeys(t *testing.T) {
	for _, key := range []string{HTTPSProxyKey, NoProxyKey, NodeExtraCAKey} {
		t.Run(key, func(t *testing.T) {
			env := testEnv(t)
			path := testPath(env)
			writeSettings(t, path, []byte("{\"model\":\"opus\"}\n"), 0o640)
			adapter := NewClaude(env)
			changes, target, err := adapter.PlanSetRoute(nil, RouteOptions{
				SettingsPath: path, Mode: ProxyRouteMode, Keys: testProxyKeys(t), Enable: true,
			})
			if err != nil {
				t.Fatalf("on: %v", err)
			}
			// Apply only the settings write, then forge a backup that still
			// contains the key; off must not restore it byte for byte.
			if _, err := setup.Apply(changes[0], env.BackupDir(), time.Now()); err != nil {
				t.Fatalf("apply: %v", err)
			}
			backupData := []byte(`{"model":"old","env":{"` + key + `":"stale"}}` + "\n")
			backupPath := filepath.Join(env.BackupDir(), "forged-"+key+".bak")
			if err := os.MkdirAll(env.BackupDir(), 0o700); err != nil {
				t.Fatalf("mkdir backups: %v", err)
			}
			if err := os.WriteFile(backupPath, backupData, 0o600); err != nil {
				t.Fatalf("write backup: %v", err)
			}
			target.Route.BackupPath = backupPath
			target.Route.BeforeSHA256 = fileHashForTest(backupData)
			offChanges, _, err := adapter.PlanSetRoute(target, RouteOptions{SettingsPath: path, Enable: false})
			if err != nil {
				t.Fatalf("off: %v", err)
			}
			for _, change := range offChanges {
				if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
					t.Fatalf("apply off: %v", err)
				}
			}
			got := readSettings(t, path)
			if bytes.Contains(got, []byte(key)) {
				t.Errorf("off left key %s:\n%s", key, got)
			}
			if bytes.Contains(got, []byte(`"old"`)) {
				t.Errorf("off restored a backup that still contained %s:\n%s", key, got)
			}
			if !bytes.Contains(got, []byte(`"opus"`)) {
				t.Errorf("off lost the existing user setting:\n%s", got)
			}
		})
	}

	// The guard also refuses a forged backup during PlanRemove.
	t.Run("PlanRemove guard", func(t *testing.T) {
		env := testEnv(t)
		path := testPath(env)
		writeSettings(t, path, []byte("{\"model\":\"opus\"}\n"), 0o640)
		adapter := NewClaude(env)
		changes, record, err := adapter.PlanAdd(AddOptions{
			SettingsPath: path,
			Answers:      Answers{Hooks: true, RouteMode: ProxyRouteMode, ProxyURL: "http://127.0.0.1:8803", CAPath: "/tmp/a/ca.crt"},
			Now:          time.Now(),
		})
		if err != nil {
			t.Fatalf("PlanAdd: %v", err)
		}
		target := applyChanges(t, env, changes, nil, record, path)
		backupData := []byte(`{"env":{"HTTPS_PROXY":"http://stale"}}` + "\n")
		backupPath := filepath.Join(env.BackupDir(), "forged-remove.bak")
		if err := os.WriteFile(backupPath, backupData, 0o600); err != nil {
			t.Fatalf("write backup: %v", err)
		}
		target.BackupPath = backupPath
		target.BeforeSHA256 = fileHashForTest(backupData)
		removeChanges, err := adapter.PlanRemove(Record{Targets: map[string]*Target{path: target}}, RemoveOptions{SettingsPath: path})
		if err != nil {
			t.Fatalf("PlanRemove: %v", err)
		}
		for _, change := range removeChanges {
			if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
				t.Fatalf("apply remove: %v", err)
			}
		}
		got := readSettings(t, path)
		if bytes.Contains(got, []byte("http://stale")) || bytes.Contains(got, []byte(HTTPSProxyKey)) {
			t.Errorf("PlanRemove restored a stale route backup:\n%s", got)
		}
	})
}

func TestClaudeProxyRouteRemovesCreatedEnvOnly(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	original := []byte("{\"model\":\"opus\"}\n")
	writeSettings(t, path, original, 0o640)
	adapter := NewClaude(env)
	changes, target, err := adapter.PlanSetRoute(nil, RouteOptions{
		SettingsPath: path, Mode: ProxyRouteMode, Keys: testProxyKeys(t), Enable: true,
	})
	if err != nil {
		t.Fatalf("on: %v", err)
	}
	if !target.Route.CreatedEnv {
		t.Error("Route.CreatedEnv = false, want true when crucible created env")
	}
	_ = applyChanges(t, env, changes, target, Record{}, path)
	offChanges, _, err := adapter.PlanSetRoute(target, RouteOptions{SettingsPath: path, Enable: false})
	if err != nil {
		t.Fatalf("off: %v", err)
	}
	for _, change := range offChanges {
		if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
			t.Fatalf("apply off: %v", err)
		}
	}
	if got := readSettings(t, path); !bytes.Equal(got, original) {
		t.Errorf("off did not delete the env object it created:\n got %q", got)
	}

	// When the user already had an env object, off must keep it.
	env2 := testEnv(t)
	path2 := testPath(env2)
	withEnv := []byte(`{"model":"opus","env":{"EDITOR":"vim"}}` + "\n")
	writeSettings(t, path2, withEnv, 0o640)
	adapter2 := NewClaude(env2)
	changes, target2, err := adapter2.PlanSetRoute(nil, RouteOptions{
		SettingsPath: path2, Mode: ProxyRouteMode, Keys: testProxyKeys(t), Enable: true,
	})
	if err != nil {
		t.Fatalf("on 2: %v", err)
	}
	if target2.Route.CreatedEnv {
		t.Error("Route.CreatedEnv = true when env already existed")
	}
	_ = applyChanges(t, env2, changes, target2, Record{}, path2)
	offChanges, _, err = adapter2.PlanSetRoute(target2, RouteOptions{SettingsPath: path2, Enable: false})
	if err != nil {
		t.Fatalf("off 2: %v", err)
	}
	for _, change := range offChanges {
		if _, err := setup.Apply(change, env2.BackupDir(), time.Now()); err != nil {
			t.Fatalf("apply off 2: %v", err)
		}
	}
	if got := readSettings(t, path2); !bytes.Equal(got, withEnv) {
		t.Errorf("off did not preserve the user's env object:\n got %q\nwant %q", got, withEnv)
	}
}

func TestRouteStateRoundTripsProxyKeys(t *testing.T) {
	env := testEnv(t)
	st := newState()
	rec := Record{Targets: map[string]*Target{
		"/settings.json": {
			Path:        "/settings.json",
			AfterSHA256: "after",
			Route: &Route{
				Mode:        ProxyRouteMode,
				Keys:        testProxyKeys(t),
				AfterSHA256: "route-after",
			},
			Answers: Answers{Hooks: true, RouteMode: ProxyRouteMode, ProxyURL: "http://127.0.0.1:8803", CAPath: "/tmp/a/ca.crt"},
		},
	}}
	st.PutRecord("claude", rec)
	if err := SaveState(env, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	loaded, err := LoadState(env)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	target := loaded.Target("claude", "/settings.json")
	if target == nil || target.Route == nil || !target.Route.IsProxy() {
		t.Fatalf("loaded route = %+v, want proxy route", target)
	}
	if !mapsEqual(target.Route.Keys, testProxyKeys(t)) {
		t.Errorf("loaded route keys = %v", target.Route.Keys)
	}
	if target.Answers.RouteMode != ProxyRouteMode || target.Answers.CAPath != "/tmp/a/ca.crt" {
		t.Errorf("loaded Answers = %+v", target.Answers)
	}
	raw, _ := json.Marshal(st)
	if !bytes.Contains(raw, []byte(`"keys"`)) {
		t.Errorf("state JSON missing keys: %s", raw)
	}
}

func TestClaudeProxyRouteOffDeletesFileItCreated(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir settings folder: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("test settings file already exists: %v", err)
	}
	adapter := NewClaude(env)
	changes, target, err := adapter.PlanSetRoute(nil, RouteOptions{
		SettingsPath: path, Mode: ProxyRouteMode, Keys: testProxyKeys(t), Enable: true,
	})
	if err != nil {
		t.Fatalf("on: %v", err)
	}
	if target.Route == nil || target.Route.ExistedBefore {
		t.Fatalf("route on target = %+v, want ExistedBefore false", target.Route)
	}
	for _, change := range changes {
		if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
			t.Fatalf("apply on: %v", err)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("settings file was not created: %v", err)
	}

	offChanges, offTarget, err := adapter.PlanSetRoute(target, RouteOptions{SettingsPath: path, Enable: false})
	if err != nil {
		t.Fatalf("off: %v", err)
	}
	if len(offChanges) != 1 || !offChanges[0].Delete {
		t.Fatalf("off changes = %+v, want one delete", offChanges)
	}
	if offTarget != nil {
		t.Errorf("off target = %+v, want nil for a file crucible created", offTarget)
	}
	for _, change := range offChanges {
		if _, err := setup.Apply(change, env.BackupDir(), time.Now()); err != nil {
			t.Fatalf("apply off: %v", err)
		}
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("settings file still exists after off (err = %v)", err)
	}
}

func TestPlanRemoveMatchingProxyKeys(t *testing.T) {
	env := testEnv(t)
	path := testPath(env)
	keys := testProxyKeys(t)
	writeSettings(t, path, []byte(`{"model":"opus","env":{"HTTPS_PROXY":"`+keys[HTTPSProxyKey]+
		`","NO_PROXY":"`+keys[NoProxyKey]+`","NODE_EXTRA_CA_CERTS":"`+keys[NodeExtraCAKey]+
		`","EDITOR":"vim"}}`+"\n"), 0o600)
	adapter := NewClaude(env)

	changes, err := adapter.PlanRemoveMatchingProxyKeys(path, keys)
	if err != nil {
		t.Fatalf("PlanRemoveMatchingProxyKeys: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want one", changes)
	}
	if _, err := setup.Apply(changes[0], env.BackupDir(), time.Now()); err != nil {
		t.Fatalf("apply: %v", err)
	}
	got := readSettings(t, path)
	for key := range keys {
		if bytes.Contains(got, []byte(`"`+key+`"`)) {
			t.Errorf("matching key %s was not removed:\n%s", key, got)
		}
	}
	if !bytes.Contains(got, []byte(`"EDITOR": "vim"`)) {
		t.Errorf("unrelated env key was removed:\n%s", got)
	}

	// Foreign values are left alone, so there is nothing to change.
	foreign := []byte(`{"env":{"HTTPS_PROXY":"http://proxy.corp.example:3128"}}` + "\n")
	writeSettings(t, path, foreign, 0o600)
	changes, err = adapter.PlanRemoveMatchingProxyKeys(path, keys)
	if err != nil {
		t.Fatalf("PlanRemoveMatchingProxyKeys(foreign): %v", err)
	}
	if len(changes) != 0 {
		t.Errorf("foreign value produced changes: %+v", changes)
	}
	if got := readSettings(t, path); !bytes.Equal(got, foreign) {
		t.Errorf("foreign value was changed:\n got %q\nwant %q", got, foreign)
	}

	// A missing file is a no-op.
	missing := filepath.Join(t.TempDir(), "missing.json")
	if changes, err := adapter.PlanRemoveMatchingProxyKeys(missing, keys); err != nil || len(changes) != 0 {
		t.Errorf("missing file: changes=%v err=%v, want none", changes, err)
	}
}
