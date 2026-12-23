package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const relayTestMachineToken = "relay-test-machine-token"

func tokenSourceFor(token string) func() (string, error) {
	return func() (string, error) { return token, nil }
}

func TestRelayAddsMachineTokenOnHubRoute(t *testing.T) {
	gotHeader := make(chan string, 1)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeader <- r.Header.Get(MachineTokenHeader)
		w.WriteHeader(http.StatusOK)
	})
	var logOut syncBuffer
	_, relaySrv, _ := newProxyRelay(t, hub.URL, "", &logOut, func(cfg *Config) {
		cfg.TokenSource = tokenSourceFor(relayTestMachineToken)
	})

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		relaySrv.URL+"/anthropic/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	// A client-supplied header must not win over the configured token source.
	req.Header.Set(MachineTokenHeader, "client-supplied-value")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through relay: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	select {
	case got := <-gotHeader:
		if got != relayTestMachineToken {
			t.Errorf("hub %s = %q, want the configured machine token", MachineTokenHeader, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not receive the request")
	}
	if strings.Contains(logOut.String(), relayTestMachineToken) {
		t.Error("relay log contains the machine token")
	}
}

func TestRelayDoesNotSendMachineTokenDirect(t *testing.T) {
	var hubHits atomic.Int32
	hub := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hubHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	directHeader := make(chan string, 1)
	direct := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		directHeader <- r.Header.Get(MachineTokenHeader)
		w.WriteHeader(http.StatusOK)
	})
	s, relaySrv, _ := newProxyRelay(t, hub.URL, direct.URL, io.Discard, func(cfg *Config) {
		cfg.TokenSource = tokenSourceFor(relayTestMachineToken)
	})
	s.noteProbe(false)
	s.noteProbe(false)
	if s.Route() != RouteDirect {
		t.Fatalf("route = %v, want direct", s.Route())
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		relaySrv.URL+"/anthropic/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set(MachineTokenHeader, relayTestMachineToken)
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through relay: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	select {
	case got := <-directHeader:
		if got != "" {
			t.Errorf("direct upstream received %s = %q, want it absent", MachineTokenHeader, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("direct upstream did not receive the request")
	}
	if hubHits.Load() != 0 {
		t.Errorf("hub was hit %d times on the direct route", hubHits.Load())
	}
}

func TestRelayFallbackStripsMachineToken(t *testing.T) {
	directHeader := make(chan string, 1)
	direct := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		directHeader <- r.Header.Get(MachineTokenHeader)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	_, relaySrv, _ := newProxyRelay(t, closedURL(t), direct.URL, io.Discard, func(cfg *Config) {
		cfg.TokenSource = tokenSourceFor(relayTestMachineToken)
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		relaySrv.URL+"/anthropic/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through relay: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fallback status = %d, want 200", resp.StatusCode)
	}
	select {
	case got := <-directHeader:
		if got != "" {
			t.Errorf("direct fallback received %s = %q, want it stripped", MachineTokenHeader, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("direct fallback did not receive the request")
	}
}

func TestRelayMITMHubAddsMachineToken(t *testing.T) {
	gotHeader := make(chan string, 1)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeader <- r.Header.Get(MachineTokenHeader)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	_, relaySrv, ca := newProxyRelay(t, hub.URL, "", io.Discard, func(cfg *Config) {
		cfg.TokenSource = tokenSourceFor(relayTestMachineToken)
	})
	tlsConn, br, _ := openMITM(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca, []string{"http/1.1"})
	if _, err := io.WriteString(tlsConn, "POST /v1/messages HTTP/1.1\r\nHost: api.anthropic.com\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"); err != nil {
		t.Fatalf("write MITM request: %v", err)
	}
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		t.Fatalf("MITM response status = %q, %v; want 200", statusLine, err)
	}
	for {
		line, readErr := br.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read MITM headers: %v", readErr)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	select {
	case got := <-gotHeader:
		if got != relayTestMachineToken {
			t.Errorf("MITM hub %s = %q, want the configured machine token", MachineTokenHeader, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not receive the MITM request")
	}
}

func TestRelayOmitsMachineTokenWhenSourceFails(t *testing.T) {
	gotHeader := make(chan string, 1)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeader <- r.Header.Get(MachineTokenHeader)
		w.WriteHeader(http.StatusOK)
	})
	_, relaySrv, _ := newProxyRelay(t, hub.URL, "", io.Discard, func(cfg *Config) {
		cfg.TokenSource = func() (string, error) { return "", errors.New("no token configured") }
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		relaySrv.URL+"/anthropic/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through relay: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	select {
	case got := <-gotHeader:
		if got != "" {
			t.Errorf("hub received %s = %q after a token source error", MachineTokenHeader, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not receive the request")
	}
}

func TestProxyRefusesResolvedLoopbackName(t *testing.T) {
	addrs, err := net.DefaultResolver.LookupIPAddr(context.Background(), "localhost.localdomain")
	if err != nil || len(addrs) == 0 {
		t.Skip("localhost.localdomain does not resolve in this environment")
	}
	loopback := false
	for _, addr := range addrs {
		if addr.IP != nil && addr.IP.IsLoopback() {
			loopback = true
		}
	}
	if !loopback {
		t.Skip("localhost.localdomain does not resolve to loopback in this environment")
	}
	_, relaySrv, _ := newProxyRelay(t, "http://127.0.0.1:1", "", io.Discard, nil)
	_, code, _ := dialConnect(t, strings.TrimPrefix(relaySrv.URL, "http://"), "localhost.localdomain:8803")
	if code != http.StatusForbidden {
		t.Errorf("CONNECT localhost.localdomain:8803 status = %d, want 403", code)
	}
}

func TestRelayDefaultCADirHonoursRelativeXDG(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "relative-config")
	got, err := DefaultCADir()
	if err != nil {
		t.Fatalf("DefaultCADir: %v", err)
	}
	want := "relative-config/crucible/ca"
	if got != want {
		t.Errorf("DefaultCADir = %q, want %q", got, want)
	}
}
