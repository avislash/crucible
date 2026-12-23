package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

// testSessionCookie is the cookie for the fake store's seeded session.
func testSessionCookie() *http.Cookie {
	return &http.Cookie{Name: sessionCookieName, Value: testSessionToken} //nolint:gosec // request cookie in a test; no browser attributes.
}

// adminRequest sends an admin request, optionally with the session cookie and
// the CSRF header.
func adminRequest(t *testing.T, client *http.Client, method, url string, cookie *http.Cookie, csrf bool, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, reader)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, url, err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if csrf {
		req.Header.Set(csrfHeader, csrfValue)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, data
}

// addFakePending creates a pending pair request in the fake store.
func addFakePending(t *testing.T, fake *fakeStore, name, machine string, createdAt time.Time) (id, code, secret string) {
	t.Helper()
	var err error
	id, err = store.NewPairRequestID()
	if err != nil {
		t.Fatalf("NewPairRequestID: %v", err)
	}
	code, err = store.NewPairCode()
	if err != nil {
		t.Fatalf("NewPairCode: %v", err)
	}
	secret, secretHash, err := store.NewPairSecret()
	if err != nil {
		t.Fatalf("NewPairSecret: %v", err)
	}
	if err := fake.CreatePairRequest(context.Background(), store.NewPairRequest{
		ID:         id,
		Code:       code,
		Name:       name,
		Machine:    machine,
		SecretHash: secretHash,
		CreatedAt:  createdAt,
		ExpiresAt:  createdAt.Add(store.PairRequestTTL),
	}); err != nil {
		t.Fatalf("CreatePairRequest: %v", err)
	}
	return id, code, secret
}

// addFakeMachine registers a machine directly in the fake store.
func addFakeMachine(fake *fakeStore, name, machine, token string, internal bool) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	m := fake.addMachineLocked(name, machine, token, false)
	m.Internal = internal
}

func TestAdminRequiresSessionAndCSRF(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	// No session: 401, even without the CSRF header.
	status, _ := adminRequest(t, srv.Client(), http.MethodGet, srv.URL+"/v1/admin/machines", nil, false, "")
	if status != http.StatusUnauthorized {
		t.Errorf("admin without a session = %d, want 401", status)
	}

	// Session but no CSRF header: 403.
	status, _ = adminRequest(t, srv.Client(), http.MethodGet, srv.URL+"/v1/admin/machines", testSessionCookie(), false, "")
	if status != http.StatusForbidden {
		t.Errorf("admin without CSRF = %d, want 403", status)
	}

	// Both: 200.
	status, body := adminRequest(t, srv.Client(), http.MethodGet, srv.URL+"/v1/admin/machines", testSessionCookie(), true, "")
	if status != http.StatusOK {
		t.Errorf("admin with session and CSRF = %d, want 200; body = %q", status, body)
	}

	// Logout requires CSRF too.
	status, _ = adminRequest(t, srv.Client(), http.MethodPost, srv.URL+"/v1/auth/logout", testSessionCookie(), false, "")
	if status != http.StatusForbidden {
		t.Errorf("logout without CSRF = %d, want 403", status)
	}
}

func TestAdminPairRequestsList(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	addFakePending(t, fake, "second", "desktop", now.Add(time.Minute))
	firstID, firstCode, _ := addFakePending(t, fake, "first", "laptop", now)

	status, body := adminRequest(t, srv.Client(), http.MethodGet, srv.URL+"/v1/admin/pair-requests", testSessionCookie(), true, "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body = %q", status, body)
	}
	var rows []adminPairRequest
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("decode list %q: %v", body, err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0].ID != firstID || rows[0].Code != firstCode || rows[0].Name != "first" || rows[0].Machine != "laptop" {
		t.Errorf("first row = %+v, want the oldest request", rows[0])
	}
	if rows[0].CreatedAt != formatTimeRFC3339(now) {
		t.Errorf("created_at = %q, want %q", rows[0].CreatedAt, formatTimeRFC3339(now))
	}
	if rows[1].Name != "second" {
		t.Errorf("second row = %+v, want the newer request", rows[1])
	}
}

func TestAdminApproveDenyAndNameTaken(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	now := time.Now()
	_, code, _ := addFakePending(t, fake, "laptop", "laptop", now)

	// Approve with a new display name.
	status, body := adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/"+code+"/approve", testSessionCookie(), true, `{"name":"work-laptop"}`)
	if status != http.StatusNoContent {
		t.Fatalf("approve status = %d, want 204; body = %q", status, body)
	}
	pending, err := fake.ListPendingPairRequests(context.Background(), now)
	if err != nil {
		t.Fatalf("ListPendingPairRequests: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("pending after approve = %d, want 0", len(pending))
	}

	// Unknown code: 404.
	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/ZZZ-ZZZ/approve", testSessionCookie(), true, "")
	if status != http.StatusNotFound {
		t.Errorf("approve unknown = %d, want 404", status)
	}

	// A name already used by an active machine: 409 name_taken.
	addFakeMachine(fake, "laptop", "laptop", newTestMachineToken(), false)
	_, takenCode, _ := addFakePending(t, fake, "laptop", "other", now)
	status, body = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/"+takenCode+"/approve", testSessionCookie(), true, "")
	if status != http.StatusConflict {
		t.Fatalf("name_taken status = %d, want 409; body = %q", status, body)
	}
	if strings.TrimSpace(string(body)) != `{"error":"name_taken"}` {
		t.Errorf("name_taken body = %q, want {\"error\":\"name_taken\"}", body)
	}

	// Deny a pending request.
	denyID, denyCode, denySecret := addFakePending(t, fake, "phone", "phone", now)
	status, body = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/"+denyCode+"/deny", testSessionCookie(), true, "")
	if status != http.StatusNoContent {
		t.Fatalf("deny status = %d, want 204; body = %q", status, body)
	}
	result, err := fake.PollPairRequest(context.Background(), denyID, store.HashSecret(denySecret), now)
	if err != nil {
		t.Fatalf("PollPairRequest after deny: %v", err)
	}
	if result.Status != store.PairDenied {
		t.Errorf("poll status = %v, want denied", result.Status)
	}

	// Deny an unknown code: 404.
	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/ZZZ-ZZZ/deny", testSessionCookie(), true, "")
	if status != http.StatusNotFound {
		t.Errorf("deny unknown = %d, want 404", status)
	}

	// An invalid display name is refused before touching the store.
	_, badCode, _ := addFakePending(t, fake, "bad", "bad", now)
	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/"+badCode+"/approve", testSessionCookie(), true, `{"name":"has/slash"}`)
	if status != http.StatusBadRequest {
		t.Errorf("invalid name approve = %d, want 400", status)
	}
}

func TestAdminMachinesListAndRevoke(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	addFakeMachine(fake, "laptop", "laptop", newTestMachineToken(), false)
	addFakeMachine(fake, "gateway", "hub", newTestMachineToken(), true)

	status, body := adminRequest(t, srv.Client(), http.MethodGet, srv.URL+"/v1/admin/machines", testSessionCookie(), true, "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body = %q", status, body)
	}
	var rows []adminMachine
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("decode machines %q: %v", body, err)
	}
	if len(rows) != 3 { // the fake store also seeds default-machine
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	var laptop, gateway *adminMachine
	for i := range rows {
		switch rows[i].Name {
		case "laptop":
			laptop = &rows[i]
		case "gateway":
			gateway = &rows[i]
		}
	}
	if laptop == nil || laptop.Machine != "laptop" || laptop.Internal {
		t.Errorf("laptop row = %+v, want a work machine", laptop)
	}
	if gateway == nil || !gateway.Internal {
		t.Errorf("gateway row = %+v, want an internal machine", gateway)
	}
	if laptop != nil && laptop.LastSeenAt != nil {
		t.Errorf("laptop last_seen_at = %v, want null", laptop.LastSeenAt)
	}

	// Revoking an internal machine is refused.
	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/machines/gateway/revoke", testSessionCookie(), true, "")
	if status != http.StatusConflict {
		t.Errorf("revoke internal = %d, want 409", status)
	}

	// Revoking a work machine works.
	status, body = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/machines/laptop/revoke", testSessionCookie(), true, "")
	if status != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204; body = %q", status, body)
	}
	fake.mu.Lock()
	revoked := fake.machineNamedLocked("laptop").RevokedAt
	fake.mu.Unlock()
	if revoked == nil {
		t.Error("laptop was not revoked")
	}

	// Unknown machine: 404.
	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/machines/nope/revoke", testSessionCookie(), true, "")
	if status != http.StatusNotFound {
		t.Errorf("revoke unknown = %d, want 404", status)
	}
}

func TestAdminRemoveMachineRules(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	addFakeMachine(fake, "laptop", "laptop", newTestMachineToken(), false)
	live := fake.machineID("laptop")
	addFakeMachine(fake, "desktop", "desktop", newTestMachineToken(), false)
	fake.revokeMachine("desktop")
	desktop := fake.machineID("desktop")
	addFakeMachine(fake, "gateway", "hub", newTestMachineToken(), true)
	gateway := fake.machineID("gateway")
	fake.revokeMachine("gateway")

	// Login and CSRF are required.
	status, _ := adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/"+strconv.FormatInt(live, 10), nil, false, "")
	if status != http.StatusUnauthorized {
		t.Errorf("remove without session = %d, want 401", status)
	}
	status, _ = adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/"+strconv.FormatInt(live, 10), testSessionCookie(), false, "")
	if status != http.StatusForbidden {
		t.Errorf("remove without CSRF = %d, want 403", status)
	}

	// A live machine is 409.
	status, _ = adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/"+strconv.FormatInt(live, 10), testSessionCookie(), true, "")
	if status != http.StatusConflict {
		t.Errorf("remove live = %d, want 409", status)
	}

	// Internal machines can never be removed, even revoked: 403.
	status, _ = adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/"+strconv.FormatInt(gateway, 10), testSessionCookie(), true, "")
	if status != http.StatusForbidden {
		t.Errorf("remove internal = %d, want 403", status)
	}

	// Unknown machine id: 404.
	status, _ = adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/999999", testSessionCookie(), true, "")
	if status != http.StatusNotFound {
		t.Errorf("remove unknown = %d, want 404", status)
	}

	// A revoked work machine can be removed, by id or name.
	status, body := adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/"+strconv.FormatInt(desktop, 10), testSessionCookie(), true, "")
	if status != http.StatusNoContent {
		t.Fatalf("remove revoked = %d, want 204; body = %q", status, body)
	}
	fake.mu.Lock()
	stillThere := fake.machineNamedLocked("desktop") != nil
	laptopThere := fake.machineNamedLocked("laptop") != nil
	fake.mu.Unlock()
	if stillThere {
		t.Error("revoked machine was not removed")
	}
	if !laptopThere {
		t.Error("live machine was removed")
	}

	// Name fallback resolves the same rules.
	status, _ = adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/laptop", testSessionCookie(), true, "")
	if status != http.StatusConflict {
		t.Errorf("remove live by name = %d, want 409", status)
	}
}

func TestAdminApproveRejectsUnsafeDisplayNames(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	for _, name := range []string{
		"bad\nname",
		"bad\rname",
		"bad\x00name",
		"has space",
		"has/slash",
		strings.Repeat("a", 65),
	} {
		_, code, _ := addFakePending(t, fake, "safe", "safe-host", time.Now())
		body, err := json.Marshal(map[string]string{"name": name})
		if err != nil {
			t.Fatalf("encode name: %v", err)
		}
		status, _ := adminRequest(t, srv.Client(), http.MethodPost,
			srv.URL+"/v1/admin/pair-requests/"+code+"/approve", testSessionCookie(), true, string(body))
		if status != http.StatusBadRequest {
			t.Errorf("approve with name %q status = %d, want 400", name, status)
		}
	}
}
