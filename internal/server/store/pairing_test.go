package store

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

func createPairRequest(t *testing.T, db *testDB, now time.Time, name, machine string) (id, code, secret string) {
	t.Helper()
	var err error
	id, err = NewPairRequestID()
	if err != nil {
		t.Fatalf("NewPairRequestID: %v", err)
	}
	code, err = NewPairCode()
	if err != nil {
		t.Fatalf("NewPairCode: %v", err)
	}
	secret, secretHash, err := NewPairSecret()
	if err != nil {
		t.Fatalf("NewPairSecret: %v", err)
	}
	err = db.store.CreatePairRequest(context.Background(), NewPairRequest{
		ID:         id,
		Code:       code,
		Name:       name,
		Machine:    machine,
		SecretHash: secretHash,
		CreatedAt:  now,
		ExpiresAt:  now.Add(PairRequestTTL),
	})
	if err != nil {
		t.Fatalf("CreatePairRequest: %v", err)
	}
	return id, code, secret
}

func collectMachine(t *testing.T, db *testDB, now time.Time, name, machine string) (Machine, string) {
	t.Helper()
	id, code, secret := createPairRequest(t, db, now, name, machine)
	if _, err := db.store.ApprovePairRequest(context.Background(), code, "", now.Add(time.Second)); err != nil {
		t.Fatalf("ApprovePairRequest: %v", err)
	}
	result, err := db.store.PollPairRequest(context.Background(), id, HashSecret(secret), now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}
	if result.Status != PairApproved {
		t.Fatalf("PollPairRequest status = %v, want approved", result.Status)
	}
	m, err := db.store.MachineByTokenHash(context.Background(), HashToken(result.Token))
	if err != nil {
		t.Fatalf("MachineByTokenHash: %v", err)
	}
	return m, result.Token
}

func TestSetMachineTerminal(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	m, token := collectMachine(t, db, now, "laptop", "laptop")
	if m.AllowedTerminal {
		t.Error("a freshly paired machine allows terminal access")
	}

	if err := db.store.SetMachineTerminal(ctx, "laptop", true); err != nil {
		t.Fatalf("SetMachineTerminal(true): %v", err)
	}
	machines, err := db.store.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	if len(machines) != 1 || !machines[0].AllowedTerminal {
		t.Fatalf("machines = %+v, want one allowing terminal access", machines)
	}
	byToken, err := db.store.MachineByTokenHash(ctx, HashToken(token))
	if err != nil {
		t.Fatalf("MachineByTokenHash: %v", err)
	}
	if !byToken.AllowedTerminal {
		t.Error("MachineByTokenHash does not report allowed terminal access")
	}

	if err := db.store.SetMachineTerminal(ctx, "laptop", false); err != nil {
		t.Fatalf("SetMachineTerminal(false): %v", err)
	}
	byToken, err = db.store.MachineByTokenHash(ctx, HashToken(token))
	if err != nil {
		t.Fatalf("MachineByTokenHash: %v", err)
	}
	if byToken.AllowedTerminal {
		t.Error("terminal access is still allowed after being denied")
	}

	if err := db.store.SetMachineTerminal(ctx, "unknown", true); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("unknown machine error = %v, want ErrMachineNotFound", err)
	}

	if err := db.store.RevokeMachine(ctx, "laptop", now); err != nil {
		t.Fatalf("RevokeMachine: %v", err)
	}
	if err := db.store.SetMachineTerminal(ctx, "laptop", true); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("revoked machine error = %v, want ErrMachineNotFound", err)
	}
}

func TestMachineNameLookupsUseLiveRow(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	oldMachine, oldToken := collectMachine(t, db, now, "gullinkambi", "old-host")
	if err := db.store.RevokeMachine(ctx, "gullinkambi", now.Add(time.Minute)); err != nil {
		t.Fatalf("RevokeMachine(old): %v", err)
	}
	newMachine, newToken := collectMachine(t, db, now.Add(2*time.Minute), "gullinkambi", "live-host")
	if newMachine.ID == oldMachine.ID {
		t.Fatalf("re-pair reused machine id %d", oldMachine.ID)
	}

	// With a revoked and a live row sharing the name, lookup returns the live one.
	got, err := db.store.MachineByName(ctx, "gullinkambi")
	if err != nil {
		t.Fatalf("MachineByName: %v", err)
	}
	if got.ID != newMachine.ID || got.RevokedAt != nil {
		t.Fatalf("MachineByName = %+v, want live machine %d", got, newMachine.ID)
	}

	// The terminal toggle changes only the live row.
	if err := db.store.SetMachineTerminal(ctx, "gullinkambi", true); err != nil {
		t.Fatalf("SetMachineTerminal: %v", err)
	}
	machines, err := db.store.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	for _, m := range machines {
		switch m.ID {
		case oldMachine.ID:
			if m.AllowedTerminal {
				t.Error("terminal toggle changed the revoked row")
			}
		case newMachine.ID:
			if !m.AllowedTerminal {
				t.Error("terminal toggle did not change the live row")
			}
		}
	}

	// Revoking by name revokes only the live row.
	if err := db.store.RevokeMachine(ctx, "gullinkambi", now.Add(3*time.Minute)); err != nil {
		t.Fatalf("RevokeMachine(live): %v", err)
	}
	if _, err := db.store.MachineByTokenHash(ctx, HashToken(newToken)); !errors.Is(err, ErrMachineRevoked) {
		t.Errorf("live token after revoke = %v, want ErrMachineRevoked", err)
	}
	if _, err := db.store.MachineByTokenHash(ctx, HashToken(oldToken)); !errors.Is(err, ErrMachineRevoked) {
		t.Errorf("old token = %v, want ErrMachineRevoked", err)
	}
	// No live machine remains: lookup returns a revoked row, toggle is not found.
	got, err = db.store.MachineByName(ctx, "gullinkambi")
	if err != nil {
		t.Fatalf("MachineByName(revoked-only): %v", err)
	}
	if got.RevokedAt == nil {
		t.Errorf("MachineByName(revoked-only) = %+v, want a revoked row", got)
	}
	if err := db.store.SetMachineTerminal(ctx, "gullinkambi", true); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("SetMachineTerminal(revoked-only) = %v, want ErrMachineNotFound", err)
	}
	if _, err := db.store.MachineByName(ctx, "missing"); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("MachineByName(missing) = %v, want ErrMachineNotFound", err)
	}
	if err := db.store.RevokeMachine(ctx, "gullinkambi", now.Add(4*time.Minute)); err != nil {
		t.Errorf("RevokeMachine(already revoked) = %v, want nil", err)
	}
	if err := db.store.RevokeMachine(ctx, "missing", now); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("RevokeMachine(missing) = %v, want ErrMachineNotFound", err)
	}

	// A live machine with a lower id still wins over a later revoked duplicate.
	live, _ := collectMachine(t, db, now.Add(5*time.Minute), "raven", "live-host")
	_, lateHash, err := NewMachineToken()
	if err != nil {
		t.Fatalf("NewMachineToken: %v", err)
	}
	if _, err := db.store.pool.Exec(ctx,
		`INSERT INTO machines (name, machine, token_hash, paired_at, revoked_at)
		 VALUES ($1, $2, $3, $4, $5)`, "raven", "late-revoked", lateHash, now, now); err != nil {
		t.Fatalf("insert later revoked duplicate: %v", err)
	}
	got, err = db.store.MachineByName(ctx, "raven")
	if err != nil {
		t.Fatalf("MachineByName(raven): %v", err)
	}
	if got.ID != live.ID || got.RevokedAt != nil {
		t.Fatalf("MachineByName(raven) = %+v, want live machine %d", got, live.ID)
	}
	if err := db.store.SetMachineTerminal(ctx, "raven", true); err != nil {
		t.Fatalf("SetMachineTerminal(raven): %v", err)
	}
	got, err = db.store.MachineByName(ctx, "raven")
	if err != nil || !got.AllowedTerminal {
		t.Fatalf("MachineByName(raven) after toggle = (%+v, %v), want allowed live row", got, err)
	}
}

func TestPairRequestCreateApproveCollectOnce(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	id, code, secret := createPairRequest(t, db, now, "laptop", "laptop")

	// The request is listed as pending.
	pending, err := db.store.ListPendingPairRequests(ctx, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ListPendingPairRequests: %v", err)
	}
	if len(pending) != 1 || pending[0].ID != id || pending[0].Code != code {
		t.Fatalf("pending = %+v, want the one request %s", pending, id)
	}

	// Approval accepts the code in any case and with the dash omitted.
	if _, err := db.store.ApprovePairRequest(ctx, strings.ToLower(strings.ReplaceAll(code, "-", "")), "Laptop Display", now.Add(time.Minute)); err != nil {
		t.Fatalf("ApprovePairRequest: %v", err)
	}

	// The first poll returns the token and the display name.
	result, err := db.store.PollPairRequest(ctx, id, HashSecret(secret), now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}
	if result.Status != PairApproved {
		t.Fatalf("status = %v, want approved", result.Status)
	}
	if !strings.HasPrefix(result.Token, MachineTokenPrefix) {
		t.Errorf("token = %q, want prefix %q", result.Token, MachineTokenPrefix)
	}
	if result.Name != "Laptop Display" {
		t.Errorf("name = %q, want %q", result.Name, "Laptop Display")
	}

	// A second poll is not found: the token is returned exactly once.
	if _, err := db.store.PollPairRequest(ctx, id, HashSecret(secret), now.Add(2*time.Minute)); !errors.Is(err, ErrPairRequestNotFound) {
		t.Errorf("second poll error = %v, want ErrPairRequestNotFound", err)
	}

	// Only hashes are stored.
	var storedSecret, storedToken []byte
	if err := db.store.pool.QueryRow(ctx, `SELECT secret_hash FROM pair_requests WHERE id = $1`, id).Scan(&storedSecret); err != nil {
		t.Fatalf("read stored secret hash: %v", err)
	}
	if !bytes.Equal(storedSecret, HashSecret(secret)) {
		t.Error("stored secret hash does not match HashSecret(secret)")
	}
	if bytes.Equal(storedSecret, []byte(secret)) {
		t.Error("the poll secret was stored in clear")
	}
	if err := db.store.pool.QueryRow(ctx, `SELECT token_hash FROM machines WHERE name = $1`, "Laptop Display").Scan(&storedToken); err != nil {
		t.Fatalf("read stored token hash: %v", err)
	}
	if !bytes.Equal(storedToken, HashToken(result.Token)) {
		t.Error("stored token hash does not match HashToken(token)")
	}
	if bytes.Equal(storedToken, []byte(result.Token)) {
		t.Error("the machine token was stored in clear")
	}

	// The machine can be found by its token hash.
	m, err := db.store.MachineByTokenHash(ctx, HashToken(result.Token))
	if err != nil {
		t.Fatalf("MachineByTokenHash: %v", err)
	}
	if m.Name != "Laptop Display" || m.Machine != "laptop" {
		t.Errorf("machine = %+v, want name Laptop Display and machine laptop", m)
	}
	if m.RevokedAt != nil {
		t.Error("a freshly paired machine is revoked")
	}
}

func TestPairRequestWrongSecretAndUnknownID(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	id, _, _ := createPairRequest(t, db, now, "laptop", "laptop")

	if _, err := db.store.PollPairRequest(ctx, id, HashSecret("wrong-secret"), now); !errors.Is(err, ErrPairRequestNotFound) {
		t.Errorf("wrong secret error = %v, want ErrPairRequestNotFound", err)
	}
	if _, err := db.store.PollPairRequest(ctx, "no-such-id", HashSecret("secret"), now); !errors.Is(err, ErrPairRequestNotFound) {
		t.Errorf("unknown id error = %v, want ErrPairRequestNotFound", err)
	}
}

func TestPairRequestExpiry(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	id, err := NewPairRequestID()
	if err != nil {
		t.Fatalf("NewPairRequestID: %v", err)
	}
	code, err := NewPairCode()
	if err != nil {
		t.Fatalf("NewPairCode: %v", err)
	}
	secret, secretHash, err := NewPairSecret()
	if err != nil {
		t.Fatalf("NewPairSecret: %v", err)
	}
	// The request is created already expired: cleanup runs before the insert,
	// so it is stored and can then be polled.
	if err := db.store.CreatePairRequest(ctx, NewPairRequest{
		ID:         id,
		Code:       code,
		Name:       "laptop",
		Machine:    "laptop",
		SecretHash: secretHash,
		CreatedAt:  now,
		ExpiresAt:  now.Add(-time.Second),
	}); err != nil {
		t.Fatalf("CreatePairRequest: %v", err)
	}

	if _, err := db.store.PollPairRequest(ctx, id, HashSecret(secret), now); !errors.Is(err, ErrPairRequestNotFound) {
		t.Errorf("expired poll error = %v, want ErrPairRequestNotFound", err)
	}
	if _, err := db.store.ApprovePairRequest(ctx, code, "", now); !errors.Is(err, ErrPairCodeExpired) {
		t.Errorf("expired approve error = %v, want ErrPairCodeExpired", err)
	}
	pending, err := db.store.ListPendingPairRequests(ctx, now)
	if err != nil {
		t.Fatalf("ListPendingPairRequests: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("pending = %d, want 0 for an expired request", len(pending))
	}
}

func TestPairRequestDeny(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	id, code, secret := createPairRequest(t, db, now, "laptop", "laptop")

	if _, err := db.store.DenyPairRequest(ctx, code, now.Add(time.Minute)); err != nil {
		t.Fatalf("DenyPairRequest: %v", err)
	}
	result, err := db.store.PollPairRequest(ctx, id, HashSecret(secret), now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}
	if result.Status != PairDenied {
		t.Errorf("status = %v, want denied", result.Status)
	}
	if _, err := db.store.ApprovePairRequest(ctx, code, "", now.Add(3*time.Minute)); !errors.Is(err, ErrPairCodeDenied) {
		t.Errorf("approve denied code error = %v, want ErrPairCodeDenied", err)
	}
}

func TestPairRequestApproveUnknownExpiredAndUsed(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	if _, err := db.store.ApprovePairRequest(ctx, "ABC-DEF", "", now); !errors.Is(err, ErrPairCodeUnknown) {
		t.Errorf("unknown code error = %v, want ErrPairCodeUnknown", err)
	}

	_, code, _ := createPairRequest(t, db, now, "laptop", "laptop")
	if _, err := db.store.ApprovePairRequest(ctx, code, "", now.Add(time.Minute)); err != nil {
		t.Fatalf("first approve: %v", err)
	}
	if _, err := db.store.ApprovePairRequest(ctx, code, "", now.Add(2*time.Minute)); !errors.Is(err, ErrPairCodeUsed) {
		t.Errorf("second approve error = %v, want ErrPairCodeUsed", err)
	}
}

func TestPairPendingLimitAndCleanup(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	for i := 0; i < MaxPendingPairRequests; i++ {
		createPairRequest(t, db, now, "laptop", "laptop")
	}
	id, err := NewPairRequestID()
	if err != nil {
		t.Fatalf("NewPairRequestID: %v", err)
	}
	code, err := NewPairCode()
	if err != nil {
		t.Fatalf("NewPairCode: %v", err)
	}
	_, secretHash, err := NewPairSecret()
	if err != nil {
		t.Fatalf("NewPairSecret: %v", err)
	}
	err = db.store.CreatePairRequest(ctx, NewPairRequest{
		ID: id, Code: code, Name: "laptop", Machine: "laptop",
		SecretHash: secretHash, CreatedAt: now, ExpiresAt: now.Add(PairRequestTTL),
	})
	if !errors.Is(err, ErrTooManyPending) {
		t.Fatalf("21st create error = %v, want ErrTooManyPending", err)
	}

	// Expiring every pending request lets the next create succeed, because
	// expired requests are cleaned up before the limit is checked.
	if _, err := db.store.pool.Exec(ctx, `UPDATE pair_requests SET expires_at = $1`, now.Add(-time.Minute)); err != nil {
		t.Fatalf("expire requests: %v", err)
	}
	if err := db.store.CreatePairRequest(ctx, NewPairRequest{
		ID: id, Code: code, Name: "laptop", Machine: "laptop",
		SecretHash: secretHash, CreatedAt: now, ExpiresAt: now.Add(PairRequestTTL),
	}); err != nil {
		t.Fatalf("create after expiry cleanup: %v", err)
	}
	var count int
	if err := db.store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM pair_requests`).Scan(&count); err != nil {
		t.Fatalf("count pair requests: %v", err)
	}
	if count != 1 {
		t.Errorf("pair_requests count = %d, want 1 after cleanup", count)
	}
}

// TestPairCollectNameAlreadyTaken exercises the defensive 409 path. Approval
// now rejects a taken name, so this test marks a request approved directly,
// simulating a request approved before the name check existed (or a race that
// slipped past it).
func TestPairCollectNameAlreadyTaken(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	collectMachine(t, db, now, "laptop", "laptop")

	id, code, secret := createPairRequest(t, db, now.Add(time.Minute), "laptop", "laptop")
	if _, err := db.store.pool.Exec(ctx,
		`UPDATE pair_requests SET approved_at = $2 WHERE code = $1`, code, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("mark request approved directly: %v", err)
	}
	_, err := db.store.PollPairRequest(ctx, id, HashSecret(secret), now.Add(3*time.Minute))
	if !errors.Is(err, ErrMachineNameTaken) {
		t.Fatalf("poll error = %v, want ErrMachineNameTaken", err)
	}
	// The request was not collected, so a retry still reports the same problem.
	if _, err := db.store.PollPairRequest(ctx, id, HashSecret(secret), now.Add(4*time.Minute)); !errors.Is(err, ErrMachineNameTaken) {
		t.Errorf("second poll error = %v, want ErrMachineNameTaken", err)
	}
}

func TestPairNameReusableAfterRevoke(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	oldMachine, oldToken := collectMachine(t, db, now, "laptop", "laptop")
	if err := db.store.RevokeMachine(ctx, "laptop", now.Add(time.Minute)); err != nil {
		t.Fatalf("RevokeMachine: %v", err)
	}
	if _, err := db.store.MachineByTokenHash(ctx, HashToken(oldToken)); !errors.Is(err, ErrMachineRevoked) {
		t.Fatalf("old token error = %v, want ErrMachineRevoked", err)
	}

	// The revoked machine's name is free for a new pairing.
	newMachine, newToken := collectMachine(t, db, now.Add(2*time.Minute), "laptop", "laptop")
	if newMachine.ID == oldMachine.ID {
		t.Error("re-pair reused the revoked machine row")
	}
	if _, err := db.store.MachineByTokenHash(ctx, HashToken(newToken)); err != nil {
		t.Fatalf("new token lookup: %v", err)
	}
	var active int
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM machines WHERE name = 'laptop' AND revoked_at IS NULL`).Scan(&active); err != nil {
		t.Fatalf("count active laptops: %v", err)
	}
	if active != 1 {
		t.Errorf("active machines named laptop = %d, want 1", active)
	}
}

func TestApproveNameTakenFailsAndLeavesPending(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	collectMachine(t, db, now, "laptop", "laptop") // active machine named laptop

	id, code, secret := createPairRequest(t, db, now.Add(time.Minute), "laptop", "laptop")
	_, err := db.store.ApprovePairRequest(ctx, code, "", now.Add(2*time.Minute))
	var inUse *NameInUseError
	if !errors.As(err, &inUse) || !inUse.Active {
		t.Fatalf("approve error = %v, want an active NameInUseError", err)
	}
	if !strings.Contains(err.Error(), "revoke it or approve with --name") {
		t.Errorf("error = %q, want a clear remedy", err)
	}

	// The rejected approval must leave the request pending.
	pending, err := db.store.ListPendingPairRequests(ctx, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("ListPendingPairRequests: %v", err)
	}
	found := false
	for _, pr := range pending {
		if pr.ID == id {
			found = true
		}
	}
	if !found {
		t.Error("request is no longer pending after a rejected approval")
	}

	// --name resolves the clash.
	if _, err := db.store.ApprovePairRequest(ctx, code, "laptop-2", now.Add(4*time.Minute)); err != nil {
		t.Fatalf("approve with --name: %v", err)
	}
	result, err := db.store.PollPairRequest(ctx, id, HashSecret(secret), now.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("PollPairRequest: %v", err)
	}
	if result.Name != "laptop-2" {
		t.Errorf("name = %q, want %q", result.Name, "laptop-2")
	}
}

func TestApproveNameReservedByApprovedRequest(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	_, codeA, _ := createPairRequest(t, db, now, "laptop", "laptop")
	_, codeB, _ := createPairRequest(t, db, now, "laptop", "laptop")
	if _, err := db.store.ApprovePairRequest(ctx, codeA, "", now.Add(time.Minute)); err != nil {
		t.Fatalf("first approval: %v", err)
	}

	_, err := db.store.ApprovePairRequest(ctx, codeB, "", now.Add(2*time.Minute))
	var inUse *NameInUseError
	if !errors.As(err, &inUse) || inUse.Active {
		t.Fatalf("second approval error = %v, want a reserved-name NameInUseError", err)
	}
	var approved int
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM pair_requests WHERE approved_at IS NOT NULL`).Scan(&approved); err != nil {
		t.Fatalf("count approved requests: %v", err)
	}
	if approved != 1 {
		t.Errorf("approved requests = %d, want 1", approved)
	}
}

func TestApproveRacingSameName(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	_, codeA, _ := createPairRequest(t, db, now, "laptop", "laptop")
	_, codeB, _ := createPairRequest(t, db, now, "laptop", "laptop")

	type result struct {
		code string
		err  error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for _, code := range []string{codeA, codeB} {
		go func(code string) {
			defer wg.Done()
			_, err := db.store.ApprovePairRequest(ctx, code, "", now.Add(time.Minute))
			results <- result{code: code, err: err}
		}(code)
	}
	wg.Wait()
	close(results)

	approved, rejected := 0, 0
	for r := range results {
		if r.err == nil {
			approved++
			continue
		}
		var inUse *NameInUseError
		if !errors.As(r.err, &inUse) {
			t.Errorf("racing approval %s error = %v, want NameInUseError", r.code, r.err)
		}
		rejected++
	}
	if approved != 1 || rejected != 1 {
		t.Errorf("racing approvals: %d approved, %d rejected; want 1 and 1", approved, rejected)
	}
	var approvedCount int
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM pair_requests WHERE approved_at IS NOT NULL`).Scan(&approvedCount); err != nil {
		t.Fatalf("count approved requests: %v", err)
	}
	if approvedCount != 1 {
		t.Errorf("approved requests = %d, want 1", approvedCount)
	}
}

func TestMachineRevokeAndList(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	m, token := collectMachine(t, db, now, "laptop", "laptop")

	if _, err := db.store.MachineByTokenHash(ctx, HashToken(token)); err != nil {
		t.Fatalf("lookup before revoke: %v", err)
	}
	if err := db.store.RevokeMachine(ctx, "laptop", now.Add(time.Minute)); err != nil {
		t.Fatalf("RevokeMachine: %v", err)
	}
	if _, err := db.store.MachineByTokenHash(ctx, HashToken(token)); !errors.Is(err, ErrMachineRevoked) {
		t.Errorf("lookup after revoke error = %v, want ErrMachineRevoked", err)
	}
	// Revoking again is a no-op.
	if err := db.store.RevokeMachine(ctx, "laptop", now.Add(2*time.Minute)); err != nil {
		t.Errorf("second RevokeMachine: %v", err)
	}
	if err := db.store.RevokeMachine(ctx, "no-such-machine", now); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("revoke unknown error = %v, want ErrMachineNotFound", err)
	}

	machines, err := db.store.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	if len(machines) != 1 {
		t.Fatalf("ListMachines returned %d machines, want 1", len(machines))
	}
	if machines[0].ID != m.ID || machines[0].Name != "laptop" || machines[0].Machine != "laptop" {
		t.Errorf("machine = %+v, want the collected laptop", machines[0])
	}
	if machines[0].RevokedAt == nil {
		t.Error("revoked_at is nil after revocation")
	}
}

func TestMachineTokenLookupUnknown(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.store.MachineByTokenHash(context.Background(), HashToken("cru_mt_unknown")); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("unknown token error = %v, want ErrMachineNotFound", err)
	}
}

func TestTouchMachineAtMostOnceAMinute(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	m, _ := collectMachine(t, db, now, "laptop", "laptop")

	lastSeen := func() *time.Time {
		t.Helper()
		var value *time.Time
		if err := db.store.pool.QueryRow(ctx, `SELECT last_seen_at FROM machines WHERE id = $1`, m.ID).Scan(&value); err != nil {
			t.Fatalf("read last_seen_at: %v", err)
		}
		return value
	}

	if err := db.store.TouchMachine(ctx, m.ID, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("first TouchMachine: %v", err)
	}
	first := lastSeen()
	if first == nil || !first.Equal(now.Add(3*time.Minute)) {
		t.Fatalf("last_seen_at = %v, want %v", first, now.Add(3*time.Minute))
	}

	// Thirty seconds later is inside the one-minute window: no update.
	if err := db.store.TouchMachine(ctx, m.ID, now.Add(3*time.Minute+30*time.Second)); err != nil {
		t.Fatalf("second TouchMachine: %v", err)
	}
	if got := lastSeen(); !got.Equal(*first) {
		t.Errorf("last_seen_at changed within a minute: %v, want %v", got, first)
	}

	// Past a minute it updates.
	later := now.Add(5 * time.Minute)
	if err := db.store.TouchMachine(ctx, m.ID, later); err != nil {
		t.Fatalf("third TouchMachine: %v", err)
	}
	if got := lastSeen(); !got.Equal(later) {
		t.Errorf("last_seen_at = %v, want %v", got, later)
	}
}

func TestInsertEventsRecordsPairedMachine(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	m, _ := collectMachine(t, db, now, "laptop", "laptop")

	paired := testEvent(now, map[string]any{"prompt": "paired"})
	unpaired := testEvent(now.Add(time.Millisecond), map[string]any{"prompt": "unpaired"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{paired, unpaired}, m.ID); err != nil {
		t.Fatalf("InsertEvents: %v", err)
	}
	// A later batch with no paired machine leaves the column NULL.
	legacy := testEvent(now.Add(2*time.Millisecond), map[string]any{"prompt": "legacy"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{legacy}, 0); err != nil {
		t.Fatalf("InsertEvents unpaired: %v", err)
	}

	var got int64
	var null bool
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COALESCE(paired_machine_id, 0), paired_machine_id IS NULL FROM events WHERE id = $1`, paired.ID,
	).Scan(&got, &null); err != nil {
		t.Fatalf("read paired event: %v", err)
	}
	if got != m.ID || null {
		t.Errorf("paired_machine_id = %d null=%v, want %d and not null", got, null, m.ID)
	}
	if err := db.store.pool.QueryRow(ctx,
		`SELECT paired_machine_id IS NULL FROM events WHERE id = $1`, legacy.ID,
	).Scan(&null); err != nil {
		t.Fatalf("read legacy event: %v", err)
	}
	if !null {
		t.Error("legacy event has a paired_machine_id, want NULL")
	}
}

func TestNormalizePairCode(t *testing.T) {
	cases := []struct {
		input string
		want  string
		ok    bool
	}{
		{"ABC-DEF", "ABC-DEF", true},
		{"abc-def", "ABC-DEF", true},
		{"abcdef", "ABC-DEF", true},
		{"  ABC DEF  ", "ABC-DEF", true},
		{"ABC-DE", "", false},
		{"ABC-DEFG", "", false},
		{"ABC-DE0", "", false}, // 0 is not in the alphabet
		{"ABC-DEI", "", false}, // I is not in the alphabet
		{"ABC-DEO", "", false}, // O is not in the alphabet
		{"ABC-DE1", "", false}, // 1 is not in the alphabet
		{"ABC-DEL", "", false}, // L is not in the alphabet
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizePairCode(tc.input)
		if ok != tc.ok || got != tc.want {
			t.Errorf("NormalizePairCode(%q) = (%q, %v), want (%q, %v)", tc.input, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPairingRandomValues(t *testing.T) {
	code, err := NewPairCode()
	if err != nil {
		t.Fatalf("NewPairCode: %v", err)
	}
	if len(code) != 7 || code[3] != '-' {
		t.Errorf("code = %q, want 7 characters with a dash in the middle", code)
	}
	for _, r := range strings.ReplaceAll(code, "-", "") {
		if !strings.ContainsRune(pairCodeAlphabet, r) {
			t.Errorf("code %q contains %q outside the alphabet", code, r)
		}
	}

	secret, hash, err := NewPairSecret()
	if err != nil {
		t.Fatalf("NewPairSecret: %v", err)
	}
	if len(secret) != 43 {
		t.Errorf("secret length = %d, want 43", len(secret))
	}
	if !bytes.Equal(hash, HashSecret(secret)) {
		t.Error("secret hash does not match")
	}

	token, tokenHash, err := NewMachineToken()
	if err != nil {
		t.Fatalf("NewMachineToken: %v", err)
	}
	if !strings.HasPrefix(token, MachineTokenPrefix) || len(token) != len(MachineTokenPrefix)+43 {
		t.Errorf("token = %q, want %q plus 43 base64url characters", token, MachineTokenPrefix)
	}
	if !bytes.Equal(tokenHash, HashToken(token)) {
		t.Error("token hash does not match")
	}

	id, err := NewPairRequestID()
	if err != nil {
		t.Fatalf("NewPairRequestID: %v", err)
	}
	if len(id) != 22 {
		t.Errorf("request id length = %d, want 22", len(id))
	}
	if strings.ContainsAny(id, "+/=") {
		t.Errorf("request id %q is not URL-safe", id)
	}
}

func TestCreateInternalMachine(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	token, err := db.store.CreateInternalMachine(ctx, "gw", "hub", now)
	if err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	if !strings.HasPrefix(token, MachineTokenPrefix) {
		t.Errorf("token = %q, want prefix %q", token, MachineTokenPrefix)
	}

	// Only the hash is stored.
	var stored []byte
	if err := db.store.pool.QueryRow(ctx,
		`SELECT token_hash FROM machines WHERE name = $1`, "gw").Scan(&stored); err != nil {
		t.Fatalf("read token hash: %v", err)
	}
	if !bytes.Equal(stored, HashToken(token)) {
		t.Error("stored token hash does not match HashToken(token)")
	}
	if bytes.Equal(stored, []byte(token)) {
		t.Error("the machine token was stored in clear")
	}

	m, err := db.store.MachineByTokenHash(ctx, HashToken(token))
	if err != nil {
		t.Fatalf("MachineByTokenHash: %v", err)
	}
	if m.Name != "gw" || m.Machine != "hub" || !m.Internal {
		t.Errorf("machine = %+v, want name gw, machine hub and internal", m)
	}

	// The name is unique among active machines.
	if _, err := db.store.CreateInternalMachine(ctx, "gw", "hub", now); err == nil {
		t.Fatal("CreateInternalMachine accepted a duplicate active name")
	} else {
		var nameErr *NameInUseError
		if !errors.As(err, &nameErr) || !nameErr.Active {
			t.Errorf("duplicate error = %v, want an active NameInUseError", err)
		}
	}

	if _, err := db.store.CreateInternalMachine(ctx, "  ", "hub", now); err == nil {
		t.Error("CreateInternalMachine accepted an empty name")
	}
}

func TestRemoveMachineKeepsEventsWithNullPairing(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	m, _ := collectMachine(t, db, now, "laptop", "laptop")

	// A live machine cannot be removed.
	if err := db.store.RemoveMachine(ctx, m.ID); !errors.Is(err, ErrMachineNotRevoked) {
		t.Fatalf("RemoveMachine(live) = %v, want ErrMachineNotRevoked", err)
	}

	// An internal machine can never be removed, even if revoked.
	if _, err := db.store.CreateInternalMachine(ctx, "gateway", "hub", now); err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	machines, err := db.store.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	var gatewayID int64
	for _, machine := range machines {
		if machine.Name == "gateway" {
			gatewayID = machine.ID
		}
	}
	if err := db.store.RemoveMachine(ctx, gatewayID); !errors.Is(err, ErrMachineInternal) {
		t.Errorf("RemoveMachine(internal) = %v, want ErrMachineInternal", err)
	}

	// Unknown id is not found.
	if err := db.store.RemoveMachine(ctx, 999999); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("RemoveMachine(unknown) = %v, want ErrMachineNotFound", err)
	}

	// Store an event attributed to the machine, revoke it, then remove it.
	ev := testEvent(now, map[string]any{"prompt": "x"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{ev}, m.ID); err != nil {
		t.Fatalf("InsertEvents: %v", err)
	}
	if err := db.store.RevokeMachine(ctx, "laptop", now); err != nil {
		t.Fatalf("RevokeMachine: %v", err)
	}
	if err := db.store.RemoveMachine(ctx, m.ID); err != nil {
		t.Fatalf("RemoveMachine(revoked): %v", err)
	}

	// The machine row is gone.
	machines, err = db.store.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines after remove: %v", err)
	}
	for _, machine := range machines {
		if machine.ID == m.ID {
			t.Errorf("removed machine is still listed: %+v", machine)
		}
	}

	// The past event is kept, with paired_machine_id cleared.
	var count int
	var paired *int64
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM events WHERE id = $1`, ev.ID).Scan(&count); err != nil {
		t.Fatalf("count event: %v", err)
	}
	if count != 1 {
		t.Fatalf("event count after machine removal = %d, want 1", count)
	}
	if err := db.store.pool.QueryRow(ctx,
		`SELECT paired_machine_id FROM events WHERE id = $1`, ev.ID).Scan(&paired); err != nil {
		t.Fatalf("read paired_machine_id: %v", err)
	}
	if paired != nil {
		t.Errorf("paired_machine_id = %d, want NULL after machine removal", *paired)
	}
}
