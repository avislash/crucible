package cli

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/unit"
)

func isolatedLookup(string) (string, bool) { return "", false }

func TestRouteClaudeOnRefusesProxyConflicts(t *testing.T) {
	setup := func(t *testing.T) (harnessDeps, harness.Env, string) {
		t.Helper()
		env := proxyTestEnv(t)
		port := reserveTestPort(t)
		saveProxyClientConfig(t, "http://localhost:8800", port)
		settingsPath := settingsPathFor(env.Home)
		writeTestSettings(t, settingsPath, []byte(`{"model":"opus"}`+"\n"), 0o600)
		deps := proxyRouteDeps(t, env)
		deps.LookupEnv = isolatedLookup
		deps.ManagedSettingsPath = filepath.Join(t.TempDir(), "managed-settings.json")
		deps.ProjectDir = t.TempDir()
		return deps, env, settingsPath
	}

	t.Run("user settings foreign HTTPS_PROXY", func(t *testing.T) {
		deps, _, settingsPath := setup(t)
		writeTestSettings(t, settingsPath, []byte(`{"env":{"HTTPS_PROXY":"http://proxy.corp.example:3128"}}`+"\n"), 0o600)
		code, _, stderr := runRouteCommand(t, deps, "on", "--dry-run", "--yes")
		if code != 1 {
			t.Fatalf("route on exit = %d, want 1; stderr = %q", code, stderr)
		}
		for _, want := range []string{"HTTPS_PROXY", "user settings"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr = %q, want %q", stderr, want)
			}
		}
	})

	t.Run("user settings lowercase http_proxy", func(t *testing.T) {
		deps, _, settingsPath := setup(t)
		writeTestSettings(t, settingsPath, []byte(`{"env":{"http_proxy":"http://proxy.corp.example:3128"}}`+"\n"), 0o600)
		code, _, stderr := runRouteCommand(t, deps, "on", "--dry-run", "--yes")
		if code != 1 || !strings.Contains(stderr, "http_proxy") {
			t.Fatalf("route on = %d %q, want refusal naming lowercase http_proxy", code, stderr)
		}
	})

	t.Run("managed settings", func(t *testing.T) {
		deps, _, _ := setup(t)
		managed := deps.ManagedSettingsPath
		writeTestSettings(t, managed, []byte(`{"env":{"HTTPS_PROXY":"http://proxy.corp.example:3128"}}`+"\n"), 0o644)
		code, _, stderr := runRouteCommand(t, deps, "on", "--dry-run", "--yes")
		if code != 1 {
			t.Fatalf("route on exit = %d, want 1; stderr = %q", code, stderr)
		}
		for _, want := range []string{"HTTPS_PROXY", "managed settings", managed} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr = %q, want %q", stderr, want)
			}
		}
	})

	t.Run("project settings.json", func(t *testing.T) {
		deps, _, _ := setup(t)
		projectSettings := filepath.Join(deps.ProjectDir, ".claude", "settings.json")
		writeTestSettings(t, projectSettings, []byte(`{"env":{"NO_PROXY":"corp.example"}}`+"\n"), 0o600)
		code, _, stderr := runRouteCommand(t, deps, "on", "--dry-run", "--yes")
		if code != 1 {
			t.Fatalf("route on exit = %d, want 1; stderr = %q", code, stderr)
		}
		for _, want := range []string{"NO_PROXY", "project settings", projectSettings} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr = %q, want %q", stderr, want)
			}
		}
	})

	t.Run("project settings.local.json lowercase all_proxy", func(t *testing.T) {
		deps, _, _ := setup(t)
		projectSettings := filepath.Join(deps.ProjectDir, ".claude", "settings.local.json")
		writeTestSettings(t, projectSettings, []byte(`{"env":{"all_proxy":"socks5://corp.example:1080"}}`+"\n"), 0o600)
		code, _, stderr := runRouteCommand(t, deps, "on", "--dry-run", "--yes")
		if code != 1 || !strings.Contains(stderr, "all_proxy") || !strings.Contains(stderr, "project settings") {
			t.Fatalf("route on = %d %q, want project lowercase all_proxy refusal", code, stderr)
		}
	})

	t.Run("shell environment", func(t *testing.T) {
		deps, _, _ := setup(t)
		deps.LookupEnv = func(key string) (string, bool) {
			if key == harness.ALLProxyKey {
				return "http://proxy.corp.example:3128", true
			}
			return "", false
		}
		code, _, stderr := runRouteCommand(t, deps, "on", "--dry-run", "--yes")
		if code != 1 {
			t.Fatalf("route on exit = %d, want 1; stderr = %q", code, stderr)
		}
		for _, want := range []string{"ALL_PROXY", "shell environment", "dials direct", "bypassed"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr = %q, want %q", stderr, want)
			}
		}
	})

	t.Run("no conflict", func(t *testing.T) {
		deps, _, settingsPath := setup(t)
		original := []byte(`{"model":"opus"}` + "\n")
		code, stdout, stderr := runRouteCommand(t, deps, "on", "--dry-run", "--yes")
		if code != 0 {
			t.Fatalf("route on exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "Dry run: no changes written.") {
			t.Errorf("stdout = %q, want dry-run message", stdout)
		}
		if got := readTestSettings(t, settingsPath); string(got) != string(original) {
			t.Errorf("dry run changed settings: %q", got)
		}
	})
}

func TestDoctorProxyConflictsCheck(t *testing.T) {
	setup := func(t *testing.T) (doctorDeps, harness.Env) {
		t.Helper()
		deps, env, _ := doctorProxyDeps(t, true)
		deps.LookupEnv = isolatedLookup
		deps.ManagedSettingsPath = filepath.Join(t.TempDir(), "managed-settings.json")
		deps.ProjectDir = t.TempDir()
		return deps, env
	}

	t.Run("no conflicts", func(t *testing.T) {
		deps, _ := setup(t)
		code, stdout := runDoctorCommand(t, deps)
		if code != 0 {
			t.Fatalf("doctor = %d\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "✓ proxy conflicts") {
			t.Errorf("doctor output missing ✓ proxy conflicts:\n%s", stdout)
		}
	})

	t.Run("shell conflict is reported not refused", func(t *testing.T) {
		deps, _ := setup(t)
		deps.LookupEnv = func(key string) (string, bool) {
			if key == harness.HTTPProxyKey {
				return "http://proxy.corp.example:3128", true
			}
			return "", false
		}
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 {
			t.Fatalf("doctor = %d, want 1\n%s", code, stdout)
		}
		for _, want := range []string{"✗ proxy conflicts", "HTTP_PROXY", "shell environment", "✓ relay"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("doctor output missing %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("managed conflict", func(t *testing.T) {
		deps, _ := setup(t)
		writeTestSettings(t, deps.ManagedSettingsPath, []byte(`{"env":{"https_proxy":"http://proxy.corp.example:3128"}}`+"\n"), 0o644)
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ proxy conflicts") ||
			!strings.Contains(stdout, "https_proxy") || !strings.Contains(stdout, "managed settings") {
			t.Fatalf("doctor = %d\n%s, want managed https_proxy conflict", code, stdout)
		}
	})

	t.Run("project conflict", func(t *testing.T) {
		deps, _ := setup(t)
		path := filepath.Join(deps.ProjectDir, ".claude", "settings.local.json")
		writeTestSettings(t, path, []byte(`{"env":{"ALL_PROXY":"http://proxy.corp.example:3128"}}`+"\n"), 0o600)
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ proxy conflicts") ||
			!strings.Contains(stdout, "ALL_PROXY") || !strings.Contains(stdout, "project settings") {
			t.Fatalf("doctor = %d\n%s, want project ALL_PROXY conflict", code, stdout)
		}
	})

	t.Run("user settings lowercase conflict", func(t *testing.T) {
		deps, env := setup(t)
		settings := `{"env":{"HTTPS_PROXY":"http://127.0.0.1:` + fmt.Sprint(depsPort(t)) +
			`","NO_PROXY":"` + harness.DefaultNoProxy + `","NODE_EXTRA_CA_CERTS":"` + env.CACertPath() +
			`","http_proxy":"http://proxy.corp.example:3128"}}` + "\n"
		_ = deps
		writeTestSettings(t, settingsPathFor(env.Home), []byte(settings), 0o600)
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ proxy conflicts") ||
			!strings.Contains(stdout, "http_proxy") || !strings.Contains(stdout, "user settings") {
			t.Fatalf("doctor = %d\n%s, want user http_proxy conflict", code, stdout)
		}
	})
}

// depsPort extracts the configured relay port from the doctor fixture's
// settings file and client config.
func depsPort(t *testing.T) int {
	t.Helper()
	cfg, err := clientcfg.Load()
	if err != nil {
		t.Fatalf("clientcfg.Load: %v", err)
	}
	return cfg.RelayPort
}

func TestDoctorRouteModeOldBaseURLPhrase(t *testing.T) {
	deps, env, _ := doctorProxyDeps(t, true)
	writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8803/anthropic"}}`+"\n"), 0o600)
	code, stdout := runDoctorCommand(t, deps)
	if code != 1 {
		t.Fatalf("doctor = %d, want 1\n%s", code, stdout)
	}
	want := "run `crucible route claude on` to switch to the proxy route (keeps Remote Control)"
	if !strings.Contains(stdout, want) {
		t.Errorf("doctor output missing %q:\n%s", want, stdout)
	}
	if !strings.Contains(stdout, "✗ remote control") {
		t.Errorf("doctor output missing remote control failure:\n%s", stdout)
	}
}

func TestDoctorProxyVerifiesExactNodeExtraCACertFile(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	hub := proxyTestHub(t)
	startRelayServerForCLI(t, hub.URL, env.CADir(), port)
	if err := clientcfg.Save(clientcfg.Config{
		Hub: hub.URL, Name: "laptop", TokenStore: clientcfg.StoreFile,
		Gateway: hub.URL, RelayPort: port,
	}); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	if _, err := clientcfg.SaveToken(hub.URL, "test-machine-token", false); err != nil {
		t.Fatalf("save token: %v", err)
	}
	writeTestUnitFiles(t, env, port)
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(directSrv.Close)
	settingsPath := settingsPathFor(env.Home)
	writeRouteSettings := func(caPath string) {
		writeTestSettings(t, settingsPath, []byte(`{"env":{`+
			`"HTTPS_PROXY":"http://127.0.0.1:`+fmt.Sprint(port)+`",`+
			`"NO_PROXY":"`+harness.DefaultNoProxy+`",`+
			`"NODE_EXTRA_CA_CERTS":"`+caPath+`"}}`+"\n"), 0o600)
	}
	writeRouteSettings(env.CACertPath())
	deps := doctorDeps{
		Env:                 env,
		Platform:            unit.Linux,
		Manager:             &fakeManager{platform: unit.Linux, active: true},
		HTTP:                &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}},
		DirectURL:           directSrv.URL,
		ProxyProbe:          defaultRelayProbe,
		Now:                 time.Now,
		ManagedSettingsPath: filepath.Join(t.TempDir(), "managed-settings.json"),
		ProjectDir:          t.TempDir(),
		LookupEnv:           isolatedLookup,
	}
	code, stdout := runDoctorCommand(t, deps)
	if code != 0 {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "✓ proxy") || !strings.Contains(stdout, env.CACertPath()) {
		t.Errorf("doctor output = %s, want ✓ proxy naming the exact settings CA file", stdout)
	}

	// A different CA file must fail the relay certificate check.
	otherDir := filepath.Join(t.TempDir(), "other-ca")
	other, err := relay.LoadOrCreateCA(otherDir)
	if err != nil {
		t.Fatalf("create other CA: %v", err)
	}
	writeRouteSettings(other.CertPath())
	code, stdout = runDoctorCommand(t, deps)
	if code != 1 || !strings.Contains(stdout, "✗ proxy") {
		t.Fatalf("doctor = %d\n%s, want ✗ proxy for a CA file the leaf does not chain to", code, stdout)
	}
}

func TestDoctorCANodeCAAndRemoteControlDetails(t *testing.T) {
	t.Run("30 day expiry warning", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		ca, err := relay.LoadCA(env.CADir())
		if err != nil {
			t.Fatalf("LoadCA: %v", err)
		}
		deps.Now = func() time.Time { return ca.ExpiresAt().Add(-29 * 24 * time.Hour) }
		code, stdout := runDoctorCommand(t, deps)
		if code != 0 {
			t.Fatalf("doctor = %d\n%s, want 0 with a warning", code, stdout)
		}
		if !strings.Contains(stdout, "✓ ca") || !strings.Contains(stdout, "warning") || !strings.Contains(stdout, "expires in") {
			t.Errorf("doctor output = %s, want a 30-day CA expiry warning", stdout)
		}
	})

	t.Run("node extra ca relative path", func(t *testing.T) {
		deps, env, port := doctorProxyDeps(t, true)
		writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{`+
			`"HTTPS_PROXY":"http://127.0.0.1:`+fmt.Sprint(port)+`",`+
			`"NO_PROXY":"`+harness.DefaultNoProxy+`",`+
			`"NODE_EXTRA_CA_CERTS":"ca.crt"}}`+"\n"), 0o600)
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ node ca") || !strings.Contains(stdout, "absolute") {
			t.Fatalf("doctor = %d\n%s, want node ca absolute-path failure", code, stdout)
		}
	})

	t.Run("node extra ca not readable", func(t *testing.T) {
		deps, env, port := doctorProxyDeps(t, true)
		missing := filepath.Join(t.TempDir(), "missing-ca.pem")
		writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{`+
			`"HTTPS_PROXY":"http://127.0.0.1:`+fmt.Sprint(port)+`",`+
			`"NO_PROXY":"`+harness.DefaultNoProxy+`",`+
			`"NODE_EXTRA_CA_CERTS":"`+missing+`"}}`+"\n"), 0o600)
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ node ca") || !strings.Contains(stdout, "not readable") {
			t.Fatalf("doctor = %d\n%s, want node ca readable failure", code, stdout)
		}
	})

	for _, key := range []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "CLAUDE_CODE_DISABLE_FEATURE_FLAGS"} {
		t.Run("remote control may disable "+key, func(t *testing.T) {
			deps, env, port := doctorProxyDeps(t, true)
			writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{`+
				`"HTTPS_PROXY":"http://127.0.0.1:`+fmt.Sprint(port)+`",`+
				`"NO_PROXY":"`+harness.DefaultNoProxy+`",`+
				`"NODE_EXTRA_CA_CERTS":"`+env.CACertPath()+`",`+
				`"`+key+`":"1"}}`+"\n"), 0o600)
			code, stdout := runDoctorCommand(t, deps)
			if code != 1 || !strings.Contains(stdout, "✗ remote control") ||
				!strings.Contains(stdout, "may disable") || !strings.Contains(stdout, key) {
				t.Fatalf("doctor = %d\n%s, want remote control may-disable failure", code, stdout)
			}
		})
	}

	t.Run("foreign base URL reason", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://gateway.example/v1"}}`+"\n"), 0o600)
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ remote control") || !strings.Contains(stdout, "foreign") {
			t.Fatalf("doctor = %d\n%s, want foreign base URL remote control reason", code, stdout)
		}
	})

	t.Run("proxy check requires node extra ca from settings", func(t *testing.T) {
		deps, env, port := doctorProxyDeps(t, true)
		writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{`+
			`"HTTPS_PROXY":"http://127.0.0.1:`+fmt.Sprint(port)+`",`+
			`"NO_PROXY":"`+harness.DefaultNoProxy+`"}}`+"\n"), 0o600)
		deps.ProxyProbe = defaultRelayProbe
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ proxy") ||
			!strings.Contains(stdout, "NODE_EXTRA_CA_CERTS is not set") {
			t.Fatalf("doctor = %d\n%s, want proxy failure because NODE_EXTRA_CA_CERTS is not named", code, stdout)
		}
	})

	t.Run("note is informational", func(t *testing.T) {
		deps, _, _ := doctorProxyDeps(t, true)
		code, stdout := runDoctorCommand(t, deps)
		if code != 0 {
			t.Fatalf("doctor = %d\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "✓ note") ||
			!strings.Contains(stdout, "sessions started before the last route change keep their old route until they restart") {
			t.Errorf("doctor output missing informational route-change note:\n%s", stdout)
		}
	})

	t.Run("possible wording", func(t *testing.T) {
		deps, _, _ := doctorProxyDeps(t, true)
		_, stdout := runDoctorCommand(t, deps)
		if !strings.Contains(stdout, "✓ remote control") || !strings.Contains(stdout, "possible") {
			t.Errorf("doctor output = %s, want remote control possible", stdout)
		}
	})
}

func TestDoctorMoreCAFileProblems(t *testing.T) {
	t.Run("key mode 0400 is not 0600", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		if err := os.Chmod(filepath.Join(env.CADir(), "ca.key"), 0o400); err != nil {
			t.Fatalf("chmod key: %v", err)
		}
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ ca") || !strings.Contains(stdout, "0600") {
			t.Fatalf("doctor = %d\n%s, want key mode 0600 failure", code, stdout)
		}
	})

	t.Run("key symlink", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		keyPath := filepath.Join(env.CADir(), "ca.key")
		realKey := filepath.Join(t.TempDir(), "real.key")
		data, err := os.ReadFile(keyPath) // #nosec G304 -- test fixture key path.
		if err != nil {
			t.Fatalf("read key: %v", err)
		}
		if err := os.WriteFile(realKey, data, 0o600); err != nil { // #nosec G703 -- test fixture path.
			t.Fatalf("write real key: %v", err)
		}
		if err := os.Remove(keyPath); err != nil {
			t.Fatalf("remove key: %v", err)
		}
		if err := os.Symlink(realKey, keyPath); err != nil {
			t.Fatalf("symlink key: %v", err)
		}
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ ca") {
			t.Fatalf("doctor = %d\n%s, want key symlink failure", code, stdout)
		}
	})

	t.Run("key does not pair with certificate", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		otherDir := filepath.Join(t.TempDir(), "other-ca")
		if _, err := relay.LoadOrCreateCA(otherDir); err != nil {
			t.Fatalf("create other CA: %v", err)
		}
		otherKey, err := os.ReadFile(filepath.Join(otherDir, "ca.key")) // #nosec G304 -- test fixture key path.
		if err != nil {
			t.Fatalf("read other key: %v", err)
		}
		keyPath := filepath.Join(env.CADir(), "ca.key")
		if err := os.WriteFile(keyPath, otherKey, 0o600); err != nil { // #nosec G703 -- test fixture path.
			t.Fatalf("write mismatched key: %v", err)
		}
		if err := os.Chmod(keyPath, 0o600); err != nil {
			t.Fatalf("chmod key: %v", err)
		}
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ ca") {
			t.Fatalf("doctor = %d\n%s, want key/cert pair failure", code, stdout)
		}
	})

	t.Run("certificate not readable", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root can read a 0000 file")
		}
		deps, env, _ := doctorProxyDeps(t, true)
		certPath := filepath.Join(env.CADir(), "ca.crt")
		if err := os.Chmod(certPath, 0o000); err != nil {
			t.Fatalf("chmod cert: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(certPath, 0o644) }) // #nosec G302 -- restore fixture mode.
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ ca") {
			t.Fatalf("doctor = %d\n%s, want unreadable cert failure", code, stdout)
		}
	})
}

func TestCheckCACertExact(t *testing.T) {
	_, v4, err := net.ParseCIDR("0.0.0.0/0")
	if err != nil {
		t.Fatalf("parse v4: %v", err)
	}
	_, v6, err := net.ParseCIDR("::/0")
	if err != nil {
		t.Fatalf("parse v6: %v", err)
	}
	valid := func() *x509.Certificate {
		return &x509.Certificate{
			PermittedDNSDomainsCritical: true,
			PermittedDNSDomains:         []string{relay.PermittedCAHost},
			ExcludedIPRanges:            []*net.IPNet{v4, v6},
			MaxPathLenZero:              true,
		}
	}
	if err := checkCACertExact(valid()); err != nil {
		t.Fatalf("valid constraints rejected: %v", err)
	}
	ca, err := relay.LoadOrCreateCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatalf("LoadOrCreateCA: %v", err)
	}
	if err := checkCACertExact(ca.Cert()); err != nil {
		t.Fatalf("generated CA constraints rejected: %v", err)
	}

	_, extra, _ := net.ParseCIDR("10.0.0.0/8")
	cases := []struct {
		name   string
		mutate func(*x509.Certificate)
	}{
		{"not critical", func(c *x509.Certificate) { c.PermittedDNSDomainsCritical = false }},
		{"wrong permitted DNS", func(c *x509.Certificate) { c.PermittedDNSDomains = []string{"example.com"} }},
		{"extra permitted DNS", func(c *x509.Certificate) {
			c.PermittedDNSDomains = []string{relay.PermittedCAHost, relay.PermittedCAHost}
		}},
		{"excluded DNS", func(c *x509.Certificate) { c.ExcludedDNSDomains = []string{"example.com"} }},
		{"permitted IP", func(c *x509.Certificate) { c.PermittedIPRanges = []*net.IPNet{extra} }},
		{"only v4 excluded", func(c *x509.Certificate) { c.ExcludedIPRanges = []*net.IPNet{v4} }},
		{"extra excluded IP", func(c *x509.Certificate) { c.ExcludedIPRanges = []*net.IPNet{v4, v6, extra} }},
		{"max path len not zero", func(c *x509.Certificate) { c.MaxPathLen = 1; c.MaxPathLenZero = false }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cert := valid()
			tc.mutate(cert)
			if err := checkCACertExact(cert); err == nil {
				t.Errorf("%s was accepted", tc.name)
			}
		})
	}
}

func TestDoctorHTTPClientsHaveNoProxy(t *testing.T) {
	deps := defaultDoctorDeps(io.Discard, io.Discard)
	tr, ok := deps.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("doctor HTTP transport is %T, want *http.Transport", deps.HTTP.Transport)
	}
	if tr.Proxy != nil {
		t.Error("default doctor HTTP transport uses an environment proxy; Proxy must be nil")
	}
}

func TestDoctorTokenCheckHTTPClientIgnoresProxyEnv(t *testing.T) {
	_ = proxyTestEnv(t)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/events" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(hub.Close)
	if _, err := clientcfg.SaveToken(hub.URL, "test-machine-token", false); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	// A dead proxy in the environment would break the check if the client
	// used it. The built-in token-check client must keep Proxy: nil.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	cfg := clientcfg.Config{Hub: hub.URL, Name: "laptop", TokenStore: clientcfg.StoreFile}
	if err := checkMachineToken(context.Background(), nil, cfg); err != nil {
		t.Fatalf("checkMachineToken used an environment proxy or failed: %v", err)
	}
}
