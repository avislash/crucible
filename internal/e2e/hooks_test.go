//go:build e2e

package e2e

import (
	"testing"

	"github.com/avislash/crucible/internal/event"
)

// TestHookEventsReachHubAndStream feeds hook frames through the local
// service's events socket and checks that they reach the hub's events table
// with the paired machine recorded, and that a signed-in live stream sees
// them.
func TestHookEventsReachHubAndStream(t *testing.T) {
	s := newStack(t)

	claudeID := "e2e-" + randHex(t, 8)
	session := "cc_" + claudeID

	s.sendHook(t, map[string]any{
		"session_id":      claudeID,
		"hook_event_name": "SessionStart",
		"cwd":             "/tmp",
	})
	s.sendHook(t, map[string]any{
		"session_id":      claudeID,
		"hook_event_name": "PreToolUse",
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": "echo hi"},
	})

	events := s.waitForEvents(t, session, event.KindSessionStart, event.KindToolStart)

	start := events[event.KindSessionStart]
	if start.Harness != "claude-code" || start.Source != "claude" {
		t.Errorf("session.start harness/source = %q/%q, want claude-code/claude", start.Harness, start.Source)
	}
	tool := events[event.KindToolStart]
	if got := tool.Data["tool"]; got != "Bash" {
		t.Errorf("tool.start data.tool = %v, want Bash", got)
	}
	if got := tool.Target; got != "Bash" {
		t.Errorf("tool.start target = %q, want Bash", got)
	}

	if got := s.pairedMachineID(t, session); got != s.machineID {
		t.Errorf("paired_machine_id = %d, want %d", got, s.machineID)
	}

	conn := s.openStream(t, session)
	seen := readStreamUntil(t, conn, event.KindSessionStart, event.KindToolStart)
	if got := seen[event.KindToolStart].Data["tool"]; got != "Bash" {
		t.Errorf("streamed tool.start data.tool = %v, want Bash", got)
	}
}
