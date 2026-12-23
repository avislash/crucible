package gw

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

func TestContextWindowAndFamilyTable(t *testing.T) {
	cases := []struct {
		name       string
		model      string
		beta       string
		wantWindow int
		wantOK     bool
		wantFamily string
	}{
		{
			name:       "claude default",
			model:      "claude-opus-5-5",
			wantWindow: defaultClaudeContextWindow,
			wantOK:     true,
			wantFamily: "opus",
		},
		{
			name:       "sonnet beta opt-in",
			model:      "claude-sonnet-4-5",
			beta:       "claude-code-20250219,context-1m-2025-08-07,interleaved-thinking",
			wantWindow: context1MWindow,
			wantOK:     true,
			wantFamily: "sonnet",
		},
		{
			name:       "model suffix opt-in",
			model:      "claude-sonnet-4-5[1m]",
			wantWindow: context1MWindow,
			wantOK:     true,
			wantFamily: "sonnet",
		},
		{
			name:       "haiku default without opt-in beta",
			model:      "claude-haiku-4-5",
			beta:       "extended-cache-ttl-2025-04-11,thinking-token-count-2026-05-13",
			wantWindow: defaultClaudeContextWindow,
			wantOK:     true,
			wantFamily: "haiku",
		},
		{
			name:       "fable family",
			model:      "claude-fable-5-2",
			wantWindow: defaultClaudeContextWindow,
			wantOK:     true,
			wantFamily: "fable",
		},
		{
			name:   "unknown model omitted",
			model:  "gpt-4o",
			wantOK: false,
		},
		{
			name:   "short unknown model omitted",
			model:  "m",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotWindow, gotOK := contextWindow(tc.model, tc.beta)
			if gotOK != tc.wantOK || gotWindow != tc.wantWindow {
				t.Errorf("contextWindow(%q, %q) = (%d, %v), want (%d, %v)",
					tc.model, tc.beta, gotWindow, gotOK, tc.wantWindow, tc.wantOK)
			}
			if gotFamily := modelFamily(tc.model); gotFamily != tc.wantFamily {
				t.Errorf("modelFamily(%q) = %q, want %q", tc.model, gotFamily, tc.wantFamily)
			}
		})
	}
}

func TestFixtureModelMetadataContract(t *testing.T) {
	fx := loadFixture(t, "02-post-v1_messages.json")
	sink := newCaptureSink()
	up := serveFixture(t, fx)
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	sendFixtureRequest(t, gwSrv, fx)
	evs := sink.wait(t, 3, 3*time.Second)
	reqEv := eventOfKind(t, evs, event.KindModelRequest)
	respEv := eventOfKind(t, evs, event.KindModelResponse)

	// The list of keys the web UI reads lives in modelEventContractKeys; every
	// one must be present across the model events for a real fixture.
	seen := map[string]bool{}
	for _, ev := range []event.Event{reqEv, respEv} {
		for key := range ev.Data {
			seen[key] = true
		}
	}
	for _, key := range modelEventContractKeys {
		if !seen[key] {
			t.Errorf("model events are missing UI contract key %q; data=%+v", key, seen)
		}
	}

	for name, data := range map[string]map[string]any{
		"request":  reqEv.Data,
		"response": respEv.Data,
	} {
		if got := data["provider"]; got != "anthropic" {
			t.Errorf("%s provider = %v, want anthropic", name, got)
		}
		if got := data["model"]; got != "claude-opus-5-5" {
			t.Errorf("%s model = %v, want claude-opus-5-5", name, got)
		}
		if got := data["model_family"]; got != "opus" {
			t.Errorf("%s model_family = %v, want opus", name, got)
		}
		if got := data["class"]; got != "turn" {
			t.Errorf("%s class = %v, want turn", name, got)
		}
		if got := eventNumber(t, data, "context_window"); got != defaultClaudeContextWindow {
			t.Errorf("%s context_window = %d, want %d", name, got, defaultClaudeContextWindow)
		}
	}
	if got := eventNumber(t, respEv.Data, "context_tokens"); got != 35197 {
		t.Errorf("context_tokens = %d, want 35197", got)
	}
	if _, ok := respEv.Data["ttft_ms"]; !ok {
		t.Error("ttft_ms is missing from the response event")
	}
	if _, ok := respEv.Data["tokens_per_s"]; !ok {
		t.Error("tokens_per_s is missing from the response event")
	}
}

func TestOneMillionContextOptInFromFixtureHeader(t *testing.T) {
	fx := loadFixture(t, "02-post-v1_messages.json")
	sink := newCaptureSink()
	up := serveFixture(t, fx)
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	// Add the context-1m beta flag to the fixture's header and send the same
	// request body. Both model events must report the 1M window.
	fx.RequestHeaders["anthropic-beta"] += ",context-1m-2025-08-07"
	sendFixtureRequest(t, gwSrv, fx)
	evs := sink.wait(t, 3, 3*time.Second)
	for _, kind := range []event.Kind{event.KindModelRequest, event.KindModelResponse} {
		ev := eventOfKind(t, evs, kind)
		if got := eventNumber(t, ev.Data, "context_window"); got != context1MWindow {
			t.Errorf("%s context_window = %d, want %d", kind, got, context1MWindow)
		}
	}
}

func TestOneMillionContextOptInFromModelSuffix(t *testing.T) {
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":2,\"output_tokens\":1}}}\n\n"+
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n"+
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"claude-sonnet-4-5[1m]","messages":[{"role":"user","content":"hi"}],"max_tokens":10,"stream":true}`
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
	for _, kind := range []event.Kind{event.KindModelRequest, event.KindModelResponse} {
		ev := eventOfKind(t, evs, kind)
		if got := eventNumber(t, ev.Data, "context_window"); got != context1MWindow {
			t.Errorf("%s context_window = %d, want %d", kind, got, context1MWindow)
		}
		if got := ev.Data["model_family"]; got != "sonnet" {
			t.Errorf("%s model_family = %v, want sonnet", kind, got)
		}
	}
}

func TestUnknownModelOmitsWindowAndFamily(t *testing.T) {
	sink := newCaptureSink()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	gwSrv := newRecordingGateway(t, up.URL, sink, io.Discard)

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"max_tokens":10,"stream":true}`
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
	for _, ev := range evs {
		if ev.Kind != event.KindModelRequest && ev.Kind != event.KindModelResponse {
			continue
		}
		if _, ok := ev.Data["context_window"]; ok {
			t.Errorf("%s has context_window for an unknown model: %+v", ev.Kind, ev.Data)
		}
		if _, ok := ev.Data["model_family"]; ok {
			t.Errorf("%s has model_family for an unknown model: %+v", ev.Kind, ev.Data)
		}
		if got := ev.Data["provider"]; got != "anthropic" {
			t.Errorf("%s provider = %v, want anthropic", ev.Kind, got)
		}
	}
}
