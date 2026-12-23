package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
)

func routeEscapeDeps(t *testing.T, env harness.Env) harnessDeps {
	t.Helper()
	deps := proxyRouteDeps(t, env)
	deps.ManagedSettingsPath = filepath.Join(t.TempDir(), "managed-settings.json")
	deps.ProjectDir = t.TempDir()
	deps.LookupEnv = isolatedLookup
	return deps
}

func crucibleProxySettings(port int, caPath, extra string) []byte {
	return []byte(fmt.Sprintf(
		`{"env":{"HTTPS_PROXY":"http://127.0.0.1:%d","NO_PROXY":"%s","NODE_EXTRA_CA_CERTS":"%s"%s}}`+"\n",
		port, harness.DefaultNoProxy, caPath, extra))
}

func TestRouteOffWithoutStateRemovesCrucibleShapedKeys(t *testing.T) {
	t.Run("missing state file with client relay port", func(t *testing.T) {
		env := proxyTestEnv(t)
		port := reserveTestPort(t)
		saveProxyClientConfig(t, "http://localhost:8801", port)
		settingsPath := settingsPathFor(env.Home)
		writeTestSettings(t, settingsPath, crucibleProxySettings(port, env.CACertPath(), `,"EDITOR":"vim"`), 0o600)
		if err := os.Remove(env.StatePath()); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove state: %v", err)
		}
		deps := routeEscapeDeps(t, env)

		code, stdout, stderr := runRouteCommand(t, deps, "off", "--yes")
		if code != 0 {
			t.Fatalf("route off exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		got := readTestSettings(t, settingsPath)
		for _, key := range []string{harness.HTTPSProxyKey, harness.NoProxyKey, harness.NodeExtraCAKey} {
			if strings.Contains(string(got), key) {
				t.Errorf("route off left %s in settings:\n%s", key, got)
			}
		}
		if !strings.Contains(string(got), `"EDITOR"`) {
			t.Errorf("route off removed the user's other env key:\n%s", got)
		}
		if !strings.Contains(stdout, "Claude Code now calls Anthropic directly") {
			t.Errorf("stdout = %q, want the success notice", stdout)
		}
	})

	t.Run("missing state and missing client config uses default port", func(t *testing.T) {
		env := proxyTestEnv(t)
		settingsPath := settingsPathFor(env.Home)
		writeTestSettings(t, settingsPath, crucibleProxySettings(clientcfg.DefaultRelayPort, env.CACertPath(), ""), 0o600)
		configPath, err := clientcfg.ConfigPath()
		if err != nil {
			t.Fatalf("ConfigPath: %v", err)
		}
		_ = os.Remove(configPath)
		deps := routeEscapeDeps(t, env)

		code, _, stderr := runRouteCommand(t, deps, "off", "--yes")
		if code != 0 {
			t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
		}
		got := readTestSettings(t, settingsPath)
		if strings.Contains(string(got), harness.HTTPSProxyKey) || strings.Contains(string(got), harness.NodeExtraCAKey) {
			t.Errorf("route off did not remove default-port crucible keys:\n%s", got)
		}
	})

	t.Run("foreign values are left alone", func(t *testing.T) {
		env := proxyTestEnv(t)
		port := reserveTestPort(t)
		saveProxyClientConfig(t, "http://localhost:8801", port)
		settingsPath := settingsPathFor(env.Home)
		foreign := []byte(`{"env":{"HTTPS_PROXY":"http://proxy.corp.example:3128","NODE_EXTRA_CA_CERTS":"/etc/ssl/corp.pem"}}` + "\n")
		writeTestSettings(t, settingsPath, foreign, 0o600)
		deps := routeEscapeDeps(t, env)

		code, _, stderr := runRouteCommand(t, deps, "off", "--yes")
		if code != 0 {
			t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
		}
		if got := readTestSettings(t, settingsPath); string(got) != string(foreign) {
			t.Errorf("route off changed foreign proxy settings:\n got %q\nwant %q", got, foreign)
		}
	})
}

func TestRouteOffCorruptStateWarnsAndContinues(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	saveProxyClientConfig(t, "http://localhost:8801", port)
	settingsPath := settingsPathFor(env.Home)
	writeTestSettings(t, settingsPath, crucibleProxySettings(port, env.CACertPath(), ""), 0o600)
	if err := os.MkdirAll(filepath.Dir(env.StatePath()), 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(env.StatePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	deps := routeEscapeDeps(t, env)

	code, _, stderr := runRouteCommand(t, deps, "off", "--yes")
	if code != 0 {
		t.Fatalf("route off with corrupt state = %d; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "unreadable") {
		t.Errorf("stderr = %q, want an unreadable-state warning", stderr)
	}
	got := readTestSettings(t, settingsPath)
	for _, key := range []string{harness.HTTPSProxyKey, harness.NoProxyKey, harness.NodeExtraCAKey} {
		if strings.Contains(string(got), key) {
			t.Errorf("route off with corrupt state left %s:\n%s", key, got)
		}
	}
}

func TestRouteOffPreviewAndConfirmWithoutState(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	saveProxyClientConfig(t, "http://localhost:8801", port)
	settingsPath := settingsPathFor(env.Home)
	writeTestSettings(t, settingsPath, crucibleProxySettings(port, env.CACertPath(), ""), 0o600)
	_ = os.Remove(env.StatePath())
	deps := routeEscapeDeps(t, env)
	deps.Stdin = strings.NewReader("y\n")

	code, stdout, stderr := runRouteCommand(t, deps, "off")
	if code != 0 {
		t.Fatalf("route off exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "HTTPS_PROXY") || !strings.Contains(stdout, "Apply?") {
		t.Errorf("stdout = %q, want a preview and confirmation", stdout)
	}
	if got := readTestSettings(t, settingsPath); strings.Contains(string(got), harness.HTTPSProxyKey) {
		t.Errorf("confirmed route off left keys:\n%s", got)
	}
}

func TestRouteOffRemoveCARefusedWhileKeysRemain(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	saveProxyClientConfig(t, "http://localhost:8801", port)
	if _, err := relay.LoadOrCreateCA(env.CADir()); err != nil {
		t.Fatalf("create CA: %v", err)
	}
	settingsPath := settingsPathFor(env.Home)
	writeTestSettings(t, settingsPath, crucibleProxySettings(port, env.CACertPath(), ""), 0o600)
	deps := routeEscapeDeps(t, env)
	// Leave crucible-shaped keys in a scope route off cannot edit.
	managed := deps.ManagedSettingsPath
	writeTestSettings(t, managed, []byte(`{"env":{"HTTPS_PROXY":"http://127.0.0.1:`+fmt.Sprint(port)+`"}}`+"\n"), 0o644)

	code, _, stderr := runRouteCommand(t, deps, "off", "--yes", "--remove-ca")
	if code != 1 {
		t.Fatalf("route off --remove-ca = %d, want 1; stderr = %q", code, stderr)
	}
	for _, want := range []string{"refusing --remove-ca", "HTTPS_PROXY", "managed settings"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
	}
	if _, err := os.Lstat(env.CACertPath()); err != nil {
		t.Errorf("CA certificate was removed while proxy keys remain: %v", err)
	}
	// The user settings keys were still removed by the fallback plan.
	if got := readTestSettings(t, settingsPath); strings.Contains(string(got), harness.HTTPSProxyKey) {
		t.Errorf("fallback did not remove user-scope keys:\n%s", got)
	}
}

func TestRouteOffWithoutStateRemovesCAWhenKeysAreGone(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	saveProxyClientConfig(t, "http://localhost:8801", port)
	if _, err := relay.LoadOrCreateCA(env.CADir()); err != nil {
		t.Fatalf("create CA: %v", err)
	}
	settingsPath := settingsPathFor(env.Home)
	writeTestSettings(t, settingsPath, crucibleProxySettings(port, env.CACertPath(), ""), 0o600)
	_ = os.Remove(env.StatePath())
	deps := routeEscapeDeps(t, env)

	code, stdout, stderr := runRouteCommand(t, deps, "off", "--yes", "--remove-ca")
	if code != 0 {
		t.Fatalf("route off --remove-ca = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Removed the crucible CA") {
		t.Errorf("stdout = %q, want CA removal notice", stdout)
	}
	if _, err := os.Lstat(env.CACertPath()); !os.IsNotExist(err) {
		t.Errorf("CA certificate still exists after --remove-ca: %v", err)
	}
}
