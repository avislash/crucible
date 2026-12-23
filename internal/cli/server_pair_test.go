package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/server/store"
)

// newCLIPairStore creates a fresh schema for one CLI test and returns a
// database URL pointed at it. The CLI opens the same URL through
// CRUCIBLE_DATABASE_URL.
func newCLIPairStore(t *testing.T) (string, *store.Postgres) {
	t.Helper()
	base := os.Getenv("CRUCIBLE_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("CRUCIBLE_TEST_DATABASE_URL is not set; skipping CLI pairing tests")
	}

	schema := fmt.Sprintf("crucible_cli_test_%d", time.Now().UnixNano())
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
	databaseURL := u.String()

	st, err := store.Open(ctx, databaseURL, io.Discard)
	if err != nil {
		t.Fatalf("open CLI test store: %v", err)
	}
	t.Cleanup(st.Close)
	return databaseURL, st
}

// scanCLI runs one query against the test schema through a short-lived
// connection. The URL already carries search_path, so the CLI's tables are
// visible.
func scanCLI(t *testing.T, databaseURL, query string, args []any, dest ...any) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test schema: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if err := conn.QueryRow(ctx, query, args...).Scan(dest...); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
}

func createCLIPendingAt(t *testing.T, st *store.Postgres, name, machine string, createdAt, expiresAt time.Time) (id, code, secret string) {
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
		CreatedAt:  createdAt,
		ExpiresAt:  expiresAt,
	}); err != nil {
		t.Fatalf("CreatePairRequest: %v", err)
	}
	return id, code, secret
}

func createCLIPending(t *testing.T, st *store.Postgres, name, machine string) (id, code, secret string) {
	t.Helper()
	now := time.Now()
	return createCLIPendingAt(t, st, name, machine, now, now.Add(store.PairRequestTTL))
}

func TestServerPairApproveAcceptsCaseAndOptionalDash(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	_, code, _ := createCLIPending(t, st, "laptop", "laptop")
	// Lowercase and no dash: both are accepted.
	input := strings.ToLower(strings.ReplaceAll(code, "-", ""))
	exitCode, stdout, stderr := run("server", "pair", "approve", input)
	if exitCode != 0 {
		t.Fatalf("approve = %d, want 0; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "approved") {
		t.Errorf("stdout = %q, want an approved line", stdout)
	}
	var approved *time.Time
	scanCLI(t, databaseURL, `SELECT approved_at FROM pair_requests WHERE code = $1`, []any{code}, &approved)
	if approved == nil {
		t.Error("approved_at is NULL after approve")
	}

	// Approving the same code again fails clearly.
	exitCode, _, stderr = run("server", "pair", "approve", code)
	if exitCode != 1 {
		t.Fatalf("second approve = %d, want 1", exitCode)
	}
	if !strings.Contains(stderr, "already used") {
		t.Errorf("stderr = %q, want it to say the code was already used", stderr)
	}
}

func TestServerPairApproveUnknownAndExpired(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	exitCode, _, stderr := run("server", "pair", "approve", "ZZZ-ZZZ")
	if exitCode != 1 || !strings.Contains(stderr, "unknown pairing code") {
		t.Errorf("unknown approve = %d stderr=%q, want 1 and unknown pairing code", exitCode, stderr)
	}

	now := time.Now()
	_, code, _ := createCLIPendingAt(t, st, "laptop", "laptop", now.Add(-time.Hour), now.Add(-time.Minute))
	exitCode, _, stderr = run("server", "pair", "approve", code)
	if exitCode != 1 || !strings.Contains(stderr, "expired") {
		t.Errorf("expired approve = %d stderr=%q, want 1 and expired", exitCode, stderr)
	}
}

func TestServerPairApproveNameTakenAndOverride(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)
	now := time.Now()

	// Collect an active machine named "laptop".
	id, code, secret := createCLIPendingAt(t, st, "laptop", "laptop", now, now.Add(store.PairRequestTTL))
	if _, err := st.ApprovePairRequest(context.Background(), code, "", now.Add(time.Second)); err != nil {
		t.Fatalf("ApprovePairRequest: %v", err)
	}
	if _, err := st.PollPairRequest(context.Background(), id, store.HashSecret(secret), now.Add(2*time.Second)); err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}

	// A second request for the same name cannot be approved without --name.
	_, code2, _ := createCLIPending(t, st, "laptop", "laptop")
	exitCode, _, stderr := run("server", "pair", "approve", code2)
	if exitCode != 1 {
		t.Fatalf("approve with a taken name = %d, want 1; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stderr, "already named") || !strings.Contains(stderr, "--name") {
		t.Errorf("stderr = %q, want the clear name-in-use message", stderr)
	}

	// The rejected approval leaves the request pending.
	var approved *time.Time
	scanCLI(t, databaseURL, `SELECT approved_at FROM pair_requests WHERE code = $1`, []any{code2}, &approved)
	if approved != nil {
		t.Error("approved_at was set by a rejected approval")
	}

	// --name resolves the clash.
	exitCode, stdout, stderr := run("server", "pair", "approve", code2, "--name", "laptop-2")
	if exitCode != 0 {
		t.Fatalf("approve with --name = %d, want 0; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "laptop-2") {
		t.Errorf("stdout = %q, want the approved display name", stdout)
	}
}

func TestServerPairList(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	exitCode, stdout, stderr := run("server", "pair", "list")
	if exitCode != 0 {
		t.Fatalf("empty list = %d; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "no pending pair requests") {
		t.Errorf("empty list stdout = %q", stdout)
	}

	_, codeA, _ := createCLIPending(t, st, "laptop", "laptop")
	_, codeB, _ := createCLIPending(t, st, "desktop", "desktop")
	exitCode, stdout, stderr = run("server", "pair", "list")
	if exitCode != 0 {
		t.Fatalf("list = %d; stderr = %q", exitCode, stderr)
	}
	for _, want := range []string{"CODE", codeA, codeB, "laptop", "desktop"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("list stdout = %q, want it to contain %q", stdout, want)
		}
	}
}

func TestServerPairDeny(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	_, code, _ := createCLIPending(t, st, "laptop", "laptop")
	exitCode, stdout, stderr := run("server", "pair", "deny", strings.ToLower(code))
	if exitCode != 0 {
		t.Fatalf("deny = %d; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "denied") {
		t.Errorf("stdout = %q, want a denied line", stdout)
	}
	var denied *time.Time
	scanCLI(t, databaseURL, `SELECT denied_at FROM pair_requests WHERE code = $1`, []any{code}, &denied)
	if denied == nil {
		t.Error("denied_at is NULL after deny")
	}
}

func TestServerMachineListAndRevoke(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	now := time.Now()
	id, code, secret := createCLIPendingAt(t, st, "laptop", "laptop", now, now.Add(store.PairRequestTTL))
	if _, err := st.ApprovePairRequest(context.Background(), code, "", now.Add(time.Second)); err != nil {
		t.Fatalf("ApprovePairRequest: %v", err)
	}
	if _, err := st.PollPairRequest(context.Background(), id, store.HashSecret(secret), now.Add(2*time.Second)); err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}

	exitCode, stdout, stderr := run("server", "machine", "list")
	if exitCode != 0 {
		t.Fatalf("machine list = %d; stderr = %q", exitCode, stderr)
	}
	for _, want := range []string{"NAME", "INTERNAL", "laptop", "no"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("machine list stdout = %q, want it to contain %q", stdout, want)
		}
	}

	exitCode, stdout, stderr = run("server", "machine", "revoke", "laptop")
	if exitCode != 0 {
		t.Fatalf("revoke = %d; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "revoked") {
		t.Errorf("revoke stdout = %q, want a revoked line", stdout)
	}
	var revoked *time.Time
	scanCLI(t, databaseURL, `SELECT revoked_at FROM machines WHERE name = 'laptop'`, nil, &revoked)
	if revoked == nil {
		t.Error("revoked_at is NULL after revoke")
	}

	exitCode, stdout, stderr = run("server", "machine", "list")
	if exitCode != 0 {
		t.Fatalf("machine list after revoke = %d; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "yes") {
		t.Errorf("machine list stdout = %q, want a revoked machine", stdout)
	}

	exitCode, _, stderr = run("server", "machine", "revoke", "no-such-machine")
	if exitCode != 1 || !strings.Contains(stderr, "machine not found") {
		t.Errorf("unknown revoke = %d stderr=%q, want 1 and machine not found", exitCode, stderr)
	}
}

func TestServerMachineTerminalAccess(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	now := time.Now()
	id, code, secret := createCLIPendingAt(t, st, "laptop", "laptop", now, now.Add(store.PairRequestTTL))
	if _, err := st.ApprovePairRequest(context.Background(), code, "", now.Add(time.Second)); err != nil {
		t.Fatalf("ApprovePairRequest: %v", err)
	}
	if _, err := st.PollPairRequest(context.Background(), id, store.HashSecret(secret), now.Add(2*time.Second)); err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}

	// Terminal access starts off.
	var allowed bool
	scanCLI(t, databaseURL, `SELECT allowed_terminal FROM machines WHERE name = 'laptop'`, nil, &allowed)
	if allowed {
		t.Error("allowed_terminal is true for a freshly paired machine")
	}

	exitCode, stdout, stderr := run("server", "machine", "allow-terminal", "laptop")
	if exitCode != 0 {
		t.Fatalf("allow-terminal = %d, want 0; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "allowed") {
		t.Errorf("stdout = %q, want an allowed line", stdout)
	}
	scanCLI(t, databaseURL, `SELECT allowed_terminal FROM machines WHERE name = 'laptop'`, nil, &allowed)
	if !allowed {
		t.Error("allowed_terminal is false after allow-terminal")
	}

	exitCode, stdout, stderr = run("server", "machine", "deny-terminal", "laptop")
	if exitCode != 0 {
		t.Fatalf("deny-terminal = %d, want 0; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "denied") {
		t.Errorf("stdout = %q, want a denied line", stdout)
	}
	scanCLI(t, databaseURL, `SELECT allowed_terminal FROM machines WHERE name = 'laptop'`, nil, &allowed)
	if allowed {
		t.Error("allowed_terminal is true after deny-terminal")
	}

	exitCode, _, stderr = run("server", "machine", "allow-terminal", "no-such-machine")
	if exitCode != 1 || !strings.Contains(stderr, "machine not found") {
		t.Errorf("unknown allow-terminal = %d stderr=%q, want 1 and machine not found", exitCode, stderr)
	}
}

func TestServerMachineListJSON(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	// An empty list is a JSON array, not null and not a text header.
	exitCode, stdout, stderr := run("server", "machine", "list", "--format", "json")
	if exitCode != 0 {
		t.Fatalf("empty json list = %d; stderr = %q", exitCode, stderr)
	}
	var empty []jsonMachine
	if err := json.Unmarshal([]byte(stdout), &empty); err != nil {
		t.Fatalf("empty list is not JSON: %v; output = %q", err, stdout)
	}
	if len(empty) != 0 {
		t.Errorf("empty list has %d entries, want 0", len(empty))
	}

	now := time.Now()
	// An internal service machine created by add-internal.
	if _, err := st.CreateInternalMachine(context.Background(), "gateway", "hub", now); err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	// Two work machines, one of which is revoked.
	for _, name := range []string{"laptop", "desktop"} {
		id, code, secret := createCLIPendingAt(t, st, name, name, now, now.Add(store.PairRequestTTL))
		if _, err := st.ApprovePairRequest(context.Background(), code, "", now.Add(time.Second)); err != nil {
			t.Fatalf("ApprovePairRequest(%s): %v", name, err)
		}
		if _, err := st.PollPairRequest(context.Background(), id, store.HashSecret(secret), now.Add(2*time.Second)); err != nil {
			t.Fatalf("PollPairRequest(%s): %v", name, err)
		}
	}
	if exitCode, _, stderr := run("server", "machine", "revoke", "desktop"); exitCode != 0 {
		t.Fatalf("revoke desktop = %d; stderr = %q", exitCode, stderr)
	}

	exitCode, stdout, stderr = run("server", "machine", "list", "--format", "json")
	if exitCode != 0 {
		t.Fatalf("json list = %d; stderr = %q", exitCode, stderr)
	}
	var got []jsonMachine
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("json list is not JSON: %v; output = %q", err, stdout)
	}
	if len(got) != 3 {
		t.Fatalf("json list has %d entries, want 3: %s", len(got), stdout)
	}

	byName := make(map[string]jsonMachine, len(got))
	for _, m := range got {
		byName[m.Name] = m
	}
	gateway, ok := byName["gateway"]
	if !ok {
		t.Fatalf("json list has no gateway entry: %s", stdout)
	}
	if !gateway.Internal || gateway.Revoked || gateway.Machine != "hub" {
		t.Errorf("gateway = %+v, want internal, not revoked, machine hub", gateway)
	}
	laptop, ok := byName["laptop"]
	if !ok {
		t.Fatalf("json list has no laptop entry: %s", stdout)
	}
	if laptop.Internal || laptop.Revoked {
		t.Errorf("laptop = %+v, want work machine, not revoked", laptop)
	}
	if laptop.PairedAt == nil || laptop.LastSeenAt != nil {
		t.Errorf("laptop timestamps = paired_at %v, last_seen_at %v; want paired and never seen",
			laptop.PairedAt, laptop.LastSeenAt)
	}
	desktop, ok := byName["desktop"]
	if !ok {
		t.Fatalf("json list has no desktop entry: %s", stdout)
	}
	if desktop.Internal || !desktop.Revoked {
		t.Errorf("desktop = %+v, want work machine, revoked", desktop)
	}

	if exitCode, _, stderr := run("server", "machine", "list", "--format", "yaml"); exitCode != 1 {
		t.Errorf("unknown format = %d, want 1; stderr = %q", exitCode, stderr)
	} else if !strings.Contains(stderr, "unknown format") {
		t.Errorf("stderr = %q, want it to mention the unknown format", stderr)
	}
}

// jsonMachine mirrors the `server machine list --format json` contract.
type jsonMachine struct {
	Name       string     `json:"name"`
	Machine    string     `json:"machine"`
	PairedAt   *time.Time `json:"paired_at"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	Revoked    bool       `json:"revoked"`
	Internal   bool       `json:"internal"`
}

func TestServerPairRequiresDatabaseURL(t *testing.T) {
	t.Setenv("CRUCIBLE_DATABASE_URL", "")
	exitCode, _, stderr := run("server", "pair", "list")
	if exitCode != 1 {
		t.Fatalf("pair list without a database = %d, want 1", exitCode)
	}
	if !strings.Contains(stderr, "CRUCIBLE_DATABASE_URL") {
		t.Errorf("stderr = %q, want it to mention CRUCIBLE_DATABASE_URL", stderr)
	}
}

func TestServerPairInvalidCode(t *testing.T) {
	databaseURL, _ := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)
	exitCode, _, stderr := run("server", "pair", "approve", "nope")
	if exitCode != 1 || !strings.Contains(stderr, "invalid pairing code") {
		t.Errorf("invalid code = %d stderr=%q, want 1 and invalid pairing code", exitCode, stderr)
	}
}

func TestServerMachineAddInternal(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	exitCode, stdout, stderr := run("server", "machine", "add-internal", "gw")
	if exitCode != 0 {
		t.Fatalf("add-internal = %d, want 0; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "token: "+store.MachineTokenPrefix) {
		t.Fatalf("stdout = %q, want the token line", stdout)
	}
	if strings.Count(stdout, store.MachineTokenPrefix) != 1 {
		t.Errorf("stdout prints the token %d times, want once", strings.Count(stdout, store.MachineTokenPrefix))
	}
	token := strings.TrimSpace(strings.TrimPrefix(
		strings.SplitN(strings.SplitN(stdout, "\n", 3)[1], "token: ", 2)[1], ""))

	m, err := st.MachineByTokenHash(context.Background(), store.HashToken(token))
	if err != nil {
		t.Fatalf("the printed token does not authenticate: %v", err)
	}
	if m.Name != "gw" || m.Machine != "hub" {
		t.Errorf("machine = %+v, want name gw and machine hub", m)
	}

	// The machine is listed as active.
	exitCode, stdout, stderr = run("server", "machine", "list")
	if exitCode != 0 {
		t.Fatalf("machine list = %d; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "gw") {
		t.Errorf("machine list stdout = %q, want gw", stdout)
	}

	// The name cannot be reused while active, and the failed run does not leak
	// the earlier token.
	exitCode, _, stderr = run("server", "machine", "add-internal", "gw")
	if exitCode != 1 {
		t.Fatalf("duplicate add-internal = %d, want 1", exitCode)
	}
	if !strings.Contains(stderr, "already named") {
		t.Errorf("stderr = %q, want the name-in-use message", stderr)
	}
	if strings.Contains(stderr, store.MachineTokenPrefix) {
		t.Errorf("stderr leaks a machine token: %q", stderr)
	}
}

func TestServerMachineRemove(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	t.Setenv("CRUCIBLE_DATABASE_URL", databaseURL)

	now := time.Now()
	id, code, secret := createCLIPendingAt(t, st, "laptop", "laptop", now, now.Add(store.PairRequestTTL))
	if _, err := st.ApprovePairRequest(context.Background(), code, "", now.Add(time.Second)); err != nil {
		t.Fatalf("ApprovePairRequest: %v", err)
	}
	if _, err := st.PollPairRequest(context.Background(), id, store.HashSecret(secret), now.Add(2*time.Second)); err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}
	if _, err := st.CreateInternalMachine(context.Background(), "gateway", "hub", now); err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}

	var laptopID, gatewayID int64
	scanCLI(t, databaseURL, `SELECT id FROM machines WHERE name = 'laptop'`, nil, &laptopID)
	scanCLI(t, databaseURL, `SELECT id FROM machines WHERE name = 'gateway'`, nil, &gatewayID)

	// Live machine: refused.
	exitCode, _, stderr := run("server", "machine", "remove", fmt.Sprintf("%d", laptopID))
	if exitCode != 1 || !strings.Contains(stderr, "not revoked") {
		t.Errorf("remove live = %d stderr=%q, want 1 and not revoked", exitCode, stderr)
	}

	// Internal machine: refused.
	exitCode, _, stderr = run("server", "machine", "remove", fmt.Sprintf("%d", gatewayID))
	if exitCode != 1 || !strings.Contains(stderr, "internal") {
		t.Errorf("remove internal = %d stderr=%q, want 1 and internal", exitCode, stderr)
	}

	// Unknown id: not found.
	exitCode, _, stderr = run("server", "machine", "remove", "999999")
	if exitCode != 1 || !strings.Contains(stderr, "machine not found") {
		t.Errorf("remove unknown = %d stderr=%q, want 1 and machine not found", exitCode, stderr)
	}

	// Revoke, then remove succeeds and the row is gone.
	if exitCode, _, stderr = run("server", "machine", "revoke", "laptop"); exitCode != 0 {
		t.Fatalf("revoke = %d; stderr = %q", exitCode, stderr)
	}
	exitCode, stdout, stderr := run("server", "machine", "remove", fmt.Sprintf("%d", laptopID))
	if exitCode != 0 {
		t.Fatalf("remove revoked = %d; stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "removed") {
		t.Errorf("remove stdout = %q, want a removed line", stdout)
	}
	var count int
	scanCLI(t, databaseURL, `SELECT COUNT(*) FROM machines WHERE id = $1`, []any{laptopID}, &count)
	if count != 0 {
		t.Errorf("machine row count after remove = %d, want 0", count)
	}
}
