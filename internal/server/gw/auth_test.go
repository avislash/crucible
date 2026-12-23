package gw

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/store"
)

const testModelReply = `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`

func newTestGatewayWithConfig(t *testing.T, upstreamURL string, cfg Config) *httptest.Server {
	t.Helper()
	u, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("parse upstream URL %q: %v", upstreamURL, err)
	}
	s := New(cfg)
	s.upstream = u
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv
}

func postModelCall(t *testing.T, client *http.Client, baseURL, token string) (int, string) {
	t.Helper()
	body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":false}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		baseURL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(MachineTokenHeader, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, string(data)
}

func newTestModelToken(t *testing.T) string {
	t.Helper()
	token, _, err := store.NewMachineToken()
	if err != nil {
		t.Fatalf("NewMachineToken: %v", err)
	}
	return token
}

func TestGatewayRecordsWithValidTokenAndStripsHeader(t *testing.T) {
	token := newTestModelToken(t)
	lookup := newTestTokenLookup()
	lookup.addToken(token, store.Machine{ID: 7, Name: "work", Machine: "workstation"})
	sink := newCaptureSink()
	upstreamHeader := make(chan string, 1)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamHeader <- r.Header.Get(MachineTokenHeader)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, testModelReply)
	})
	logOut := &syncBuffer{}
	gwSrv := newTestGatewayWithConfig(t, up.URL, Config{Log: logOut, Sink: sink, Tokens: lookup})

	status, body := postModelCall(t, testClientNoToken(), gwSrv.URL, token)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", status, body)
	}
	evs := sink.wait(t, 2, 3*time.Second)
	for _, ev := range evs {
		if ev.Machine != "workstation" {
			t.Errorf("%s event machine = %q, want workstation (the authenticated machine)", ev.Kind, ev.Machine)
		}
	}
	if got := <-upstreamHeader; got != "" {
		t.Errorf("upstream received %s = %q, want it stripped", MachineTokenHeader, got)
	}
	if strings.Contains(logOut.String(), token) {
		t.Error("gateway log contains the machine token")
	}
}

func TestGatewayForwardsWithoutRecordingForBadTokens(t *testing.T) {
	revokedToken := newTestModelToken(t)
	internalToken := newTestModelToken(t)
	unknownToken := newTestModelToken(t)

	revokedAt := time.Now()
	lookup := newTestTokenLookup()
	lookup.addToken(revokedToken, store.Machine{ID: 8, Name: "old", Machine: "old-host", RevokedAt: &revokedAt})
	lookup.addToken(internalToken, store.Machine{ID: 9, Name: "gateway", Machine: "hub", Internal: true})

	cases := []struct {
		name      string
		token     string
		wantCause string
	}{
		{name: "missing", token: "", wantCause: RecordingCauseMissingToken},
		{name: "unknown", token: unknownToken, wantCause: RecordingCauseInvalidToken},
		{name: "revoked", token: revokedToken, wantCause: RecordingCauseRevoked},
		{name: "internal", token: internalToken, wantCause: RecordingCauseInternalToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstreamHeader := make(chan string, 1)
			upstreamHit := make(chan struct{}, 1)
			up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				upstreamHeader <- r.Header.Get(MachineTokenHeader)
				upstreamHit <- struct{}{}
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, testModelReply)
			})
			var logOut syncBuffer
			sink := newCaptureSink()
			gwSrv := newTestGatewayWithTweak(t, up.URL, Config{Log: &logOut, Sink: sink, Tokens: lookup}, func(s *Server) {
				s.gap.coalesce = 20 * time.Millisecond
			})

			status, body := postModelCall(t, testClientNoToken(), gwSrv.URL, tc.token)
			if status != http.StatusOK || body != testModelReply {
				t.Fatalf("forwarded response = %d %q, want 200 with the upstream body", status, body)
			}
			select {
			case <-upstreamHit:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream did not receive the forwarded call")
			}
			if got := <-upstreamHeader; got != "" {
				t.Errorf("upstream received %s = %q, want it stripped", MachineTokenHeader, got)
			}
			evs := sink.wait(t, 1, 3*time.Second)
			if len(evs) != 1 || evs[0].Kind != event.KindGap {
				t.Fatalf("events for %s token = %+v, want one gap event", tc.name, evs)
			}
			if got, _ := evs[0].Data["reason"].(string); got != gapReasonUnrecorded {
				t.Errorf("gap reason = %v, want %s", evs[0].Data["reason"], gapReasonUnrecorded)
			}
			if got, _ := evs[0].Data["cause"].(string); got != tc.wantCause {
				t.Errorf("gap cause = %v, want %s", evs[0].Data["cause"], tc.wantCause)
			}
			logText := logOut.String()
			if strings.Contains(logText, "recording skipped") {
				t.Errorf("log still contains a per-call skipped line: %q", logText)
			}
			if tc.token != "" && strings.Contains(logText, tc.token) {
				t.Errorf("log contains the presented machine token: %q", logText)
			}
		})
	}
}

func TestGatewayTokenLookupOnEveryCall(t *testing.T) {
	token := newTestModelToken(t)
	lookup := newTestTokenLookup()
	lookup.addToken(token, store.Machine{ID: 10, Name: "work", Machine: "workstation"})
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, testModelReply)
	})
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	gwSrv := newTestGatewayWithConfig(t, up.URL, Config{
		Log:    io.Discard,
		Sink:   sink,
		Tokens: lookup,
		Now:    func() time.Time { return now },
	})
	client := testClientNoToken()
	wantEvents := 0
	calls := 0
	call := func() {
		t.Helper()
		status, body := postModelCall(t, client, gwSrv.URL, token)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %q", status, body)
		}
		wantEvents += 2
		calls++
		sink.wait(t, wantEvents, 3*time.Second)
		if got := lookup.callCount(); got != calls {
			t.Errorf("lookup calls after %d requests = %d, want %d (no cache)", calls, got, calls)
		}
	}

	call()
	call()
	now = now.Add(59 * time.Second)
	call()
	now = now.Add(2 * time.Second)
	call()
}

func TestGatewayRevocationTakesEffectOnNextCall(t *testing.T) {
	token := newTestModelToken(t)
	lookup := newTestTokenLookup()
	lookup.addToken(token, store.Machine{ID: 12, Name: "work", Machine: "workstation"})
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, testModelReply)
	})
	gwSrv := newTestGatewayWithTweak(t, up.URL, Config{
		Log:    io.Discard,
		Sink:   sink,
		Tokens: lookup,
	}, func(s *Server) {
		s.gap.coalesce = 20 * time.Millisecond
	})
	client := testClientNoToken()

	// First call with the valid token is recorded.
	if status, body := postModelCall(t, client, gwSrv.URL, token); status != http.StatusOK {
		t.Fatalf("first call status = %d, want 200; body = %q", status, body)
	}
	evs := sink.wait(t, 2, 3*time.Second)
	for _, ev := range evs {
		if ev.Kind == event.KindGap {
			t.Fatalf("first call emitted a gap: %+v", ev)
		}
	}

	// Revoke directly in the store; the very next call must not be recorded.
	lookup.revokeToken(token)
	if status, body := postModelCall(t, client, gwSrv.URL, token); status != http.StatusOK {
		t.Fatalf("call after revoke status = %d, want 200; body = %q", status, body)
	}
	evs = sink.wait(t, 3, 3*time.Second)
	var gap *event.Event
	for i := range evs {
		if evs[i].Kind == event.KindGap {
			gap = &evs[i]
		}
	}
	if gap == nil {
		t.Fatalf("events after revoke = %+v, want an unrecorded gap", evs)
	}
	if got, _ := gap.Data["reason"].(string); got != gapReasonUnrecorded {
		t.Errorf("gap reason = %v, want %s", gap.Data["reason"], gapReasonUnrecorded)
	}
	if got, _ := gap.Data["cause"].(string); got != RecordingCauseRevoked {
		t.Errorf("gap cause = %v, want %s", gap.Data["cause"], RecordingCauseRevoked)
	}
}

func TestGatewayRemovedMachineTokenIsInvalid(t *testing.T) {
	token := newTestModelToken(t)
	lookup := newTestTokenLookup()
	lookup.addToken(token, store.Machine{ID: 13, Name: "work", Machine: "workstation"})
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, testModelReply)
	})
	gwSrv := newTestGatewayWithTweak(t, up.URL, Config{
		Log:    io.Discard,
		Sink:   sink,
		Tokens: lookup,
	}, func(s *Server) {
		s.gap.coalesce = 20 * time.Millisecond
	})

	lookup.revokeToken(token)
	lookup.removeToken(token)
	if status, body := postModelCall(t, testClientNoToken(), gwSrv.URL, token); status != http.StatusOK {
		t.Fatalf("call after removal status = %d, want 200; body = %q", status, body)
	}
	evs := sink.wait(t, 1, 3*time.Second)
	if len(evs) != 1 || evs[0].Kind != event.KindGap {
		t.Fatalf("events after removal = %+v, want one gap event", evs)
	}
	if got, _ := evs[0].Data["cause"].(string); got != RecordingCauseInvalidToken {
		t.Errorf("gap cause = %v, want %s", evs[0].Data["cause"], RecordingCauseInvalidToken)
	}
}

func TestGatewayDoesNotRecordInternalMachineEvent(t *testing.T) {
	// Recording requires a non-internal token; verify the emitted event shape
	// from a valid token still validates.
	token := newTestModelToken(t)
	lookup := newTestTokenLookup()
	lookup.addToken(token, store.Machine{ID: 11, Name: "work", Machine: "workstation"})
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, testModelReply)
	})
	gwSrv := newTestGatewayWithConfig(t, up.URL, Config{Log: io.Discard, Sink: sink, Tokens: lookup})
	if status, body := postModelCall(t, testClientNoToken(), gwSrv.URL, token); status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", status, body)
	}
	evs := sink.wait(t, 2, 3*time.Second)
	for _, ev := range evs {
		if ev.Kind != event.KindModelRequest && ev.Kind != event.KindModelResponse {
			continue
		}
		if err := ev.Validate(); err != nil {
			t.Errorf("%s event failed validation: %v", ev.Kind, err)
		}
	}
}
