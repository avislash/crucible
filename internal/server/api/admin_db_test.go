package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/server/store"
)

// newAdminDBStore creates a fresh schema in the sandbox database and opens a
// store on it, so the admin handlers run against real SQL.
func newAdminDBStore(t *testing.T) *store.Postgres {
	t.Helper()
	base := os.Getenv("CRUCIBLE_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("CRUCIBLE_TEST_DATABASE_URL is not set; skipping admin database tests")
	}

	schema := fmt.Sprintf("crucible_api_admin_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	ctx := context.Background()

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to CRUCIBLE_TEST_DATABASE_URL: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("create test schema: %v", err)
	}
	_ = admin.Close(ctx)
	t.Cleanup(func() {
		conn, err := pgx.Connect(context.Background(), base)
		if err != nil {
			t.Logf("cleanup: connect: %v", err)
			return
		}
		defer func() { _ = conn.Close(context.Background()) }()
		if _, err := conn.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			t.Logf("cleanup: drop schema: %v", err)
		}
	})

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()

	st, err := store.Open(ctx, u.String(), io.Discard)
	if err != nil {
		t.Fatalf("open admin test store: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

// seedAPISession stores the admin password and creates one valid session,
// returning the cookie the handlers expect.
func seedAPISession(t *testing.T, st *store.Postgres, now time.Time) *http.Cookie {
	t.Helper()
	ctx := context.Background()
	hash, err := store.HashPassword(testAdminPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := st.SetUserPassword(ctx, testAdminUser, hash, now); err != nil {
		t.Fatalf("SetUserPassword: %v", err)
	}
	user, err := st.UserByUsername(ctx, testAdminUser)
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	token, tokenHash, err := store.NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken: %v", err)
	}
	if err := st.CreateSession(ctx, tokenHash, user.ID, now, now.Add(sessionLifetime)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return &http.Cookie{Name: sessionCookieName, Value: token} //nolint:gosec // request cookie in a test; no browser attributes.

}

func createAPIPending(t *testing.T, st *store.Postgres, now time.Time, name, machine string) (id, code, secret string) {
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
	if err := st.CreatePairRequest(context.Background(), store.NewPairRequest{
		ID:         id,
		Code:       code,
		Name:       name,
		Machine:    machine,
		SecretHash: secretHash,
		CreatedAt:  now,
		ExpiresAt:  now.Add(store.PairRequestTTL),
	}); err != nil {
		t.Fatalf("CreatePairRequest: %v", err)
	}
	return id, code, secret
}

func TestAdminEndpointsAgainstDatabase(t *testing.T) {
	st := newAdminDBStore(t)
	ctx := context.Background()
	now := time.Now()
	cookie := seedAPISession(t, st, now)

	srv := httptest.NewServer(New(Config{
		Store: st,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	// A pending request appears in the admin list.
	id, code, secret := createAPIPending(t, st, now, "laptop", "laptop")
	status, body := adminRequest(t, srv.Client(), http.MethodGet, srv.URL+"/v1/admin/pair-requests", cookie, true, "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d; body = %q", status, body)
	}
	var pending []adminPairRequest
	if err := json.Unmarshal(body, &pending); err != nil {
		t.Fatalf("decode pending %q: %v", body, err)
	}
	if len(pending) != 1 || pending[0].Code != code {
		t.Fatalf("pending = %+v, want the one request %s", pending, code)
	}

	// Approve it through the API, then collect the token through the store.
	status, body = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/"+code+"/approve", cookie, true, "")
	if status != http.StatusNoContent {
		t.Fatalf("approve status = %d, want 204; body = %q", status, body)
	}
	result, err := st.PollPairRequest(ctx, id, store.HashSecret(secret), now)
	if err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}
	if result.Status != store.PairApproved || result.Name != "laptop" {
		t.Fatalf("poll = %+v, want approved as laptop", result)
	}

	// The machine list includes the collected machine.
	status, body = adminRequest(t, srv.Client(), http.MethodGet, srv.URL+"/v1/admin/machines", cookie, true, "")
	if status != http.StatusOK {
		t.Fatalf("machines status = %d; body = %q", status, body)
	}
	var machines []adminMachine
	if err := json.Unmarshal(body, &machines); err != nil {
		t.Fatalf("decode machines %q: %v", body, err)
	}
	var laptop *adminMachine
	for i := range machines {
		if machines[i].Name == "laptop" {
			laptop = &machines[i]
		}
	}
	if laptop == nil || laptop.Machine != "laptop" || laptop.Revoked || laptop.Internal {
		t.Fatalf("laptop row = %+v, want an active work machine", laptop)
	}

	// Approving another request under a taken name is 409 name_taken.
	_, takenCode, _ := createAPIPending(t, st, now, "laptop", "other")
	status, body = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/"+takenCode+"/approve", cookie, true, "")
	if status != http.StatusConflict {
		t.Fatalf("name_taken status = %d, want 409; body = %q", status, body)
	}
	if got := string(body); got != "{\"error\":\"name_taken\"}\n" {
		t.Errorf("name_taken body = %q", got)
	}

	// Deny a second request.
	denyID, denyCode, denySecret := createAPIPending(t, st, now, "phone", "phone")
	status, body = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/"+denyCode+"/deny", cookie, true, "")
	if status != http.StatusNoContent {
		t.Fatalf("deny status = %d, want 204; body = %q", status, body)
	}
	denied, err := st.PollPairRequest(ctx, denyID, store.HashSecret(denySecret), now)
	if err != nil {
		t.Fatalf("PollPairRequest after deny: %v", err)
	}
	if denied.Status != store.PairDenied {
		t.Errorf("denied status = %v, want denied", denied.Status)
	}

	// Unknown and expired codes are 404.
	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/ZZZ-ZZZ/approve", cookie, true, "")
	if status != http.StatusNotFound {
		t.Errorf("approve unknown = %d, want 404", status)
	}
	_, expiredCode, _ := createAPIPending(t, st, now.Add(-time.Hour), "expired", "expired")
	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/pair-requests/"+expiredCode+"/approve", cookie, true, "")
	if status != http.StatusNotFound {
		t.Errorf("approve expired = %d, want 404", status)
	}

	// Internal machines cannot be revoked here.
	if _, err := st.CreateInternalMachine(ctx, "gateway", "hub", now); err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/machines/gateway/revoke", cookie, true, "")
	if status != http.StatusConflict {
		t.Errorf("revoke internal = %d, want 409", status)
	}

	// Revoking the work machine takes effect immediately.
	status, body = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/machines/laptop/revoke", cookie, true, "")
	if status != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204; body = %q", status, body)
	}
	if _, err := st.MachineByTokenHash(ctx, store.HashToken(result.Token)); !errors.Is(err, store.ErrMachineRevoked) {
		t.Errorf("MachineByTokenHash after revoke = %v, want ErrMachineRevoked", err)
	}

	status, _ = adminRequest(t, srv.Client(), http.MethodPost,
		srv.URL+"/v1/admin/machines/nope/revoke", cookie, true, "")
	if status != http.StatusNotFound {
		t.Errorf("revoke unknown = %d, want 404", status)
	}
}

func TestAdminRemoveMachineAgainstDatabase(t *testing.T) {
	st := newAdminDBStore(t)
	ctx := context.Background()
	now := time.Now()
	cookie := seedAPISession(t, st, now)

	srv := httptest.NewServer(New(Config{
		Store: st,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	// Pair a work machine through the normal store flow.
	id, code, secret := createAPIPending(t, st, now, "laptop", "laptop")
	if _, err := st.ApprovePairRequest(ctx, code, "", now.Add(time.Second)); err != nil {
		t.Fatalf("ApprovePairRequest: %v", err)
	}
	result, err := st.PollPairRequest(ctx, id, store.HashSecret(secret), now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}
	machine, err := st.MachineByTokenHash(ctx, store.HashToken(result.Token))
	if err != nil {
		t.Fatalf("MachineByTokenHash: %v", err)
	}

	// A live machine cannot be removed: 409.
	status, body := adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/"+strconv.FormatInt(machine.ID, 10), cookie, true, "")
	if status != http.StatusConflict {
		t.Fatalf("remove live = %d, want 409; body = %q", status, body)
	}

	// An internal machine can never be removed: 403.
	if _, err := st.CreateInternalMachine(ctx, "gateway", "hub", now); err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	machines, err := st.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	var gatewayID int64
	for _, m := range machines {
		if m.Name == "gateway" {
			gatewayID = m.ID
		}
	}
	status, body = adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/"+strconv.FormatInt(gatewayID, 10), cookie, true, "")
	if status != http.StatusForbidden {
		t.Fatalf("remove internal = %d, want 403; body = %q", status, body)
	}

	// Revoking then removing the work machine succeeds: 204.
	if err := st.RevokeMachine(ctx, "laptop", now); err != nil {
		t.Fatalf("RevokeMachine: %v", err)
	}
	status, body = adminRequest(t, srv.Client(), http.MethodDelete,
		srv.URL+"/v1/admin/machines/"+strconv.FormatInt(machine.ID, 10), cookie, true, "")
	if status != http.StatusNoContent {
		t.Fatalf("remove revoked = %d, want 204; body = %q", status, body)
	}
	machines, err = st.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines after remove: %v", err)
	}
	for _, m := range machines {
		if m.ID == machine.ID {
			t.Errorf("removed machine is still listed: %+v", m)
		}
	}
}
