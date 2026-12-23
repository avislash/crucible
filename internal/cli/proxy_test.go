package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/setup"
	"github.com/avislash/crucible/internal/unit"
)

func proxyTestEnv(t *testing.T) harness.Env {
	t.Helper()
	home := t.TempDir()
	configHome := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", configHome)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	return harness.Env{
		Home:                 home,
		ConfigHome:           configHome,
		BinaryPath:           filepath.Join(home, "bin", "crucible"),
		AllowTemporaryBinary: true,
	}
}

func proxyTestHub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case relay.RecordingPath, "/v1/crucible/recording":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"recording":true,"cause":"","machine":"laptop"}`)
		case "/healthz", "/anthropic/api/hello", "/anthropic/v1/messages":
			w.WriteHeader(http.StatusOK)
			if r.URL.Path == "/anthropic/v1/messages" {
				_, _ = io.Copy(io.Discard, r.Body)
				_, _ = io.WriteString(w, "ok")
			}
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func startRelayServerForCLI(t *testing.T, hubURL, caDir string, port int) {
	t.Helper()
	srv, err := relay.New(relay.Config{
		Port:          port,
		HubURL:        hubURL,
		CADir:         caDir,
		Log:           io.Discard,
		ProbeInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("listen relay port %d: %v", port, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("relay.Serve: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("relay did not stop")
		}
	})
}

func saveProxyClientConfig(t *testing.T, hubURL string, relayPort int) {
	t.Helper()
	if err := clientcfg.Save(clientcfg.Config{
		Hub:        "http://localhost:8800",
		Name:       "test-machine",
		TokenStore: clientcfg.StoreFile,
		Gateway:    hubURL,
		RelayPort:  relayPort,
	}); err != nil {
		t.Fatalf("clientcfg.Save: %v", err)
	}
}

func proxyRouteDeps(t *testing.T, env harness.Env) harnessDeps {
	t.Helper()
	return harnessDeps{
		Env:             env,
		Stdin:           strings.NewReader(""),
		StdinIsTerminal: true,
		Now:             func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) },
		Platform:        unit.Linux,
		Manager:         &fakeManager{platform: unit.Linux, active: true},
		RelayProbe:      defaultRelayProbe,
	}
}

func TestRouteClaudeOnRealGateWritesProxyKeysAndRemoveCA(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	hub := proxyTestHub(t)
	settingsPath := settingsPathFor(env.Home)
	original := []byte(`{"model":"opus"}` + "\n")
	writeTestSettings(t, settingsPath, original, 0o600)
	saveProxyClientConfig(t, hub.URL, port)
	writeTestUnitFiles(t, env, port)
	startRelayServerForCLI(t, hub.URL, env.CADir(), port)
	deps := proxyRouteDeps(t, env)

	code, stdout, stderr := runRouteCommand(t, deps, "on", "--yes")
	if code != 0 {
		t.Fatalf("route on exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "new Claude Code sessions only") {
		t.Errorf("stdout = %q, want the new sessions only message", stdout)
	}
	installed := readTestSettings(t, settingsPath)
	expectedProxy := fmt.Sprintf(`"HTTPS_PROXY": "http://127.0.0.1:%d"`, port)
	if !bytes.Contains(installed, []byte(expectedProxy)) {
		t.Errorf("settings missing %s:\n%s", expectedProxy, installed)
	}
	if !bytes.Contains(installed, []byte(`"NO_PROXY": "`+harness.DefaultNoProxy+`"`)) {
		t.Errorf("settings missing NO_PROXY:\n%s", installed)
	}
	caPath := env.CACertPath()
	if !filepath.IsAbs(caPath) {
		t.Fatalf("CA path %q is not absolute", caPath)
	}
	if !bytes.Contains(installed, []byte(`"NODE_EXTRA_CA_CERTS": "`+caPath+`"`)) {
		t.Errorf("settings missing absolute NODE_EXTRA_CA_CERTS:\n%s", installed)
	}
	if bytes.Contains(installed, []byte(harness.BaseURLKey)) {
		t.Errorf("route on left ANTHROPIC_BASE_URL:\n%s", installed)
	}
	// The CA must live in the temporary config dir with safe modes.
	info, err := os.Lstat(caPath)
	if err != nil {
		t.Fatalf("CA cert missing: %v", err)
	}
	if info.Mode().Perm()&^0o644 != 0 {
		t.Errorf("CA cert mode = %04o", info.Mode().Perm())
	}
	keyInfo, err := os.Lstat(env.CADir() + "/ca.key")
	if err != nil {
		t.Fatalf("CA key missing: %v", err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Errorf("CA key mode = %04o, want 0600", keyInfo.Mode().Perm())
	}

	// Turning off without --remove-ca keeps the CA.
	code, _, stderr = runRouteCommand(t, deps, "off", "--yes")
	if code != 0 {
		t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
	}
	if got := readTestSettings(t, settingsPath); !bytes.Equal(got, original) {
		t.Errorf("route off did not restore original bytes:\n got %q\nwant %q", got, original)
	}
	if _, err := os.Stat(caPath); err != nil {
		t.Errorf("route off without --remove-ca removed the CA: %v", err)
	}

	// Turning on again, then off with --remove-ca removes the CA files.
	if code, _, stderr := runRouteCommand(t, deps, "on", "--yes"); code != 0 {
		t.Fatalf("second route on exit = %d; stderr = %q", code, stderr)
	}
	code, stdout, stderr = runRouteCommand(t, deps, "off", "--yes", "--remove-ca")
	if code != 0 {
		t.Fatalf("route off --remove-ca exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Removed the crucible CA") {
		t.Errorf("stdout = %q, want CA removal notice", stdout)
	}
	if _, err := os.Lstat(caPath); !os.IsNotExist(err) {
		t.Errorf("CA cert still exists after --remove-ca (err=%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(env.CADir(), "ca.key")); !os.IsNotExist(err) {
		t.Errorf("CA key still exists after --remove-ca (err=%v)", err)
	}

	// --remove-ca is refused with on.
	if code, _, stderr := runRouteCommand(t, deps, "on", "--yes", "--remove-ca"); code != 1 || !strings.Contains(stderr, "--remove-ca") {
		t.Errorf("route on --remove-ca = %d %q, want refusal", code, stderr)
	}
}

func TestRouteClaudeOnRealGateRefusesNonInterceptingRelay(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	// A plain HTTP server that answers 200 to CONNECT but cannot do TLS.
	var sawConnect bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			sawConnect = true
		}
		w.WriteHeader(http.StatusOK)
	})
	settingsPath := settingsPathFor(env.Home)
	original := []byte(`{"model":"opus"}` + "\n")
	writeTestSettings(t, settingsPath, original, 0o600)
	saveProxyClientConfig(t, "http://localhost:8800", port)
	writeTestUnitFiles(t, env, port)
	// A plain HTTP server on the configured relay port answers CONNECT with
	// 200 but cannot do TLS, so the real CONNECT+TLS gate must refuse it.
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	deps := proxyRouteDeps(t, env)

	code, _, stderr := runRouteCommand(t, deps, "on", "--yes")
	if code != 1 {
		t.Fatalf("route on exit = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "routing not enabled") {
		t.Errorf("stderr = %q, want gate refusal", stderr)
	}
	if !sawConnect {
		t.Error("gate never sent a CONNECT to the relay")
	}
	if got := readTestSettings(t, settingsPath); !bytes.Equal(got, original) {
		t.Errorf("failed gate changed settings:\n got %q\nwant %q", got, original)
	}
}

func reserveTestPort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestRouteClaudeMigratesCrucibleBaseURLByteForByte(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	hub := proxyTestHub(t)
	settingsPath := settingsPathFor(env.Home)
	original := []byte("{\n  \"model\": \"opus\",\n  \"env\": {\"EDITOR\": \"vim\"}\n}\n")
	writeTestSettings(t, settingsPath, original, 0o640)
	saveProxyClientConfig(t, hub.URL, port)
	writeTestUnitFiles(t, env, port)
	startRelayServerForCLI(t, hub.URL, env.CADir(), port)

	// Install the legacy base-URL route the way older crucible did.
	adapter := harness.NewClaude(env)
	legacyURL := fmt.Sprintf("http://127.0.0.1:%d/anthropic", port)
	changes, updated, err := adapter.PlanSetBaseURL(nil, harness.RouteOptions{
		SettingsPath: settingsPath, Value: legacyURL, Enable: true,
	})
	if err != nil {
		t.Fatalf("legacy PlanSetBaseURL: %v", err)
	}
	for _, change := range changes {
		backup, err := setup.Apply(change, env.BackupDir(), time.Now())
		if err != nil {
			t.Fatalf("apply legacy change: %v", err)
		}
		if updated != nil && updated.Route != nil && updated.Route.BackupPath == "" {
			updated.Route.BackupPath = backup
		}
	}
	state, err := harness.LoadState(env)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	state.PutRecord("claude", harness.Record{Targets: map[string]*harness.Target{settingsPath: updated}})
	if err := harness.SaveState(env, state); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	if !bytes.Contains(readTestSettings(t, settingsPath), []byte(legacyURL)) {
		t.Fatal("legacy base URL was not installed")
	}

	deps := proxyRouteDeps(t, env)
	code, stdout, stderr := runRouteCommand(t, deps, "on", "--yes")
	if code != 0 {
		t.Fatalf("migrate route on exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "new Claude Code sessions only") {
		t.Errorf("stdout = %q, want new sessions notice", stdout)
	}
	migrated := readTestSettings(t, settingsPath)
	if bytes.Contains(migrated, []byte(legacyURL)) || bytes.Contains(migrated, []byte(harness.BaseURLKey)) {
		t.Errorf("migration left the base URL:\n%s", migrated)
	}
	if !bytes.Contains(migrated, []byte(`"HTTPS_PROXY"`)) {
		t.Errorf("migration did not write the proxy route:\n%s", migrated)
	}
	if !bytes.Contains(migrated, []byte(`"EDITOR": "vim"`)) {
		t.Errorf("migration lost user env:\n%s", migrated)
	}

	code, _, stderr = runRouteCommand(t, deps, "off", "--yes")
	if code != 0 {
		t.Fatalf("route off exit = %d; stderr = %q", code, stderr)
	}
	if got := readTestSettings(t, settingsPath); !bytes.Equal(got, original) {
		t.Errorf("off after migration did not restore pre-crucible bytes:\n got %q\nwant %q", got, original)
	}
}

func TestInitClientWritesProxyRouteWithRealGate(t *testing.T) {
	deps := testInitClientDeps(t, "")
	port := reserveTestPort(t)
	hub := proxyTestHub(t)
	startRelayServerForCLI(t, hub.URL, deps.Env.CADir(), port)
	deps.RelayProbe = defaultRelayProbe
	deps.RelayTest = nil
	deps.Manager = &fakeManager{platform: unit.Linux, active: true}

	code, stdout, stderr := runInitClientCommand(t, deps,
		"--yes", "--hub", hub.URL, "--relay-port", strconv.Itoa(port))
	if code != 0 {
		t.Fatalf("init client exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "new Claude Code sessions only") {
		t.Errorf("stdout = %q, want new sessions notice", stdout)
	}
	settings := readFileOrEmpty(t, settingsPathFor(deps.Env.Home))
	if !bytes.Contains(settings, []byte(fmt.Sprintf(`"HTTPS_PROXY": "http://127.0.0.1:%d"`, port))) {
		t.Errorf("init client did not write HTTPS_PROXY:\n%s", settings)
	}
	caPath := deps.Env.CACertPath()
	if !bytes.Contains(settings, []byte(`"NODE_EXTRA_CA_CERTS": "`+caPath+`"`)) {
		t.Errorf("init client did not write absolute CA path:\n%s", settings)
	}
	if !bytes.Contains(settings, []byte(`"NO_PROXY": "`+harness.DefaultNoProxy+`"`)) {
		t.Errorf("init client did not write NO_PROXY:\n%s", settings)
	}
	if bytes.Contains(settings, []byte(harness.BaseURLKey)) {
		t.Errorf("init client wrote ANTHROPIC_BASE_URL:\n%s", settings)
	}
	if _, err := os.Stat(caPath); err != nil {
		t.Errorf("init client did not create the CA: %v", err)
	}
}

func TestRouteClaudeDryRunWritesNoCAOrSettings(t *testing.T) {
	env := proxyTestEnv(t)
	port := reserveTestPort(t)
	hub := proxyTestHub(t)
	settingsPath := settingsPathFor(env.Home)
	original := []byte(`{"model":"opus"}` + "\n")
	writeTestSettings(t, settingsPath, original, 0o600)
	saveProxyClientConfig(t, hub.URL, port)
	writeTestUnitFiles(t, env, port)
	deps := proxyRouteDeps(t, env)
	code, stdout, stderr := runRouteCommand(t, deps, "on", "--dry-run", "--yes")
	if code != 0 {
		t.Fatalf("dry run exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Dry run: no changes written.") {
		t.Errorf("stdout = %q, want dry-run line", stdout)
	}
	if got := readTestSettings(t, settingsPath); !bytes.Equal(got, original) {
		t.Errorf("dry run changed settings:\n got %q\nwant %q", got, original)
	}
	if _, err := os.Lstat(env.CACertPath()); !os.IsNotExist(err) {
		t.Errorf("dry run created the CA (err=%v)", err)
	}
}

// --- doctor proxy/CA checks -----------------------------------------------

func doctorProxyDeps(t *testing.T, active bool) (doctorDeps, harness.Env, int) {
	t.Helper()
	env := proxyTestEnv(t)
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == relay.RecordingPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"recording":true,"cause":"","machine":"laptop"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(relaySrv.Close)
	relayURL, err := url.Parse(relaySrv.URL)
	if err != nil {
		t.Fatalf("parse relay URL: %v", err)
	}
	port, err := strconv.Atoi(relayURL.Port())
	if err != nil {
		t.Fatalf("relay port: %v", err)
	}
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/events" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(hubSrv.Close)
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(directSrv.Close)

	home := env.Home
	configHome := env.ConfigHome
	if err := clientcfg.Save(clientcfg.Config{
		Hub: hubSrv.URL, Name: "laptop", TokenStore: clientcfg.StoreFile,
		Gateway: hubSrv.URL, RelayPort: port,
	}); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	if _, err := clientcfg.SaveToken(hubSrv.URL, "test-machine-token", false); err != nil {
		t.Fatalf("save token: %v", err)
	}
	files, err := unit.Files(unit.Linux, env.BinaryPath, port, configHome, home)
	if err != nil {
		t.Fatalf("unit files: %v", err)
	}
	for _, file := range files {
		if err := os.MkdirAll(filepath.Dir(file.Path), 0o700); err != nil {
			t.Fatalf("mkdir unit: %v", err)
		}
		if err := os.WriteFile(file.Path, file.Data, 0o644); err != nil { // #nosec G306 -- test fixture.
			t.Fatalf("write unit: %v", err)
		}
	}
	if _, err := relay.LoadOrCreateCA(env.CADir()); err != nil {
		t.Fatalf("create CA: %v", err)
	}
	writeTestSettings(t, settingsPathFor(home), []byte(`{"env":{`+
		`"HTTPS_PROXY":"http://127.0.0.1:`+strconv.Itoa(port)+`",`+
		`"NO_PROXY":"`+harness.DefaultNoProxy+`",`+
		`"NODE_EXTRA_CA_CERTS":"`+env.CACertPath()+`"}}`+"\n"), 0o600)

	return doctorDeps{
		Env:       env,
		Platform:  unit.Linux,
		Manager:   &fakeManager{platform: unit.Linux, active: active},
		HTTP:      &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}},
		DirectURL: directSrv.URL,
		ProxyProbe: func(context.Context, string, string) error {
			return nil
		},
		Now: time.Now,
	}, env, port
}

func TestDoctorProxyCAChecksAllPass(t *testing.T) {
	deps, env, _ := doctorProxyDeps(t, true)
	code, stdout := runDoctorCommand(t, deps)
	if code != 0 {
		t.Fatalf("doctor = %d\n%s", code, stdout)
	}
	for _, want := range []string{"✓ ca", "✓ proxy", "✓ route", "✓ remote control"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("doctor output missing %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stdout, env.CADir()) && !strings.Contains(stdout, "valid until") {
		t.Error("doctor ca check does not report validity")
	}
}

func TestDoctorFlagsCAProblems(t *testing.T) {
	t.Run("missing CA", func(t *testing.T) {
		deps, _, _ := doctorProxyDeps(t, true)
		if err := relay.RemoveCA(deps.Env.CADir()); err != nil {
			t.Fatalf("remove CA: %v", err)
		}
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ ca") {
			t.Fatalf("doctor = %d\n%s, want ca failure", code, stdout)
		}
	})
	t.Run("expired CA", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		ca, err := relay.LoadCA(env.CADir())
		if err != nil {
			t.Fatalf("LoadCA: %v", err)
		}
		deps.Now = func() time.Time { return ca.ExpiresAt().Add(time.Hour) }
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ ca") || !strings.Contains(stdout, "expired") {
			t.Fatalf("doctor = %d\n%s, want expired CA failure", code, stdout)
		}
	})
	t.Run("unsafe key mode", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		if err := os.Chmod(filepath.Join(env.CADir(), "ca.key"), 0o644); err != nil { //nolint:gosec // test intentionally widens the key mode.
			t.Fatalf("chmod key: %v", err)
		}
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ ca") {
			t.Fatalf("doctor = %d\n%s, want unsafe key failure", code, stdout)
		}
	})
}

func TestDoctorFlagsProxyAndRouteProblems(t *testing.T) {
	t.Run("proxy probe fails", func(t *testing.T) {
		deps, _, _ := doctorProxyDeps(t, true)
		deps.ProxyProbe = func(context.Context, string, string) error {
			return errors.New("tls: failed to verify certificate")
		}
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ proxy") || !strings.Contains(stdout, "✗ remote control") {
			t.Fatalf("doctor = %d\n%s, want proxy and remote control failures", code, stdout)
		}
	})
	t.Run("route settings mismatch", func(t *testing.T) {
		deps, env, port := doctorProxyDeps(t, true)
		writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{"HTTPS_PROXY":"http://127.0.0.1:1","NO_PROXY":"localhost","NODE_EXTRA_CA_CERTS":"`+env.CACertPath()+`"}}`+"\n"), 0o600)
		_ = port
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ route") {
			t.Fatalf("doctor = %d\n%s, want route failure", code, stdout)
		}
	})
	t.Run("legacy base URL reported", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8803/anthropic"}}`+"\n"), 0o600)
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 {
			t.Fatalf("doctor = %d, want 1 for legacy base URL\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "legacy base-URL mode") {
			t.Errorf("doctor output = %s, want legacy base-URL detail", stdout)
		}
		if !strings.Contains(stdout, "✗ remote control") {
			t.Errorf("doctor output = %s, want remote control failure", stdout)
		}
	})
	t.Run("foreign base URL conflict", func(t *testing.T) {
		deps, env, _ := doctorProxyDeps(t, true)
		writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://gateway.example/v1"}}`+"\n"), 0o600)
		code, stdout := runDoctorCommand(t, deps)
		if code != 1 || !strings.Contains(stdout, "✗ route") {
			t.Fatalf("doctor = %d\n%s, want route conflict failure", code, stdout)
		}
	})
}

func TestDoctorRouteOffIsOK(t *testing.T) {
	deps, env, _ := doctorProxyDeps(t, true)
	writeTestSettings(t, settingsPathFor(env.Home), []byte(`{"model":"opus"}`+"\n"), 0o600)
	code, stdout := runDoctorCommand(t, deps)
	if code != 0 {
		t.Fatalf("doctor = %d, want 0 when routing is intentionally off\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "✓ route") || !strings.Contains(stdout, "✓ remote control") {
		t.Errorf("doctor output = %s, want route/remote control ok", stdout)
	}
}
