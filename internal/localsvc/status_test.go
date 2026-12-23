package localsvc

import (
	"context"
	"encoding/json"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
)

type statusCapture struct {
	header http.Header
	body   []byte
	path   string
}

func reserveLoopbackPort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return port
}

func writeStatusSettings(t *testing.T, env harness.Env, envJSON string) {
	t.Helper()
	dir := filepath.Join(env.Home, ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	data := "{\"env\":" + envJSON + "}\n"
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(data), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
}

func TestRunStatusReporterSchemaAndSelfCheck(t *testing.T) {
	port := reserveLoopbackPort(t)
	home := t.TempDir()
	env := harness.Env{
		Home:       home,
		ConfigHome: filepath.Join(home, "xdg"),
		BinaryPath: filepath.Join(home, "bin", "crucible"),
	}
	writeStatusSettings(t, env, fmt.Sprintf(`{"HTTPS_PROXY":"http://127.0.0.1:%d","NO_PROXY":%q,"NODE_EXTRA_CA_CERTS":%q}`,
		port, harness.DefaultNoProxy, env.CACertPath()))

	const token = "test-machine-token-for-status"
	captures := make(chan statusCapture, 64)
	var health atomic.Int32
	hubHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz", "/anthropic/api/hello":
			health.Add(1)
			w.WriteHeader(http.StatusOK)
		case relay.RecordingPath, "/v1/crucible/recording":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"recording":true,"cause":"","machine":"laptop"}`)
		case "/v1/client/status":
			body, _ := io.ReadAll(r.Body)
			select {
			case captures <- statusCapture{header: r.Header.Clone(), body: body, path: r.URL.Path}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		case "/v1/events":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"acked":""}`)
		default:
			http.NotFound(w, r)
		}
	})
	hub := httptest.NewServer(hubHandler)
	t.Cleanup(hub.Close)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			RuntimeDir:  filepath.Join(home, "run"),
			OutboxPath:  filepath.Join(home, "outbox.db"),
			HubAddress:  hub.URL,
			TokenSource: func() (string, error) { return token, nil },
			Relay:       RelayConfig{Port: port, HubURL: hub.URL},
			ClientEnv:   env,
			Status: StatusConfig{
				Interval:      30 * time.Millisecond,
				RetryInitial:  10 * time.Millisecond,
				RetryMax:      20 * time.Millisecond,
				Timeout:       2 * time.Second,
				CheckInterval: 10 * time.Millisecond,
				Version:       strings.Repeat("v", 100),
			},
			Log: io.Discard,
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("localsvc.Run did not stop")
		}
	})

	deadline := time.After(6 * time.Second)
	var got statusCapture
	var parsed map[string]any
	for {
		select {
		case capture := <-captures:
			var doc map[string]any
			if err := json.Unmarshal(capture.body, &doc); err != nil {
				t.Fatalf("decode status JSON: %v\n%s", err, capture.body)
			}
			if doc["relay_ok"] == true && doc["hub_reachable"] == true {
				got = capture
				parsed = doc
				goto found
			}
		case <-deadline:
			t.Fatal("did not receive a healthy status report")
		}
	}
found:
	if got.path != "/v1/client/status" {
		t.Errorf("path = %q", got.path)
	}
	if auth := got.header.Get("Authorization"); auth != "Bearer "+token {
		t.Errorf("Authorization = %q, want machine token header", auth)
	}
	if ct := got.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if strings.Contains(string(got.body), token) {
		t.Error("status body contains the machine token")
	}

	wantKeys := []string{
		"route_mode", "relay_ok", "hub_reachable", "recording_model_calls",
		"recording_hook_events", "ca_expires_at", "ca_hosts",
		"remote_control_possible", "version", "uptime_s",
	}
	if len(parsed) != len(wantKeys) {
		t.Errorf("status JSON has %d keys, want exactly %d: %v", len(parsed), len(wantKeys), parsed)
	}
	for _, key := range wantKeys {
		if _, ok := parsed[key]; !ok {
			t.Errorf("status JSON missing key %q", key)
		}
	}
	if parsed["route_mode"] != "proxy" {
		t.Errorf("route_mode = %v, want proxy", parsed["route_mode"])
	}
	if parsed["relay_ok"] != true {
		t.Errorf("relay_ok = %v, want true", parsed["relay_ok"])
	}
	if parsed["hub_reachable"] != true {
		t.Errorf("hub_reachable = %v, want true", parsed["hub_reachable"])
	}
	if parsed["recording_model_calls"] != true {
		t.Errorf("recording_model_calls = %v, want true", parsed["recording_model_calls"])
	}
	if parsed["recording_hook_events"] != true {
		t.Errorf("recording_hook_events = %v, want true", parsed["recording_hook_events"])
	}
	if parsed["remote_control_possible"] != true {
		t.Errorf("remote_control_possible = %v, want true", parsed["remote_control_possible"])
	}
	version, _ := parsed["version"].(string)
	if len(version) != 64 {
		t.Errorf("version length = %d, want truncated to 64", len(version))
	}
	if uptime, ok := parsed["uptime_s"].(float64); !ok || uptime < 0 {
		t.Errorf("uptime_s = %v, want a non-negative number", parsed["uptime_s"])
	}
	caExpires, ok := parsed["ca_expires_at"].(string)
	if !ok {
		t.Fatalf("ca_expires_at = %v, want RFC3339 string", parsed["ca_expires_at"])
	}
	if _, err := time.Parse(time.RFC3339, caExpires); err != nil {
		t.Errorf("ca_expires_at %q is not RFC3339: %v", caExpires, err)
	}
	hosts, ok := parsed["ca_hosts"].([]any)
	if !ok || len(hosts) != 1 || hosts[0] != "api.anthropic.com" {
		t.Errorf("ca_hosts = %v, want [api.anthropic.com]", parsed["ca_hosts"])
	}
	if health.Load() == 0 {
		t.Error("hub was never health-checked")
	}
	// The status reporter must never touch the real home; all CA files live in
	// the temporary config folder.
	if _, err := os.Stat(env.CACertPath()); err != nil {
		t.Errorf("CA certificate was not created in the temp env: %v", err)
	}
}

func TestStatusReporterLogsOnceAndRetries(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("HTTP_%d", status), func(t *testing.T) {
			var attempts atomic.Int32
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/healthz":
					w.WriteHeader(http.StatusOK)
				case "/v1/client/status":
					attempts.Add(1)
					w.WriteHeader(status)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(hub.Close)

			home := t.TempDir()
			env := harness.Env{Home: home, ConfigHome: filepath.Join(home, "xdg")}
			var log syncBuffer
			r := newStatusReporter(hub.URL, func() (string, error) { return "status-token", nil }, 0,
				&log, env, StatusConfig{
					Interval:      time.Hour,
					RetryInitial:  20 * time.Millisecond,
					RetryMax:      40 * time.Millisecond,
					Timeout:       time.Second,
					CheckInterval: time.Hour,
					Version:       "1.0.0",
				}, true)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				r.run(ctx)
				close(done)
			}()
			deadline := time.Now().Add(3 * time.Second)
			for attempts.Load() < 3 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("status reporter did not stop")
			}
			if got := attempts.Load(); got < 3 {
				t.Errorf("status attempts = %d, want retries after failure", got)
			}
			logged := log.String()
			marker := fmt.Sprintf("HTTP %d", status)
			if got := strings.Count(logged, marker); got != 1 {
				t.Errorf("log has %d occurrences of %q, want exactly 1:\n%s", got, marker, logged)
			}
			if !strings.Contains(logged, "retrying with backoff") {
				t.Errorf("log = %q, want retry backoff notice", logged)
			}
			if strings.Contains(logged, "status-token") {
				t.Errorf("log leaked the machine token:\n%s", logged)
			}
		})
	}
}

func TestStatusReporterRecoversAfterFailure(t *testing.T) {
	var attempts atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/v1/client/status":
			if attempts.Add(1) <= 2 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	home := t.TempDir()
	env := harness.Env{Home: home, ConfigHome: filepath.Join(home, "xdg")}
	var log syncBuffer
	r := newStatusReporter(hub.URL, func() (string, error) { return "status-token", nil }, 0,
		&log, env, StatusConfig{
			Interval:      time.Hour,
			RetryInitial:  10 * time.Millisecond,
			RetryMax:      20 * time.Millisecond,
			Timeout:       time.Second,
			CheckInterval: time.Hour,
			Version:       "1.0.0",
		}, true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for attempts.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("status reporter did not stop")
	}
	if got := strings.Count(log.String(), "HTTP 404"); got != 1 {
		t.Errorf("404 logged %d times, want once:\n%s", got, log.String())
	}
}

func TestStatusReporterDoesNotBlockRelay(t *testing.T) {
	port := reserveLoopbackPort(t)
	home := t.TempDir()
	env := harness.Env{Home: home, ConfigHome: filepath.Join(home, "xdg")}
	release := make(chan struct{})
	statusStarted := make(chan struct{}, 1)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz", "/anthropic/api/hello":
			w.WriteHeader(http.StatusOK)
		case "/v1/client/status":
			select {
			case statusStarted <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			RuntimeDir:  filepath.Join(home, "run"),
			OutboxPath:  filepath.Join(home, "outbox.db"),
			HubAddress:  hub.URL,
			TokenSource: func() (string, error) { return "tok", nil },
			Relay:       RelayConfig{Port: port, HubURL: hub.URL},
			ClientEnv:   env,
			Status: StatusConfig{
				Interval:      time.Hour,
				Timeout:       100 * time.Millisecond,
				CheckInterval: time.Hour,
			},
			Log: io.Discard,
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("localsvc.Run did not stop")
		}
	})
	select {
	case <-statusStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("status reporter did not contact /v1/client/status")
	}

	// While the status endpoint is blocked, the relay still answers the legacy
	// base-URL path.
	relayClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
		},
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodHead,
		fmt.Sprintf("http://127.0.0.1:%d/anthropic/api/hello", port), nil)
	if err != nil {
		t.Fatalf("build relay request: %v", err)
	}
	resp, err := relayClient.Do(req)
	if err != nil {
		t.Fatalf("relay did not answer while status was blocked: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relay status = %d, want 200", resp.StatusCode)
	}
}

func TestStatusRemoteControlDisabledBySettings(t *testing.T) {
	home := t.TempDir()
	env := harness.Env{Home: home, ConfigHome: filepath.Join(home, "xdg")}
	r := newStatusReporter("http://hub.invalid", func() (string, error) { return "", nil }, 8803,
		io.Discard, env, StatusConfig{}, true)
	if r.remoteControlDisabledBySettings() {
		t.Error("missing settings reported Remote Control disabled")
	}
	writeStatusSettings(t, env, `{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC":"1"}`)
	if !r.remoteControlDisabledBySettings() {
		t.Error("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC did not disable Remote Control")
	}
	writeStatusSettings(t, env, `{"CLAUDE_CODE_DISABLE_FEATURE_FLAGS":"1"}`)
	if !r.remoteControlDisabledBySettings() {
		t.Error("CLAUDE_CODE_DISABLE_FEATURE_FLAGS did not disable Remote Control")
	}
	writeStatusSettings(t, env, `{"HTTPS_PROXY":"http://127.0.0.1:8803"}`)
	if r.remoteControlDisabledBySettings() {
		t.Error("unrelated proxy setting reported Remote Control disabled")
	}
}

func TestStatusDetectRouteMode(t *testing.T) {
	home := t.TempDir()
	env := harness.Env{Home: home, ConfigHome: filepath.Join(home, "xdg")}
	r := newStatusReporter("http://hub.invalid", func() (string, error) { return "", nil }, 8803,
		io.Discard, env, StatusConfig{}, true)
	if got := r.detectRouteMode(); got != "off" {
		t.Errorf("missing settings route_mode = %q, want off", got)
	}

	writeStatusSettings(t, env, fmt.Sprintf(`{"HTTPS_PROXY":"http://127.0.0.1:8803","NO_PROXY":%q,"NODE_EXTRA_CA_CERTS":%q}`,
		harness.DefaultNoProxy, env.CACertPath()))
	if got := r.detectRouteMode(); got != "proxy" {
		t.Errorf("proxy settings route_mode = %q, want proxy", got)
	}

	writeStatusSettings(t, env, `{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8803/anthropic"}`)
	if got := r.detectRouteMode(); got != "base-url" {
		t.Errorf("legacy base URL route_mode = %q, want base-url", got)
	}

	writeStatusSettings(t, env, `{"ANTHROPIC_BASE_URL":"https://api.example.invalid"}`)
	if got := r.detectRouteMode(); got != "base-url" {
		t.Errorf("foreign base URL route_mode = %q, want base-url", got)
	}
}

func TestClientStatusNullCAAndEmptyHostsJSON(t *testing.T) {
	home := t.TempDir()
	env := harness.Env{Home: home, ConfigHome: filepath.Join(home, "xdg")}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(hub.Close)
	r := newStatusReporter(hub.URL, func() (string, error) { return "tok", nil }, 0,
		io.Discard, env, StatusConfig{Timeout: time.Second, Version: "1.0.0"}, false)
	status := r.collectStatus(context.Background(), "tok")
	if status.CAExpiresAt != nil {
		t.Errorf("CAExpiresAt = %v, want nil when no CA", status.CAExpiresAt)
	}
	if status.CAHosts == nil || len(status.CAHosts) != 0 {
		t.Errorf("CAHosts = %v, want empty non-nil slice", status.CAHosts)
	}
	if status.RelayOK {
		t.Error("RelayOK = true with no relay port")
	}
	if status.RecordingHookEvents {
		t.Error("RecordingHookEvents = true with outbox disabled")
	}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if !strings.Contains(string(data), `"ca_expires_at":null`) {
		t.Errorf("JSON = %s, want ca_expires_at null", data)
	}
	if !strings.Contains(string(data), `"ca_hosts":[]`) {
		t.Errorf("JSON = %s, want ca_hosts empty array", data)
	}
}

func TestStatusRecordingModelCallsUsesGatewayCheckAndCaches(t *testing.T) {
	var relayHits atomic.Int32
	var recording atomic.Bool
	recording.Store(true)
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != relay.RecordingPath && r.URL.Path != "/v1/crucible/recording" {
			http.NotFound(w, r)
			return
		}
		relayHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if recording.Load() {
			_, _ = io.WriteString(w, `{"recording":true,"cause":"","machine":"laptop"}`)
		} else {
			_, _ = io.WriteString(w, `{"recording":false,"cause":"missing_token","machine":"unknown"}`)
		}
	}))
	t.Cleanup(relaySrv.Close)
	relayURL, err := url.Parse(relaySrv.URL)
	if err != nil {
		t.Fatalf("parse relay URL: %v", err)
	}
	port, err := strconv.Atoi(relayURL.Port())
	if err != nil {
		t.Fatalf("parse relay port: %v", err)
	}

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(hub.Close)

	home := t.TempDir()
	env := harness.Env{Home: home, ConfigHome: filepath.Join(home, "xdg")}
	writeStatusSettings(t, env, fmt.Sprintf(`{"HTTPS_PROXY":"http://127.0.0.1:%d","NO_PROXY":%q,"NODE_EXTRA_CA_CERTS":%q}`,
		port, harness.DefaultNoProxy, env.CACertPath()))

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	r := newStatusReporter(hub.URL, func() (string, error) { return "tok", nil }, port,
		io.Discard, env, StatusConfig{
			Timeout: time.Second,
			Now:     func() time.Time { return now },
			Version: "1.0.0",
		}, true)

	status := r.collectStatus(context.Background(), "tok")
	if !status.RecordingModelCalls {
		t.Fatal("recording_model_calls = false, want true from the gateway check")
	}
	if got := relayHits.Load(); got != 1 {
		t.Fatalf("relay hits = %d, want 1", got)
	}

	// A second report inside five minutes reuses the cached answer.
	now = now.Add(4 * time.Minute)
	recording.Store(false)
	status = r.collectStatus(context.Background(), "tok")
	if !status.RecordingModelCalls {
		t.Error("recording_model_calls = false inside the cache window, want cached true")
	}
	if got := relayHits.Load(); got != 1 {
		t.Errorf("relay hits inside cache window = %d, want 1", got)
	}

	// After five minutes the check runs again and reflects the new answer.
	now = now.Add(90 * time.Second)
	status = r.collectStatus(context.Background(), "tok")
	if status.RecordingModelCalls {
		t.Error("recording_model_calls = true after the gateway reported false")
	}
	if got := relayHits.Load(); got != 2 {
		t.Errorf("relay hits after five minutes = %d, want 2", got)
	}

	// Routing off reports false without asking the relay.
	if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"model":"opus"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	now = now.Add(10 * time.Minute)
	status = r.collectStatus(context.Background(), "tok")
	if status.RecordingModelCalls {
		t.Error("recording_model_calls = true with routing off")
	}
	if got := relayHits.Load(); got != 2 {
		t.Errorf("relay hits with routing off = %d, want 2", got)
	}
}
