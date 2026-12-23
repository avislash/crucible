//go:build e2e

package e2e

import (
	"bytes"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/relay"
)

// TestHubDownFailoverAndOutbox stops the hub, checks that the relay falls back
// to its direct upstream, that hook events wait in the outbox, and that both
// recover when the hub returns.
func TestHubDownFailoverAndOutbox(t *testing.T) {
	s := newStack(t)

	// Take the hub down: the API and the gateway.
	s.gwSrv.stop(t)
	s.apiSrv.stop(t)

	waitFor(t, setupTimeout, "relay to fall back to the direct route", func() bool {
		return s.relaySrv.Route() == relay.RouteDirect
	})

	// A model call now reaches the fallback fake upstream, not the hub.
	body := s.modelRequestBody(t, randSecret(t), randEmail(t))
	got := s.sendModelRequest(t, body)
	if string(got) != directMarker {
		t.Fatalf("fallback response was not the direct marker")
	}

	// A hook event while the hub is down stays in the outbox.
	claudeID := "e2e-" + randHex(t, 8)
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

	// Bring the hub back on the same addresses.
	s.apiSrv.start(t)
	s.gwSrv.start(t)

	waitFor(t, setupTimeout, "relay to return to the hub route", func() bool {
		return s.relaySrv.Route() == relay.RouteHub
	})
	s.waitForEvents(t, session, event.KindToolStart)

	got = s.sendModelRequest(t, body)
	if !bytes.Equal(got, []byte(s.fixture.ResponseSSE)) {
		t.Fatalf("hub response did not match the fixture bytes")
	}
}
