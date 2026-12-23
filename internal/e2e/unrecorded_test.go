//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/cli"
	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
)

// startRelayWithoutToken starts a second loopback relay with no token source,
// pointed at the stack's gateway and local fake upstreams.
func startRelayWithoutToken(t *testing.T, s *stack, ca *relay.CA) (int, string) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for relay without token: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv, err := relay.New(relay.Config{
		Port:          port,
		HubURL:        s.gwURL,
		Log:           s.logs,
		CA:            ca,
		ProbeInterval: 25 * time.Millisecond,
		ProbeTimeout:  50 * time.Millisecond,
	})
	if err != nil {
		_ = ln.Close()
		t.Fatalf("relay.New without token: %v", err)
	}
	directURL, err := url.Parse(s.directUpstream.url)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("parse direct upstream URL: %v", err)
	}
	relay.SetDirectURLForTest(srv, directURL)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("relay without token did not stop")
		}
	})
	return port, "http://" + ln.Addr().String()
}

func sendModelRequestToRelay(t *testing.T, relayBase string, body []byte, sessionID string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		relayBase+"/anthropic/v1/messages?beta=true", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build model request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Claude-Code-Session-Id", sessionID)
	req.Header.Set("Authorization", "Bearer e2e-test")
	resp, err := newHTTPClient().Do(req)
	if err != nil {
		t.Fatalf("send model request through relay without token: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read model response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("model response status = %d, want 200", resp.StatusCode)
	}
	return data
}

// TestRelayWithoutTokenSourceProducesUnrecordedGapAndDoctorFails sends a model
// call through a relay with no token source: the hub gateway still forwards it
// but stores an unrecorded gap, and doctor's recording check reports the
// missing token.
func TestRelayWithoutTokenSourceProducesUnrecordedGapAndDoctorFails(t *testing.T) {
	s := newStack(t)

	home := t.TempDir()
	t.Setenv("HOME", home)
	configHome := os.Getenv("XDG_CONFIG_HOME")
	env := harness.Env{
		Home:       home,
		ConfigHome: configHome,
	}

	// Doctor needs a CA in the client config folder and a routing-on settings
	// file pointing at the tokenless relay.
	ca, err := relay.LoadOrCreateCA(env.CADir())
	if err != nil {
		t.Fatalf("create client CA: %v", err)
	}
	relayPort, relayURL := startRelayWithoutToken(t, s, ca)

	if err := clientcfg.Save(clientcfg.Config{
		Hub:        s.apiURL,
		Name:       s.clientName,
		TokenStore: clientcfg.StoreFile,
		Gateway:    s.gwURL,
		RelayPort:  relayPort,
	}); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	settings := `{"env":{"HTTPS_PROXY":"http://127.0.0.1:` + strconv.Itoa(relayPort) +
		`","NO_PROXY":"` + harness.DefaultNoProxy +
		`","NODE_EXTRA_CA_CERTS":"` + env.CACertPath() + `"}}` + "\n"
	if err := os.WriteFile(settingsPath, []byte(settings), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}

	secret := randSecret(t)
	email := randEmail(t)
	body := s.modelRequestBody(t, secret, email)
	claudeID := s.fixture.RequestHeaders["x-claude-code-session-id"]

	got := sendModelRequestToRelay(t, relayURL, body, claudeID)
	if !bytes.Equal(got, []byte(s.fixture.ResponseSSE)) {
		t.Fatalf("client received %d bytes, want the exact %d upstream bytes",
			len(got), len(s.fixture.ResponseSSE))
	}

	session := "cc_" + claudeID
	events := s.waitForEvents(t, session, event.KindGap)
	gap := events[event.KindGap]
	if gap.Machine != "unknown" {
		t.Errorf("gap machine = %q, want unknown", gap.Machine)
	}
	wantString(t, gap.Data, "reason", "unrecorded")
	wantString(t, gap.Data, "cause", "missing_token")
	wantString(t, gap.Data, "model", "claude-opus-5-5")
	wantString(t, gap.Data, "class", "turn")
	wantString(t, gap.Data, "claude_session_id", claudeID)
	wantNumber(t, gap.Data, "request_bytes", float64(len(body)))
	wantNumber(t, gap.Data, "count", 1)
	encoded, err := json.Marshal(gap)
	if err != nil {
		t.Fatalf("marshal gap event: %v", err)
	}
	if bytes.Contains(encoded, []byte(secret)) || bytes.Contains(encoded, []byte(email)) {
		t.Errorf("gap event contains request content: %s", encoded)
	}
	if strings.Contains(string(encoded), s.clientToken) {
		t.Error("gap event contains the machine token")
	}

	// No model events were recorded for the call.
	stored, err := s.st.ReplayEvents(context.Background(), 0, session, "", 1000)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	for _, se := range stored {
		if se.Event.Kind == event.KindModelRequest || se.Event.Kind == event.KindModelResponse {
			t.Errorf("unexpected %s event for an unrecorded call", se.Event.Kind)
		}
	}

	// Doctor reports the missing token as a broken recording check.
	t.Setenv("PATH", "")
	var stdout, stderr bytes.Buffer
	code := cli.Execute([]string{"doctor"}, &stdout, &stderr)
	out := stdout.String()
	if code == 0 {
		t.Fatalf("doctor exit = 0, want failure\n%s\n%s", out, stderr.String())
	}
	for _, want := range []string{
		"✗ recording",
		"model calls are not recorded: missing_token",
		"restart the crucible service (`systemctl --user restart crucible.service`), and update it if the hub was updated",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, s.clientToken) {
		t.Error("doctor output contains the machine token")
	}
}
