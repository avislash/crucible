package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func settingValueForConflict(key string) string {
	if key == NodeExtraCAKey {
		return "/etc/ssl/corp-ca.pem"
	}
	return "http://proxy.corp.example:3128"
}

func emptyLookup(string) (string, bool) { return "", false }

func TestFindProxyConflictsUserSettingsAndLowercase(t *testing.T) {
	env := testEnv(t)
	userPath := testPath(env)
	expected := testProxyKeys(t)

	keys := []string{
		HTTPSProxyKey, HTTPProxyKey, ALLProxyKey, NoProxyKey,
		HTTPSProxyLowerKey, HTTPProxyLowerKey, ALLProxyLowerKey, NoProxyLowerKey,
		NodeExtraCAKey,
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			content := []byte(`{"env":{"` + key + `":"` + settingValueForConflict(key) + `"}}` + "\n")
			writeSettings(t, userPath, content, 0o600)
			conflicts, err := FindProxyConflicts(ProxyConflictOptions{
				UserSettingsPath: userPath,
				Expected:         expected,
				LookupEnv:        emptyLookup,
			})
			if err != nil {
				t.Fatalf("FindProxyConflicts: %v", err)
			}
			if len(conflicts) != 1 || conflicts[0].Key != key {
				t.Fatalf("conflicts = %+v, want one for %s", conflicts, key)
			}
			if !strings.Contains(conflicts[0].Error(), key) ||
				!strings.Contains(conflicts[0].Error(), "user settings") {
				t.Errorf("conflict message %q must name the key and scope", conflicts[0].Error())
			}
		})
	}
}

func TestFindProxyConflictsManagedAndProjectSettings(t *testing.T) {
	keys := []string{
		HTTPSProxyKey, HTTPProxyKey, ALLProxyKey, NoProxyKey,
		HTTPSProxyLowerKey, HTTPProxyLowerKey, ALLProxyLowerKey, NoProxyLowerKey,
		NodeExtraCAKey,
	}
	for _, key := range keys {
		t.Run("managed/"+key, func(t *testing.T) {
			dir := t.TempDir()
			managed := filepath.Join(dir, "managed-settings.json")
			writeSettings(t, managed, []byte(`{"env":{"`+key+`":"`+settingValueForConflict(key)+`"}}`+"\n"), 0o644)
			conflicts, err := FindProxyConflicts(ProxyConflictOptions{
				ManagedSettingsPath: managed,
				LookupEnv:           emptyLookup,
			})
			if err != nil {
				t.Fatalf("FindProxyConflicts: %v", err)
			}
			if len(conflicts) != 1 || conflicts[0].Key != key {
				t.Fatalf("conflicts = %+v, want one for %s", conflicts, key)
			}
			if !strings.Contains(conflicts[0].Error(), managed) ||
				!strings.Contains(conflicts[0].Error(), "managed settings") {
				t.Errorf("conflict message %q must name the key and managed file", conflicts[0].Error())
			}
		})
	}

	for _, name := range []string{"settings.json", "settings.local.json"} {
		t.Run("project/"+name, func(t *testing.T) {
			projectDir := t.TempDir()
			path := filepath.Join(projectDir, ".claude", name)
			writeSettings(t, path, []byte(`{"env":{"ALL_PROXY":"http://corp.example:3128"}}`+"\n"), 0o600)
			conflicts, err := FindProxyConflicts(ProxyConflictOptions{
				ProjectDir: projectDir,
				LookupEnv:  emptyLookup,
			})
			if err != nil {
				t.Fatalf("FindProxyConflicts: %v", err)
			}
			if len(conflicts) != 1 || conflicts[0].Key != ALLProxyKey {
				t.Fatalf("conflicts = %+v, want one for %s", conflicts, ALLProxyKey)
			}
			if !strings.Contains(conflicts[0].Error(), path) ||
				!strings.Contains(conflicts[0].Error(), "project settings") {
				t.Errorf("conflict message %q must name the key and project file", conflicts[0].Error())
			}
		})
	}
}

func TestFindProxyConflictsShellEnvironment(t *testing.T) {
	keys := []string{
		HTTPSProxyKey, HTTPProxyKey, ALLProxyKey, NoProxyKey,
		HTTPSProxyLowerKey, HTTPProxyLowerKey, ALLProxyLowerKey, NoProxyLowerKey,
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			lookup := func(name string) (string, bool) {
				if name == key {
					return "http://proxy.corp.example:3128", true
				}
				return "", false
			}
			conflicts, err := FindProxyConflicts(ProxyConflictOptions{LookupEnv: lookup})
			if err != nil {
				t.Fatalf("FindProxyConflicts: %v", err)
			}
			if len(conflicts) != 1 || conflicts[0].Key != key {
				t.Fatalf("conflicts = %+v, want one for %s", conflicts, key)
			}
			msg := conflicts[0].Error()
			if !strings.Contains(msg, key) || !strings.Contains(msg, "shell environment") ||
				!strings.Contains(msg, "dials direct") || !strings.Contains(msg, "bypassed") {
				t.Errorf("conflict message %q must say where and why (direct dial bypass)", msg)
			}
		})
	}
	t.Run("node extra ca not a shell proxy conflict", func(t *testing.T) {
		lookup := func(name string) (string, bool) {
			if name == NodeExtraCAKey {
				return "/tmp/some-ca.pem", true
			}
			return "", false
		}
		conflicts, err := FindProxyConflicts(ProxyConflictOptions{LookupEnv: lookup})
		if err != nil {
			t.Fatalf("FindProxyConflicts: %v", err)
		}
		if len(conflicts) != 0 {
			t.Fatalf("conflicts = %+v, want none for shell NODE_EXTRA_CA_CERTS", conflicts)
		}
	})
}

func TestFindProxyConflictsNoConflict(t *testing.T) {
	env := testEnv(t)
	userPath := testPath(env)
	keys := testProxyKeys(t)
	content := []byte(`{"env":{"HTTPS_PROXY":"` + keys[HTTPSProxyKey] + `","NO_PROXY":"` + keys[NoProxyKey] +
		`","NODE_EXTRA_CA_CERTS":"` + keys[NodeExtraCAKey] + `","EDITOR":"vim"}}` + "\n")
	writeSettings(t, userPath, content, 0o600)
	projectDir := t.TempDir()
	managed := filepath.Join(t.TempDir(), "managed-settings.json") // absent
	conflicts, err := FindProxyConflicts(ProxyConflictOptions{
		UserSettingsPath:    userPath,
		Expected:            keys,
		ManagedSettingsPath: managed,
		ProjectDir:          projectDir,
		LookupEnv:           emptyLookup,
	})
	if err != nil {
		t.Fatalf("FindProxyConflicts: %v", err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %+v, want none", conflicts)
	}
	if _, err := os.Stat(managed); !os.IsNotExist(err) {
		t.Fatalf("managed settings fixture unexpectedly exists: %v", err)
	}
}

func TestClaudePlanSetRouteRefusesExtraProxyKeysInUserSettings(t *testing.T) {
	keys := []string{HTTPProxyKey, ALLProxyKey, HTTPSProxyLowerKey, HTTPProxyLowerKey, ALLProxyLowerKey, NoProxyLowerKey}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			env := testEnv(t)
			path := testPath(env)
			original := []byte(`{"env":{"` + key + `":"http://corp.example:3128"}}` + "\n")
			writeSettings(t, path, original, 0o600)
			_, _, err := NewClaude(env).PlanSetRoute(nil, RouteOptions{
				SettingsPath: path,
				Mode:         ProxyRouteMode,
				Keys:         testProxyKeys(t),
				Enable:       true,
			})
			if err == nil {
				t.Fatalf("%s was accepted", key)
			}
			if !strings.Contains(err.Error(), key) {
				t.Errorf("error = %q, want it to name %s", err, key)
			}
			if got := readSettings(t, path); string(got) != string(original) {
				t.Errorf("refused plan changed the file:\n got %q\nwant %q", got, original)
			}
		})
	}
}
