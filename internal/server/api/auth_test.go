package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

// postEventsRaw sends a batch with exactly the given Authorization value (empty
// means no header), bypassing postEvents' default test token.
func postEventsRaw(t *testing.T, client *http.Client, baseURL string, body []byte, authorization string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/events", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build event request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read event response: %v", err)
	}
	return resp.StatusCode, string(data)
}

func TestEventsAuthorizationVariants(t *testing.T) {
	fake := newFakeStore()
	revokedToken := newTestMachineToken()
	unknownToken := newTestMachineToken()
	fake.addMachine("revoked-machine", "laptop", revokedToken, true)
	logOut := &syncBuffer{}
	srv := newTestServer(t, fake, logOut)

	cases := []struct {
		name          string
		authorization string
		want          int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"bearer with nothing", "Bearer", http.StatusUnauthorized},
		{"bearer with only a space", "Bearer ", http.StatusUnauthorized},
		{"wrong scheme", "Basic abc", http.StatusUnauthorized},
		{"pair scheme", "Pair abc", http.StatusUnauthorized},
		{"unknown token", "Bearer " + unknownToken, http.StatusUnauthorized},
		{"revoked token", "Bearer " + revokedToken, http.StatusUnauthorized},
		{"valid token", "Bearer " + testMachineToken, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := marshalBatch(t, []event.Event{testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": tc.name})})
			status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, tc.authorization)
			if status != tc.want {
				t.Fatalf("status = %d, want %d; body = %q", status, tc.want, reply)
			}
		})
	}

	// Only the valid request stored an event, and it recorded the paired
	// machine.
	if got := fake.count(); got != 1 {
		t.Errorf("store has %d events, want 1 (only the valid token)", got)
	}
	wantPaired := fake.machineID(testMachineName)
	for _, id := range fake.ids() {
		if got := fake.pairedIDOf(id); got != wantPaired {
			t.Errorf("event %s paired_machine_id = %d, want %d", id, got, wantPaired)
		}
	}
	logs := logOut.String()
	if !strings.Contains(logs, "auth failed") {
		t.Errorf("logs = %q, want auth failed lines", logs)
	}
	for _, secret := range []string{revokedToken, unknownToken} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain a presented token: %q", logs)
		}
	}
}

func TestEventsStoreFailureDuringAuthReturns503(t *testing.T) {
	fake := newFakeStore()
	logOut := &syncBuffer{}
	srv := newTestServer(t, fake, logOut)

	body := marshalBatch(t, []event.Event{testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "x"})})
	auth := "Bearer " + testMachineToken

	fake.setAuthErr(errors.New("database went away"))
	status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, auth)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body = %q", status, reply)
	}
	if reply != "unavailable" {
		t.Errorf("body = %q, want %q", reply, "unavailable")
	}
	logs := logOut.String()
	if !strings.Contains(logs, "database unavailable") {
		t.Errorf("logs = %q, want a database unavailable line", logs)
	}
	if strings.Contains(logs, testMachineToken) {
		t.Errorf("logs contain the presented token: %q", logs)
	}

	// Failures are not cached: once the store answers again, the same token
	// works without waiting for a cache expiry.
	fake.setAuthErr(nil)
	status, reply = postEventsRaw(t, srv.Client(), srv.URL, body, auth)
	if status != http.StatusOK {
		t.Fatalf("status after recovery = %d, want 200; body = %q", status, reply)
	}
	if got := fake.count(); got != 1 {
		t.Errorf("store has %d events after recovery, want 1", got)
	}
}

func TestRevokedTokenRefusedImmediatelyAfterAdminRevoke(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Key:   testAPIKey,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	body := marshalBatch(t, []event.Event{testEvent(now, event.KindPrompt, map[string]any{"prompt": "revoked"})})
	auth := "Bearer " + testMachineToken
	if status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, auth); status != http.StatusOK {
		t.Fatalf("first request status = %d, want 200; body = %q", status, reply)
	}

	status, reply := adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/machines/"+testMachineName+"/revoke", testSessionCookie(), true, "")
	if status != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204; body = %q", status, reply)
	}

	// No time advance: the very next request must see the revocation.
	if status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, auth); status != http.StatusUnauthorized {
		t.Fatalf("request after revocation status = %d, want 401; body = %q", status, reply)
	}
}

func TestRevokedTokenRefusedImmediatelyWhenRevokedInStore(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Key:   testAPIKey,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	body := marshalBatch(t, []event.Event{testEvent(now, event.KindPrompt, map[string]any{"prompt": "revoked in store"})})
	auth := "Bearer " + testMachineToken
	if status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, auth); status != http.StatusOK {
		t.Fatalf("first request status = %d, want 200; body = %q", status, reply)
	}

	// Revoke directly in the store, as the CLI does in a separate process.
	fake.revokeMachine(testMachineName)

	if status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, auth); status != http.StatusUnauthorized {
		t.Fatalf("request after store revocation status = %d, want 401; body = %q", status, reply)
	}
}

func TestRemovedMachineTokenRefused(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Key:   testAPIKey,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	body := marshalBatch(t, []event.Event{testEvent(now, event.KindPrompt, map[string]any{"prompt": "removed"})})
	auth := "Bearer " + testMachineToken
	if status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, auth); status != http.StatusOK {
		t.Fatalf("first request status = %d, want 200; body = %q", status, reply)
	}

	fake.revokeMachine(testMachineName)
	if err := fake.RemoveMachine(context.Background(), fake.machineID(testMachineName)); err != nil {
		t.Fatalf("RemoveMachine: %v", err)
	}

	if status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, auth); status != http.StatusUnauthorized {
		t.Fatalf("request after removal status = %d, want 401; body = %q", status, reply)
	}
}

func TestEventsUpdateLastSeenAtMostOnceAMinute(t *testing.T) {
	fake := newFakeStore()
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	now := start
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Key:   testAPIKey,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	auth := "Bearer " + testMachineToken
	post := func() {
		t.Helper()
		body := marshalBatch(t, []event.Event{testEvent(now, event.KindPrompt, map[string]any{"prompt": "seen"})})
		if status, reply := postEventsRaw(t, srv.Client(), srv.URL, body, auth); status != http.StatusOK {
			t.Fatalf("POST status = %d, want 200; body = %q", status, reply)
		}
	}

	post()
	first := fake.lastSeenOf(testMachineName)
	if first == nil || !first.Equal(start) {
		t.Fatalf("last_seen_at = %v, want %v", first, start)
	}

	now = start.Add(30 * time.Second)
	post()
	if got := fake.lastSeenOf(testMachineName); !got.Equal(*first) {
		t.Errorf("last_seen_at changed within a minute: %v, want %v", got, first)
	}

	now = start.Add(61 * time.Second)
	post()
	if got := fake.lastSeenOf(testMachineName); !got.Equal(now) {
		t.Errorf("last_seen_at = %v, want %v", got, now)
	}
}

func TestEventsWithDifferentMachineFieldAreStoredAndCounted(t *testing.T) {
	fake := newFakeStore()
	logOut := &syncBuffer{}
	srv := newTestServer(t, fake, logOut)

	ev := testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "from a different name"})
	ev.Machine = "other-machine"
	status, reply := postEventsRaw(t, srv.Client(), srv.URL, marshalBatch(t, []event.Event{ev}), "Bearer "+testMachineToken)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", status, reply)
	}
	if got := fake.pairedIDOf(ev.ID); got != fake.machineID(testMachineName) {
		t.Errorf("paired_machine_id = %d, want %d", got, fake.machineID(testMachineName))
	}
	stored := fake.events[ev.ID]
	if stored.Machine != testMachineHost {
		t.Errorf("stored event machine = %q, want the authenticated machine %q", stored.Machine, testMachineHost)
	}
	if stored.Machine == "other-machine" {
		t.Error("stored event kept the spoofed machine field")
	}
	logs := logOut.String()
	if !strings.Contains(logs, "differing from the paired machine") {
		t.Errorf("logs = %q, want a mismatch count line", logs)
	}
	if strings.Contains(logs, "other-machine") || strings.Contains(logs, "from a different name") {
		t.Errorf("logs contain event content: %q", logs)
	}
}

func TestEventsFromInternalMachineKeepEventMachine(t *testing.T) {
	fake := newFakeStore()
	logOut := &syncBuffer{}
	gatewayToken := newTestMachineToken()
	addFakeMachine(fake, "gateway", "hub", gatewayToken, true)
	srv := newTestServer(t, fake, logOut)

	ev := testEvent(time.Now(), event.KindModelRequest, map[string]any{
		"provider": "anthropic",
		"model":    "claude-opus-5-5",
	})
	ev.Machine = "workstation-x"
	status, reply := postEventsRaw(t, srv.Client(), srv.URL, marshalBatch(t, []event.Event{ev}), "Bearer "+gatewayToken)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", status, reply)
	}
	stored := fake.events[ev.ID]
	if stored.Machine != "workstation-x" {
		t.Errorf("stored gateway event machine = %q, want the event's own machine %q", stored.Machine, "workstation-x")
	}
	if got := fake.pairedIDOf(ev.ID); got != fake.machineID("gateway") {
		t.Errorf("paired_machine_id = %d, want %d", got, fake.machineID("gateway"))
	}
	if strings.Contains(logOut.String(), "differing from the paired machine") {
		t.Errorf("logs = %q, want no mismatch line for an internal poster", logOut.String())
	}
}
