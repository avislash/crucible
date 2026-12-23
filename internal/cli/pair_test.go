package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/service"
)

const (
	testPairID     = "test-pair-id"
	testPairCode   = "KQ7-M4X"
	testPollSecret = "test-poll-secret"
	testToken      = "test-machine-token"
)

func waitForCond(t *testing.T, timeout time.Duration, condition func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return condition()
}

// fakePairServer implements the pairing API shapes without a database.
type fakePairServer struct {
	server *httptest.Server

	mu          sync.Mutex
	created     int
	polls       int
	status      string
	name        string
	token       string
	expiresAt   time.Time
	pollMissing bool
}

func newFakePairServer(t *testing.T) *fakePairServer {
	t.Helper()
	f := &fakePairServer{
		status:    "pending",
		name:      "laptop",
		token:     testToken,
		expiresAt: time.Now().Add(10 * time.Minute),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakePairServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/pair":
		var req pairCreateRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.created++
		expires := f.expiresAt
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pairCreateResponse{ //nolint:gosec // the pairing API returns the poll secret once
			ID:        testPairID,
			Code:      testPairCode,
			Secret:    testPollSecret,
			ExpiresAt: expires.UTC().Format(time.RFC3339),
		})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/pair/"):
		f.mu.Lock()
		f.polls++
		missing := f.pollMissing
		status, name, token := f.status, f.name, f.token
		f.mu.Unlock()

		if missing || r.Header.Get("Authorization") != "Pair "+testPollSecret {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch status {
		case "approved":
			_ = json.NewEncoder(w).Encode(pairPollResponse{Status: status, Token: token, Name: name})
		case "denied":
			_ = json.NewEncoder(w).Encode(pairPollResponse{Status: status})
		default:
			_ = json.NewEncoder(w).Encode(pairPollResponse{Status: "pending"})
		}
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (f *fakePairServer) setStatus(status string) {
	f.mu.Lock()
	f.status = status
	f.mu.Unlock()
}

func (f *fakePairServer) createdCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created
}

func (f *fakePairServer) pollCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.polls
}

func (f *fakePairServer) setExpiry(t time.Time) {
	f.mu.Lock()
	f.expiresAt = t
	f.mu.Unlock()
}

func (f *fakePairServer) setPollMissing(missing bool) {
	f.mu.Lock()
	f.pollMissing = missing
	f.mu.Unlock()
}

func useTempClientConfig(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	keyring.MockInit()
}

// startPair runs runPair in a goroutine and returns its result channel and the
// output buffers.
func startPair(ctx context.Context, t *testing.T, opts pairOptions) (chan error, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runPair(ctx, &out, opts)
	}()
	return done, &out
}

func TestPairApprovedStoresTokenAndConfig(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)
	expiresAt := time.Now().Add(10 * time.Minute).Truncate(time.Minute).Local()
	srv.setExpiry(expiresAt)

	done, out := startPair(context.Background(), t, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	})
	if !waitForCond(t, 5*time.Second, func() bool { return srv.pollCount() > 0 }) {
		t.Fatal("runPair did not poll the hub")
	}
	srv.setStatus("approved")

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runPair: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runPair did not finish after approval")
	}

	if !strings.Contains(out.String(), "Approve on the hub:  crucible server pair approve "+testPairCode) {
		t.Errorf("stdout = %q, want the hub approval command", out.String())
	}
	if !strings.Contains(out.String(), "run this in the hub folder") ||
		!strings.Contains(out.String(), "docker compose -f compose.yaml exec api crucible server pair approve "+testPairCode) {
		t.Errorf("stdout = %q, want the hub-folder Compose hint", out.String())
	}
	if want := expiresAt.Local().Format("2006-01-02 15:04"); !strings.Contains(out.String(), want) {
		t.Errorf("stdout = %q, want the expiry time %q", out.String(), want)
	}
	if !strings.Contains(out.String(), "Code expires at:") {
		t.Errorf("stdout = %q, want an expiry line", out.String())
	}
	if !strings.Contains(out.String(), `Paired as "laptop"`) {
		t.Errorf("stdout = %q, want the paired line", out.String())
	}
	for label, secret := range map[string]string{
		"poll secret":   testPollSecret,
		"machine token": testToken,
	} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("output contains the %s", label)
		}
	}

	cfg, err := clientcfg.Load()
	if err != nil {
		t.Fatalf("Load client config: %v", err)
	}
	if cfg.Hub != srv.server.URL || cfg.Name != "laptop" || cfg.TokenStore != clientcfg.StoreKeychain {
		t.Errorf("config = %+v, want hub %q, name laptop and keychain store", cfg, srv.server.URL)
	}
	token, err := clientcfg.LoadToken(cfg.Hub, cfg.TokenStore)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if token != testToken {
		t.Error("stored token does not match the approved token")
	}
}

func TestPairDenied(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)
	srv.setStatus("denied")

	err := runPair(context.Background(), io.Discard, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("runPair = %v, want a denied error", err)
	}
	if _, err := clientcfg.Load(); !errors.Is(err, clientcfg.ErrNotConfigured) {
		t.Errorf("a denied pairing wrote client config: %v", err)
	}
}

func TestPairExpiredBeforePolling(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)
	srv.setExpiry(time.Now().Add(-time.Minute))

	err := runPair(context.Background(), io.Discard, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	})
	if err == nil || err.Error() != pairExpiredMessage {
		t.Fatalf("runPair = %v, want %q", err, pairExpiredMessage)
	}
	if srv.pollCount() != 0 {
		t.Errorf("runPair polled %d times after expiry, want 0", srv.pollCount())
	}
}

func TestPairExpiredOnPoll(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)
	srv.setPollMissing(true)

	err := runPair(context.Background(), io.Discard, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	})
	if err == nil || err.Error() != pairExpiredMessage {
		t.Fatalf("runPair = %v, want %q", err, pairExpiredMessage)
	}
}

func TestPairComposeApproveHintWithKnownHubFolder(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)
	srv.setStatus("approved")

	const hubFolder = "/srv/crucible/hub"
	var out bytes.Buffer
	err := runPair(context.Background(), &out, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
		hubFolder:    hubFolder,
	})
	if err != nil {
		t.Fatalf("runPair: %v", err)
	}
	want := "docker compose -f " + filepath.Join(hubFolder, "compose.yaml") +
		" exec api crucible server pair approve " + testPairCode
	if !strings.Contains(out.String(), want) {
		t.Errorf("stdout = %q, want %q", out.String(), want)
	}
	if strings.Contains(out.String(), "run this in the hub folder") {
		t.Errorf("stdout = %q, should not say the hub folder is unknown", out.String())
	}
}

func TestPairCancelledByContext(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)

	ctx, cancel := context.WithCancel(context.Background())
	done, out := startPair(ctx, t, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	})
	if !waitForCond(t, 5*time.Second, func() bool { return srv.pollCount() > 0 }) {
		t.Fatal("runPair did not poll the hub")
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runPair after cancel = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runPair did not stop after cancellation")
	}
	if !strings.Contains(out.String(), "cancelled") {
		t.Errorf("stdout = %q, want a cancelled line", out.String())
	}
	if _, err := clientcfg.Load(); !errors.Is(err, clientcfg.ErrNotConfigured) {
		t.Errorf("a cancelled pairing wrote client config: %v", err)
	}
	if _, err := clientcfg.LoadToken(srv.server.URL, clientcfg.StoreKeychain); !errors.Is(err, clientcfg.ErrTokenNotFound) {
		t.Errorf("a cancelled pairing stored a token: %v", err)
	}
}

func TestPairAlreadyPaired(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)

	hub, err := clientcfg.NormalizeHub(srv.server.URL)
	if err != nil {
		t.Fatalf("NormalizeHub: %v", err)
	}
	if _, err := clientcfg.SaveToken(hub, testToken, true); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if err := clientcfg.Save(clientcfg.Config{Hub: hub, Name: "laptop", TokenStore: clientcfg.StoreKeychain}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	var out bytes.Buffer
	err = runPair(context.Background(), &out, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("runPair: %v", err)
	}
	if !strings.Contains(out.String(), "Already paired") {
		t.Errorf("stdout = %q, want an already-paired line", out.String())
	}
	if srv.createdCount() != 0 {
		t.Errorf("runPair created %d pairing request(s), want 0", srv.createdCount())
	}
}

func TestPairForceReplacesToken(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)

	hub, err := clientcfg.NormalizeHub(srv.server.URL)
	if err != nil {
		t.Fatalf("NormalizeHub: %v", err)
	}
	if _, err := clientcfg.SaveToken(hub, "old-token-value", true); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if err := clientcfg.Save(clientcfg.Config{Hub: hub, Name: "laptop", TokenStore: clientcfg.StoreKeychain}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	srv.setStatus("approved")

	var out bytes.Buffer
	err = runPair(context.Background(), &out, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		force:        true,
		pollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("runPair: %v", err)
	}
	if !strings.Contains(out.String(), `Paired as "laptop"`) {
		t.Errorf("stdout = %q, want the paired line", out.String())
	}
	if srv.createdCount() != 1 {
		t.Errorf("runPair created %d pairing request(s), want 1", srv.createdCount())
	}

	cfg, err := clientcfg.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	token, err := clientcfg.LoadToken(cfg.Hub, cfg.TokenStore)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if token != testToken {
		t.Error("stored token was not replaced")
	}
}

func TestPairRejectsUnsafeHubAddress(t *testing.T) {
	useTempClientConfig(t)
	err := runPair(context.Background(), io.Discard, pairOptions{
		hub:          "http://example.com",
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "plain http is allowed only") {
		t.Fatalf("runPair = %v, want a plain-http refusal", err)
	}
}

func TestPairRejectsInvalidName(t *testing.T) {
	useTempClientConfig(t)
	err := runPair(context.Background(), io.Discard, pairOptions{
		hub:          "http://localhost:8800",
		name:         "bad name",
		pollInterval: 5 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "invalid name") {
		t.Fatalf("runPair = %v, want an invalid-name error", err)
	}
}

func TestPairRequiresHub(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CRUCIBLE_HUB", "")
	code, _, stderr := run("pair")
	if code != 1 || !strings.Contains(stderr, "no hub address") {
		t.Errorf("pair without a hub = %d stderr=%q, want 1 and a hub error", code, stderr)
	}
}

func TestUnpairRemovesTokensAndKeepsHub(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)

	hub, err := clientcfg.NormalizeHub(srv.server.URL)
	if err != nil {
		t.Fatalf("NormalizeHub: %v", err)
	}
	if _, err := clientcfg.SaveToken(hub, testToken, true); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if err := clientcfg.Save(clientcfg.Config{Hub: hub, Name: "laptop", TokenStore: clientcfg.StoreKeychain}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	var out, errOut bytes.Buffer
	if err := newUnpairCommand(&out, &errOut).RunE(nil, nil); err != nil {
		t.Fatalf("unpair: %v", err)
	}
	if !strings.Contains(out.String(), "Unpaired from "+hub) {
		t.Errorf("stdout = %q, want an unpaired line", out.String())
	}
	if !strings.Contains(out.String(), "crucible server machine revoke laptop") {
		t.Errorf("stdout = %q, want the hub-side revoke reminder", out.String())
	}
	if strings.Contains(out.String(), testToken) || strings.Contains(errOut.String(), testToken) {
		t.Error("unpair output contains the machine token")
	}

	cfg, err := clientcfg.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Hub != hub {
		t.Errorf("hub = %q, want it kept", cfg.Hub)
	}
	if cfg.Name != "" || cfg.TokenStore != "" {
		t.Errorf("config = %+v, want the pairing cleared", cfg)
	}
	if _, err := clientcfg.LoadToken(hub, clientcfg.StoreKeychain); !errors.Is(err, clientcfg.ErrTokenNotFound) {
		t.Errorf("token survived unpair: %v", err)
	}
}

func TestUnpairWithoutConfig(t *testing.T) {
	useTempClientConfig(t)
	var out, errOut bytes.Buffer
	if err := newUnpairCommand(&out, &errOut).RunE(nil, nil); err != nil {
		t.Fatalf("unpair: %v", err)
	}
	if !strings.Contains(out.String(), "not paired") {
		t.Errorf("stdout = %q, want a not-paired line", out.String())
	}
}

func TestPairForcePreservesGatewayAndRelayPort(t *testing.T) {
	useTempClientConfig(t)
	srv := newFakePairServer(t)
	hub, err := clientcfg.NormalizeHub(srv.server.URL)
	if err != nil {
		t.Fatalf("NormalizeHub: %v", err)
	}
	if _, err := clientcfg.SaveToken(hub, "old-token-value", true); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if err := clientcfg.Save(clientcfg.Config{
		Hub:        hub,
		Name:       "laptop",
		TokenStore: clientcfg.StoreKeychain,
		Gateway:    "http://localhost:8801",
		RelayPort:  8803,
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Add an unknown future field to prove pair preserves fields it does not own.
	cfgPath, pathErr := clientcfg.ConfigPath()
	if pathErr != nil {
		t.Fatalf("ConfigPath: %v", pathErr)
	}
	rawBefore, readErr := os.ReadFile(cfgPath) // #nosec G304 -- test fixture path.
	if readErr != nil {
		t.Fatalf("read client.json: %v", readErr)
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawBefore, &rawMap); err != nil {
		t.Fatalf("decode client.json: %v", err)
	}
	rawMap["future_field"] = json.RawMessage(`"keep-me"`)
	rawBefore, _ = json.Marshal(rawMap)
	if err := os.WriteFile(cfgPath, rawBefore, 0o600); err != nil { // #nosec G306 -- test fixture is private.
		t.Fatalf("write client.json: %v", err)
	}
	srv.setStatus("approved")

	if err := runPair(context.Background(), io.Discard, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		force:        true,
		pollInterval: 5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("runPair --force: %v", err)
	}

	cfg, err := clientcfg.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Gateway != "http://localhost:8801" || cfg.RelayPort != 8803 {
		t.Errorf("pair --force dropped settings: %+v, want gateway and relay_port kept", cfg)
	}
	if cfg.Hub != hub || cfg.Name != "laptop" || cfg.TokenStore != clientcfg.StoreKeychain {
		t.Errorf("pair --force config = %+v", cfg)
	}
	cfgPath, err = clientcfg.ConfigPath()
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	rawData, err := os.ReadFile(cfgPath) // #nosec G304 -- test fixture path.
	if err != nil {
		t.Fatalf("read client.json: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawData, &raw); err != nil {
		t.Fatalf("decode raw client.json: %v", err)
	}
	if string(raw["gateway"]) != `"http://localhost:8801"` || string(raw["relay_port"]) != "8803" {
		t.Errorf("raw client.json = %s, want gateway and relay_port preserved", rawData)
	}
	if string(raw["future_field"]) != `"keep-me"` {
		t.Errorf("pair --force dropped unknown future_field: %s", rawData)
	}
}

func TestPairNotifiesRunningServiceTokenChange(t *testing.T) {
	useTempClientConfig(t)
	keyring.MockInit()
	runtimeParent := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeParent)
	runtimeDir := filepath.Join(runtimeParent, "crucible")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatalf("mkdir runtime: %v", err)
	}
	sockPath := service.SocketPath(runtimeDir)
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen service socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	opCh := make(chan string, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		line, readErr := bufio.NewReader(conn).ReadBytes('\n')
		if readErr != nil {
			return
		}
		var req service.Request
		if json.Unmarshal(line, &req) == nil {
			opCh <- req.Op
		}
		_, _ = conn.Write([]byte("{}\n"))
	}()

	srv := newFakePairServer(t)
	srv.setStatus("approved")
	if err := runPair(context.Background(), io.Discard, pairOptions{
		hub:          srv.server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("runPair: %v", err)
	}

	select {
	case op := <-opCh:
		if op != "reload-token" {
			t.Errorf("service received op %q, want reload-token", op)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pair did not notify the running service of the token change")
	}
}
