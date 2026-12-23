package gw

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/store"
)

// newTestGatewayWithTweak starts a gateway with a local fake upstream and
// lets a test adjust unexported server fields such as the gap timers.
func newTestGatewayWithTweak(t *testing.T, upstreamURL string, cfg Config, tweak func(*Server)) *httptest.Server {
	t.Helper()
	u, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("parse upstream URL %q: %v", upstreamURL, err)
	}
	s := New(cfg)
	s.upstream = u
	if tweak != nil {
		tweak(s)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv
}

type revokedMachineLookup struct {
	machine store.Machine
}

func (r revokedMachineLookup) MachineByTokenHash(context.Context, []byte) (store.Machine, error) {
	return r.machine, store.ErrMachineRevoked
}

func unrecordedModelBody(secret string) string {
	return `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"` + secret + `"}],"max_tokens":1,"system":[{"type":"text","text":"s"}],"tools":[{"name":"x"}],"stream":false}`
}

func postingGateway(t *testing.T, respBody string) *httptest.Server {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, respBody)
	})
}

func postUnrecorded(t *testing.T, gwSrv *httptest.Server, body, token, session string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(MachineTokenHeader, token)
	}
	if session != "" {
		req.Header.Set("X-Claude-Code-Session-Id", session)
	}
	resp, err := testClientNoToken().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(got) != testModelReply {
		t.Fatalf("forwarded response = %d %q, want 200 with the upstream body", resp.StatusCode, got)
	}
}

func jsonNumber(t *testing.T, data map[string]any, key string) int64 {
	t.Helper()
	switch v := data[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		return int64(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			t.Fatalf("data[%q] = %v, want a number", key, v)
		}
		return n
	default:
		t.Fatalf("data[%q] = %v (%T), want a number", key, v, v)
		return 0
	}
}

func TestGatewayUnrecordedGapEachCause(t *testing.T) {
	validToken := newTestModelToken(t)
	revokedToken := newTestModelToken(t)
	internalToken := newTestModelToken(t)

	standardLookup := newTestTokenLookup()
	standardLookup.addToken(internalToken, store.Machine{
		ID: 9, Name: "gateway", Machine: "hub", Internal: true,
	})
	revokedMachine := store.Machine{ID: 8, Name: "old", Machine: "old-host"}

	cases := []struct {
		name        string
		token       string
		lookup      TokenLookup
		wantCause   string
		wantMachine string
	}{
		{
			name:        "missing token",
			token:       "",
			lookup:      standardLookup,
			wantCause:   RecordingCauseMissingToken,
			wantMachine: "unknown",
		},
		{
			name:        "invalid token",
			token:       validToken,
			lookup:      newTestTokenLookup(),
			wantCause:   RecordingCauseInvalidToken,
			wantMachine: "unknown",
		},
		{
			name:        "revoked token",
			token:       revokedToken,
			lookup:      revokedMachineLookup{machine: revokedMachine},
			wantCause:   RecordingCauseRevoked,
			wantMachine: "old-host",
		},
		{
			name:        "internal token",
			token:       internalToken,
			lookup:      standardLookup,
			wantCause:   RecordingCauseInternalToken,
			wantMachine: "hub",
		},
		{
			name:        "lookup error",
			token:       validToken,
			lookup:      &fakeTokenLookup{err: errors.New("database down")},
			wantCause:   RecordingCauseLookupError,
			wantMachine: "unknown",
		},
	}

	const sessionID = "gap-session-1"
	const secret = "SECRET-CONTENT-NEVER-IN-EVENTS"
	body := unrecordedModelBody(secret)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := newCaptureSink()
			logOut := &syncBuffer{}
			up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, testModelReply)
			})
			gwSrv := newTestGatewayWithTweak(t, up.URL, Config{
				Log: logOut, Sink: sink, Tokens: tc.lookup,
			}, func(s *Server) {
				s.gap.coalesce = 20 * time.Millisecond
				s.gap.logInterval = 20 * time.Millisecond
			})

			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
				gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			if tc.token != "" {
				req.Header.Set(MachineTokenHeader, tc.token)
			}
			req.Header.Set("X-Claude-Code-Session-Id", sessionID)
			resp, err := testClientNoToken().Do(req)
			if err != nil {
				t.Fatalf("POST through gateway: %v", err)
			}
			gotBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(gotBody) != testModelReply {
				t.Fatalf("forwarded response = %d %q, want 200 with the upstream body", resp.StatusCode, gotBody)
			}

			evs := sink.wait(t, 1, 3*time.Second)
			if len(evs) != 1 {
				t.Fatalf("got %d events, want exactly one unrecorded gap: %+v", len(evs), evs)
			}
			ev := evs[0]
			if ev.Kind != event.KindGap {
				t.Fatalf("event kind = %q, want gap", ev.Kind)
			}
			if err := ev.Validate(); err != nil {
				t.Fatalf("gap event failed validation: %v", err)
			}
			if ev.Session != event.ClaudeSession(sessionID) {
				t.Errorf("session = %q, want cc_%s", ev.Session, sessionID)
			}
			if ev.Machine != tc.wantMachine {
				t.Errorf("machine = %q, want %q", ev.Machine, tc.wantMachine)
			}
			if got, _ := ev.Data["reason"].(string); got != gapReasonUnrecorded {
				t.Errorf("reason = %v, want %q", ev.Data["reason"], gapReasonUnrecorded)
			}
			if got, _ := ev.Data["cause"].(string); got != tc.wantCause {
				t.Errorf("cause = %v, want %q", ev.Data["cause"], tc.wantCause)
			}
			if got, _ := ev.Data["model"].(string); got != "claude-opus-5-5" {
				t.Errorf("model = %v, want claude-opus-5-5", ev.Data["model"])
			}
			if got, _ := ev.Data["class"].(string); got != "turn" {
				t.Errorf("class = %v, want turn", ev.Data["class"])
			}
			if got, _ := ev.Data["claude_session_id"].(string); got != sessionID {
				t.Errorf("claude_session_id = %v, want %q", ev.Data["claude_session_id"], sessionID)
			}
			if got := jsonNumber(t, ev.Data, "request_bytes"); got != int64(len(body)) {
				t.Errorf("request_bytes = %d, want %d", got, len(body))
			}
			if got := jsonNumber(t, ev.Data, "count"); got != 1 {
				t.Errorf("count = %d, want 1", got)
			}

			encoded, err := json.Marshal(ev)
			if err != nil {
				t.Fatalf("marshal gap event: %v", err)
			}
			if strings.Contains(string(encoded), secret) {
				t.Errorf("gap event contains request content: %s", encoded)
			}
			if tc.token != "" && strings.Contains(string(encoded), tc.token) {
				t.Errorf("gap event contains the machine token")
			}

			// The per-call "recording skipped" line is gone; the minute log has
			// counts per cause and never the token.
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				logText := logOut.String()
				if strings.Contains(logText, tc.wantCause+"=1") {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			logText := logOut.String()
			if strings.Contains(logText, "recording skipped") {
				t.Errorf("log still has a per-call recording skipped line: %q", logText)
			}
			if strings.Contains(logText, secret) {
				t.Errorf("log contains request content: %q", logText)
			}
			if tc.token != "" && strings.Contains(logText, tc.token) {
				t.Errorf("log contains the machine token: %q", logText)
			}
			if !strings.Contains(logText, "unrecorded model calls in the last minute:") ||
				!strings.Contains(logText, tc.wantCause+"=1") {
				t.Errorf("log = %q, want a per-minute unrecorded count for %s", logText, tc.wantCause)
			}
		})
	}
}

func TestGatewayUnrecordedGapRateLimitFoldsCalls(t *testing.T) {
	up := postingGateway(t, testModelReply)
	sink := newCaptureSink()
	gwSrv := newTestGatewayWithTweak(t, up.URL, Config{
		Log: io.Discard, Sink: sink, Tokens: newTestTokenLookup(),
	}, func(s *Server) {
		s.gap.coalesce = time.Second
	})

	body := unrecordedModelBody("secret")
	const calls = 50
	client := testClientNoToken()
	errs := make(chan error, calls)
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
				gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
			if err != nil {
				errs <- err
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Claude-Code-Session-Id", "flood-session")
			resp, err := client.Do(req)
			if err != nil {
				errs <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- errors.New("unexpected status")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("flood request: %v", err)
	}

	evs := sink.wait(t, 1, 3*time.Second)
	if len(evs) != 1 {
		t.Fatalf("got %d events, want one folded gap event: %+v", len(evs), evs)
	}
	ev := evs[0]
	if ev.Kind != event.KindGap {
		t.Fatalf("event kind = %q, want gap", ev.Kind)
	}
	if got, _ := ev.Data["reason"].(string); got != gapReasonUnrecorded {
		t.Errorf("reason = %v, want unrecorded", ev.Data["reason"])
	}
	if got := jsonNumber(t, ev.Data, "count"); got != calls {
		t.Errorf("count = %d, want %d", got, calls)
	}

	// No later event may sneak out for the same key inside the 60 s window.
	time.Sleep(100 * time.Millisecond)
	if got := len(sink.snapshot()); got != 1 {
		t.Errorf("got %d events after the fold, want 1", got)
	}
}

func TestGatewayValidTokenRecordsNoGap(t *testing.T) {
	token := newTestModelToken(t)
	lookup := newTestTokenLookup()
	lookup.addToken(token, store.Machine{ID: 7, Name: "work", Machine: "workstation"})
	sink := newCaptureSink()
	up := postingGateway(t, testModelReply)
	gwSrv := newTestGatewayWithTweak(t, up.URL, Config{
		Log: io.Discard, Sink: sink, Tokens: lookup,
	}, func(s *Server) {
		s.gap.coalesce = 20 * time.Millisecond
	})

	postUnrecorded(t, gwSrv, unrecordedModelBody("secret"), token, "valid-session")
	evs := sink.wait(t, 2, 3*time.Second)
	time.Sleep(80 * time.Millisecond)
	for _, ev := range sink.snapshot() {
		if ev.Kind == event.KindGap {
			t.Errorf("valid token produced a gap event: %+v", ev)
		}
	}
	if len(evs) != 2 {
		t.Errorf("got %d events, want model.request and model.response", len(evs))
	}
}

func TestGatewayRecordingEndpointAnswersAndNeverForwards(t *testing.T) {
	validToken := newTestModelToken(t)
	internalToken := newTestModelToken(t)
	lookup := newTestTokenLookup()
	lookup.addToken(validToken, store.Machine{ID: 7, Name: "work", Machine: "workstation"})
	lookup.addToken(internalToken, store.Machine{ID: 9, Name: "gateway", Machine: "hub", Internal: true})

	var upstreamHits atomic.Int32
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	cases := []struct {
		name        string
		token       string
		tokens      TokenLookup
		wantRecord  bool
		wantCause   string
		wantMachine string
	}{
		{
			name:        "valid",
			token:       validToken,
			tokens:      lookup,
			wantRecord:  true,
			wantCause:   "",
			wantMachine: "workstation",
		},
		{
			name:        "missing",
			token:       "",
			tokens:      lookup,
			wantRecord:  false,
			wantCause:   RecordingCauseMissingToken,
			wantMachine: "unknown",
		},
		{
			name:        "invalid",
			token:       validToken,
			tokens:      newTestTokenLookup(),
			wantRecord:  false,
			wantCause:   RecordingCauseInvalidToken,
			wantMachine: "unknown",
		},
		{
			name:        "revoked",
			token:       validToken,
			tokens:      revokedMachineLookup{machine: store.Machine{ID: 8, Name: "old", Machine: "old-host"}},
			wantRecord:  false,
			wantCause:   RecordingCauseRevoked,
			wantMachine: "old-host",
		},
		{
			name:        "internal",
			token:       internalToken,
			tokens:      lookup,
			wantRecord:  false,
			wantCause:   RecordingCauseInternalToken,
			wantMachine: "hub",
		},
		{
			name:        "lookup error",
			token:       validToken,
			tokens:      &fakeTokenLookup{err: errors.New("db down")},
			wantRecord:  false,
			wantCause:   RecordingCauseLookupError,
			wantMachine: "unknown",
		},
		{
			name:        "no token lookup configured",
			token:       validToken,
			tokens:      nil,
			wantRecord:  false,
			wantCause:   RecordingCauseLookupError,
			wantMachine: "unknown",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gwSrv := newTestGatewayWithTweak(t, up.URL, Config{
				Log: io.Discard, Sink: newCaptureSink(), Tokens: tc.tokens,
			}, nil)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
				gwSrv.URL+RecordingPath, nil)
			if err != nil {
				t.Fatalf("build recording request: %v", err)
			}
			if tc.token != "" {
				req.Header.Set(MachineTokenHeader, tc.token)
			}
			resp, err := testClientNoToken().Do(req)
			if err != nil {
				t.Fatalf("GET recording: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %q", resp.StatusCode, body)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			if tc.token != "" && strings.Contains(string(body), tc.token) {
				t.Error("recording reply contains the machine token")
			}
			var got recordingStatusReply
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatalf("decode recording reply: %v (%s)", err, body)
			}
			if got.Recording != tc.wantRecord || got.Cause != tc.wantCause || got.Machine != tc.wantMachine {
				t.Errorf("reply = %+v, want recording=%v cause=%q machine=%q",
					got, tc.wantRecord, tc.wantCause, tc.wantMachine)
			}
		})
	}

	// POST is refused locally too.
	gwSrv := newTestGatewayWithTweak(t, up.URL, Config{Log: io.Discard, Tokens: lookup}, nil)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gwSrv.URL+RecordingPath, nil)
	resp, err := testClientNoToken().Do(req)
	if err != nil {
		t.Fatalf("POST recording: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST recording status = %d, want 405", resp.StatusCode)
	}
	if got := upstreamHits.Load(); got != 0 {
		t.Errorf("upstream received %d recording checks, want 0", got)
	}
}

func TestGatewayRecordingEndpointRateLimitPerRemoteAddress(t *testing.T) {
	up := postingGateway(t, testModelReply)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	gwSrv := newTestGatewayWithTweak(t, up.URL, Config{
		Log:    io.Discard,
		Tokens: newTestTokenLookup(),
		Now:    func() time.Time { return now },
	}, nil)

	client := testClientNoToken()
	for i := 0; i < 10; i++ {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gwSrv.URL+RecordingPath, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, resp.StatusCode)
		}
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gwSrv.URL+RecordingPath, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("11th request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("11th request status = %d, want 429", resp.StatusCode)
	}

	now = now.Add(time.Minute)
	req, _ = http.NewRequestWithContext(context.Background(), http.MethodGet, gwSrv.URL+RecordingPath, nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("request after a minute: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request after a minute status = %d, want 200", resp.StatusCode)
	}
}
