package gw

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

func TestContextWindowForTokensBoundaries(t *testing.T) {
	cases := []struct {
		name       string
		model      string
		beta       string
		tokens     int64
		wantWindow int
		wantOK     bool
	}{
		{name: "below default", model: "claude-opus-5-5", tokens: 0, wantWindow: 200000, wantOK: true},
		{name: "at default", model: "claude-opus-5-5", tokens: 200000, wantWindow: 200000, wantOK: true},
		{name: "just above default", model: "claude-opus-5-5", tokens: 200001, wantWindow: 1000000, wantOK: true},
		{name: "live opus example", model: "claude-opus-5-5", tokens: 780076, wantWindow: 1000000, wantOK: true},
		{name: "live mythos example", model: "claude-mythos-5-2", tokens: 246301, wantWindow: 1000000, wantOK: true},
		{name: "at 1M", model: "claude-opus-5-5", tokens: 1000000, wantWindow: 1000000, wantOK: true},
		{name: "above 1M omitted", model: "claude-opus-5-5", tokens: 1000001, wantWindow: 0, wantOK: false},
		{name: "beta opt-in small use", model: "claude-opus-5-5", beta: "context-1m-2025-08-07", tokens: 100, wantWindow: 1000000, wantOK: true},
		{name: "beta opt-in over 1M omitted", model: "claude-opus-5-5", beta: "context-1m-2025-08-07", tokens: 1000001, wantWindow: 0, wantOK: false},
		{name: "non-Claude omitted", model: "gpt-4o", tokens: 300000, wantWindow: 0, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := contextWindowForTokens(tc.model, tc.beta, tc.tokens)
			if got != tc.wantWindow || ok != tc.wantOK {
				t.Errorf("contextWindowForTokens(%q, %q, %d) = (%d, %v), want (%d, %v)",
					tc.model, tc.beta, tc.tokens, got, ok, tc.wantWindow, tc.wantOK)
			}
		})
	}
}

func TestModelFamilyMythos(t *testing.T) {
	if got := modelFamily("claude-mythos-5-2"); got != "mythos" {
		t.Errorf("modelFamily(claude-mythos-5-2) = %q, want mythos", got)
	}
	if got := modelFamily("claude-mythos-5-2[1m]"); got != "mythos" {
		t.Errorf("modelFamily(claude-mythos-5-2[1m]) = %q, want mythos", got)
	}
}

func TestResponseContextWindowLiveModelExamples(t *testing.T) {
	cases := []struct {
		model      string
		context    int64
		wantFamily string
	}{
		{model: "claude-opus-5-5", context: 780076, wantFamily: "opus"},
		{model: "claude-mythos-5-2", context: 246301, wantFamily: "mythos"},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			sink := newCaptureSink()
			up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w,
					"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":%q,\"usage\":{\"input_tokens\":%d,\"output_tokens\":1}}}\n\n"+
						"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
					tc.model, tc.context)
			})
			gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"max_tokens":10,"stream":true}`, tc.model)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
				gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := testClient().Do(req)
			if err != nil {
				t.Fatalf("POST through gateway: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			evs := sink.wait(t, 2, 3*time.Second)
			reqEv := eventOfKind(t, evs, event.KindModelRequest)
			respEv := eventOfKind(t, evs, event.KindModelResponse)
			if got := eventNumber(t, reqEv.Data, "context_window"); got != defaultClaudeContextWindow {
				t.Errorf("model.request context_window = %d, want %d", got, defaultClaudeContextWindow)
			}
			if got := eventNumber(t, respEv.Data, "context_window"); got != context1MWindow {
				t.Errorf("model.response context_window = %d, want %d", got, context1MWindow)
			}
			for _, ev := range []event.Event{reqEv, respEv} {
				if got := ev.Data["model_family"]; got != tc.wantFamily {
					t.Errorf("%s model_family = %v, want %q", ev.Kind, got, tc.wantFamily)
				}
			}
		})
	}
}

func TestResponseContextWindowOmittedAboveOneMillion(t *testing.T) {
	sink := newCaptureSink()
	const model = "claude-opus-5-5"
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\""+model+"\",\"usage\":{\"input_tokens\":1000001,\"output_tokens\":1}}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"max_tokens":10,"stream":true}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	evs := sink.wait(t, 2, 3*time.Second)
	respEv := eventOfKind(t, evs, event.KindModelResponse)
	if _, ok := respEv.Data["context_window"]; ok {
		t.Errorf("model.response has context_window for usage over 1M: %+v", respEv.Data)
	}
}
