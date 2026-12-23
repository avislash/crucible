//go:build e2e

package e2e

import (
	"strings"
	"testing"

	"github.com/avislash/crucible/internal/event"
)

// TestNoSecretsInComponentLogs runs the main flows with every component's log
// going to one shared sink, then checks that no credential, cookie, password
// or planted secret appears in it. Failure messages name the kind of secret,
// never its value.
func TestNoSecretsInComponentLogs(t *testing.T) {
	s := newStack(t)

	secret := randSecret(t)
	email := randEmail(t)
	_ = s.sendModelRequest(t, s.modelRequestBody(t, secret, email))

	modelSession := "cc_" + s.fixture.RequestHeaders["x-claude-code-session-id"]
	s.waitForEvents(t, modelSession, event.KindModelRequest, event.KindModelResponse)

	claudeID := "e2e-" + randHex(t, 8)
	s.sendHook(t, map[string]any{
		"session_id":      claudeID,
		"hook_event_name": "SessionStart",
	})
	s.waitForEvents(t, "cc_"+claudeID, event.KindSessionStart)

	logs := s.logs.String()
	secrets := []struct {
		name  string
		value string
	}{
		{"the paired machine token", s.clientToken},
		{"the gateway machine token", s.gwToken},
		{"the admin password", s.adminPassword},
		{"the session cookie", s.cookie.Value},
		{"the pairing poll secret", s.pairSecret},
		{"the planted Anthropic secret", secret},
		{"the planted email address", email},
	}
	for _, entry := range secrets {
		if entry.value == "" {
			continue
		}
		if strings.Contains(logs, entry.value) {
			t.Errorf("component logs contain %s", entry.name)
		}
	}
}
