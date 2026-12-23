package relay

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRelayRecordingPathLegacyForwardsWithToken(t *testing.T) {
	type seen struct {
		method string
		path   string
		header string
	}
	gotCh := make(chan seen, 1)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotCh <- seen{method: r.Method, path: r.URL.Path, header: r.Header.Get(MachineTokenHeader)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"recording":true,"cause":"","machine":"laptop"}`)
	})
	var logOut syncBuffer
	_, relaySrv, _ := newProxyRelay(t, hub.URL, "", &logOut, func(cfg *Config) {
		cfg.TokenSource = tokenSourceFor(relayTestMachineToken)
	})

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		relaySrv.URL+RecordingPath, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET recording through relay: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), `"recording":true`) {
		t.Errorf("body = %q, want recording true", body)
	}
	select {
	case got := <-gotCh:
		if got.method != http.MethodGet || got.path != RecordingPath {
			t.Errorf("hub got %s %s, want GET %s", got.method, got.path, RecordingPath)
		}
		if got.header != relayTestMachineToken {
			t.Errorf("hub %s = %q, want the configured machine token", MachineTokenHeader, got.header)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not receive the recording check")
	}
	if strings.Contains(logOut.String(), relayTestMachineToken) {
		t.Error("relay log contains the machine token")
	}
}

func TestRelayRecordingPathLegacyWithoutTokenSource(t *testing.T) {
	gotHeader := make(chan string, 1)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeader <- r.Header.Get(MachineTokenHeader)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"recording":false,"cause":"missing_token","machine":"unknown"}`)
	})
	_, relaySrv, _ := newProxyRelay(t, hub.URL, "", io.Discard, func(cfg *Config) {
		cfg.TokenSource = nil
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		relaySrv.URL+RecordingPath, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("GET recording through relay: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	select {
	case got := <-gotHeader:
		if got != "" {
			t.Errorf("hub received %s = %q without a token source, want empty", MachineTokenHeader, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not receive the recording check")
	}
}

func TestRelayRecordingPathMITMForwardsToHubWithToken(t *testing.T) {
	type seen struct {
		path   string
		header string
	}
	gotCh := make(chan seen, 1)
	hub := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotCh <- seen{path: r.URL.Path, header: r.Header.Get(MachineTokenHeader)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"recording":true,"cause":"","machine":"laptop"}`)
	})
	var directHits atomic.Int32
	direct := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		writeError(w, http.StatusBadGateway, "unexpected direct request")
	})
	_, relaySrv, ca := newProxyRelay(t, hub.URL, direct.URL, io.Discard, func(cfg *Config) {
		cfg.TokenSource = tokenSourceFor(relayTestMachineToken)
	})
	tlsConn, br, _ := openMITM(t, strings.TrimPrefix(relaySrv.URL, "http://"), ca, []string{"http/1.1"})
	if _, err := io.WriteString(tlsConn,
		"GET /v1/crucible/recording HTTP/1.1\r\nHost: api.anthropic.com\r\n\r\n"); err != nil {
		t.Fatalf("write MITM request: %v", err)
	}
	if err := readMITMStatus(t, br, http.StatusOK); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-gotCh:
		if got.path != RecordingPath {
			t.Errorf("hub path = %q, want %s", got.path, RecordingPath)
		}
		if got.header != relayTestMachineToken {
			t.Errorf("MITM hub %s = %q, want the configured machine token", MachineTokenHeader, got.header)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not receive the MITM recording check")
	}
	if got := directHits.Load(); got != 0 {
		t.Errorf("direct upstream received %d recording checks, want 0", got)
	}
}

func readMITMStatus(t *testing.T, br *bufio.Reader, want int) error {
	t.Helper()
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return err
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 2 || fields[1] != fmt.Sprint(want) {
		t.Fatalf("MITM response status = %q, want %d", strings.TrimSpace(statusLine), want)
	}
	for {
		line, readErr := br.ReadString('\n')
		if readErr != nil {
			return readErr
		}
		if line == "\r\n" || line == "\n" {
			return nil
		}
	}
}
