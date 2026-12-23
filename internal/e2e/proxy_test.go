//go:build e2e

package e2e

import (
	"bytes"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/relay"
)

// TestModelCallThroughProxy sends one model call through the relay's
// intercepting CONNECT proxy (TLS terminated with the crucible CA), the hub
// gateway and the fake Anthropic upstream, and checks the bytes, recorded
// events, stored call and direct non-messages path.
func TestModelCallThroughProxy(t *testing.T) {
	s := newStack(t)

	secret := randSecret(t)
	email := randEmail(t)
	body := s.modelRequestBody(t, secret, email)

	// POST /v1/messages through the MITM proxy is recorded by the hub gateway.
	got := s.sendModelRequestProxy(t, body)
	if !bytes.Equal(got, []byte(s.fixture.ResponseSSE)) {
		t.Fatalf("proxy client received %d bytes, want the exact %d upstream bytes",
			len(got), len(s.fixture.ResponseSSE))
	}

	session := "cc_" + s.fixture.RequestHeaders["x-claude-code-session-id"]
	events := s.waitForEvents(t, session, event.KindModelRequest, event.KindModelResponse)
	req := events[event.KindModelRequest]
	wantString(t, req.Data, "model", "claude-opus-5-5")
	wantString(t, req.Data, "class", "turn")
	requestID, _ := req.Data["request_id"].(string)
	if requestID == "" {
		t.Fatalf("model.request through proxy has no request_id")
	}
	resp := events[event.KindModelResponse]
	wantNumber(t, resp.Data, "status", 200)
	if incomplete, _ := resp.Data["incomplete"].(bool); incomplete {
		t.Errorf("model.response through proxy is marked incomplete: %v", resp.Data["reason"])
	}
	call := waitForModelCall(t, s, requestID)
	if call.Class != "turn" || call.Incomplete || len(call.RequestBlocks) == 0 {
		t.Errorf("stored call through proxy = class %q incomplete=%v blocks=%d", call.Class, call.Incomplete, len(call.RequestBlocks))
	}

	// Non-messages paths go directly to the upstream, not through the gateway.
	direct := s.sendProxyGet(t, "/v1/models?beta=true")
	if string(direct) != directMarker {
		t.Fatalf("GET /v1/models through proxy = %q, want the direct upstream marker", direct)
	}
}

// TestHubDownFailoverInProxyMode is the proxy-mode counterpart of
// TestHubDownFailoverAndOutbox: model calls through the CONNECT proxy fall back
// to the direct upstream while the hub is down, hook events wait in the outbox,
// and both recover when the hub returns.
func TestHubDownFailoverInProxyMode(t *testing.T) {
	s := newStack(t)

	s.gwSrv.stop(t)
	s.apiSrv.stop(t)

	waitFor(t, setupTimeout, "relay to fall back to the direct route", func() bool {
		return s.relaySrv.Route() == relay.RouteDirect
	})

	body := s.modelRequestBody(t, randSecret(t), randEmail(t))
	got := s.sendModelRequestProxy(t, body)
	if string(got) != directMarker {
		t.Fatalf("proxy fallback response was not the direct marker: %q", got)
	}

	claudeID := "e2e-proxy-" + randHex(t, 8)
	session := "cc_" + claudeID
	s.sendHook(t, map[string]any{
		"session_id":      claudeID,
		"hook_event_name": "PreToolUse",
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": "echo buffered"},
	})
	time.Sleep(300 * time.Millisecond)
	if n := s.eventCount(t, session); n != 0 {
		t.Fatalf("hub stored %d event(s) while it was down", n)
	}

	s.apiSrv.start(t)
	s.gwSrv.start(t)

	waitFor(t, setupTimeout, "relay to return to the hub route", func() bool {
		return s.relaySrv.Route() == relay.RouteHub
	})
	s.waitForEvents(t, session, event.KindToolStart)

	got = s.sendModelRequestProxy(t, body)
	if !bytes.Equal(got, []byte(s.fixture.ResponseSSE)) {
		t.Fatalf("hub response through proxy did not match the fixture bytes")
	}
}
