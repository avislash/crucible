package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Pairing constants. The code alphabet omits look-alike characters (0/O, 1/I/L)
// so a code read from a screen can be typed without ambiguity.
const (
	// PairRequestTTL is how long a pairing request stays usable.
	PairRequestTTL = 10 * time.Minute
	// MaxPendingPairRequests is the most pending requests the hub keeps at once.
	MaxPendingPairRequests = 20
	// MachineTokenPrefix starts every machine token.
	MachineTokenPrefix = "cru_mt_"

	pairCodeAlphabet  = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	pairCodeLength    = 6
	pairIDBytes       = 16
	pairSecretBytes   = 32
	machineTokenBytes = 32

	// pairingLockKey serializes the pending-limit check across hub processes.
	// The ASCII bytes spell "pairing".
	pairingLockKey int64 = 0x70616972696e67
)

// Pairing errors. They are deliberately distinct so the CLI can say exactly
// what is wrong and the API can keep unknown/expired/wrong-secret requests
// indistinguishable.
var (
	ErrTooManyPending      = errors.New("store: too many pending pair requests")
	ErrPairRequestNotFound = errors.New("store: pair request not found")
	ErrPairCodeUnknown     = errors.New("store: unknown pairing code")
	ErrPairCodeExpired     = errors.New("store: pairing code has expired")
	ErrPairCodeUsed        = errors.New("store: pairing code was already used")
	ErrPairCodeDenied      = errors.New("store: pairing code was denied")
	ErrMachineNotFound     = errors.New("store: machine not found")
	ErrMachineRevoked      = errors.New("store: machine is revoked")
	ErrMachineNameTaken    = errors.New("store: machine name is already paired")
	ErrMachineNotRevoked   = errors.New("store: machine is not revoked")
	ErrMachineInternal     = errors.New("store: internal machine cannot be removed")
)

// NameInUseError reports that a display name cannot be used for a new pairing.
// Active is true when an active machine already has the name; it is false when
// another approved-but-uncollected request has reserved it.
type NameInUseError struct {
	Name   string
	Active bool
}

// Error implements error with a message the CLI can show directly.
func (e *NameInUseError) Error() string {
	if e.Active {
		return fmt.Sprintf("a paired machine is already named %q; revoke it or approve with --name", e.Name)
	}
	return fmt.Sprintf("the name %q is already approved for another pairing request; approve with --name", e.Name)
}

// Unwrap makes errors.Is(err, ErrMachineNameTaken) true for both cases.
func (e *NameInUseError) Unwrap() error { return ErrMachineNameTaken }

// PairStatus is what a poll reports about a pairing request.
type PairStatus int

const (
	// PairPending means the request is waiting for approval.
	PairPending PairStatus = iota
	// PairDenied means the hub owner denied the request.
	PairDenied
	// PairApproved means the request was approved and the token was returned.
	PairApproved
)

// NewPairRequest is a pending request as the API creates it. Only the hash of
// the poll secret is stored.
type NewPairRequest struct {
	ID         string
	Code       string
	Name       string
	Machine    string
	SecretHash []byte
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// PairRequest is one pairing request as stored.
type PairRequest struct {
	ID           string
	Code         string
	Name         string
	Machine      string
	CreatedAt    time.Time
	ExpiresAt    time.Time
	ApprovedAt   *time.Time
	DeniedAt     *time.Time
	CollectedAt  *time.Time
	ApprovedName *string
}

// PollResult is the outcome of polling one pairing request. Token and Name are
// set only when Status is PairApproved.
type PollResult struct {
	Status PairStatus
	Token  string
	Name   string
}

// Machine is one paired machine.
type Machine struct {
	ID         int64
	Name       string
	Machine    string
	PairedAt   time.Time
	LastSeenAt *time.Time
	RevokedAt  *time.Time
	// Internal marks a machine that belongs to an internal hub service (for
	// example the gateway) rather than a user's work machine.
	Internal bool
	// AllowedTerminal reports whether a browser may attach to this machine's
	// hosted sessions. It is off until the hub owner allows it.
	AllowedTerminal bool
	// ClientStatus is the latest status report from this machine, or nil when
	// it has not reported one.
	ClientStatus *ClientStatus
}

// NewPairRequestID returns a random URL-safe request ID.
func NewPairRequestID() (string, error) {
	var buf [pairIDBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("store: generate pair request id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// NewPairCode returns a random pairing code shown as "XXX-XXX".
func NewPairCode() (string, error) {
	code := make([]byte, pairCodeLength)
	for i := range code {
		index, err := randomIndex(len(pairCodeAlphabet))
		if err != nil {
			return "", fmt.Errorf("store: generate pairing code: %w", err)
		}
		code[i] = pairCodeAlphabet[index]
	}
	return string(code[:3]) + "-" + string(code[3:]), nil
}

// NewPairSecret returns a random poll secret and its SHA-256 hash.
func NewPairSecret() (secret string, hash []byte, err error) {
	var buf [pairSecretBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", nil, fmt.Errorf("store: generate pair secret: %w", err)
	}
	secret = base64.RawURLEncoding.EncodeToString(buf[:])
	return secret, HashSecret(secret), nil
}

// NewMachineToken returns a random machine token and its SHA-256 hash.
func NewMachineToken() (token string, hash []byte, err error) {
	var buf [machineTokenBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", nil, fmt.Errorf("store: generate machine token: %w", err)
	}
	token = MachineTokenPrefix + base64.RawURLEncoding.EncodeToString(buf[:])
	return token, HashToken(token), nil
}

// HashSecret returns the SHA-256 hash the hub stores for a poll secret.
func HashSecret(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// HashToken returns the SHA-256 hash the hub stores for a machine token.
func HashToken(token string) []byte {
	return HashSecret(token)
}

// NormalizePairCode accepts a code typed with any case and with or without the
// dash (or spaces) and returns the stored "XXX-XXX" form. It reports false for
// anything that is not a six-character code from the alphabet.
func NormalizePairCode(input string) (string, bool) {
	normalized := strings.ToUpper(strings.TrimSpace(input))
	normalized = strings.ReplaceAll(normalized, "-", "")
	normalized = strings.ReplaceAll(normalized, " ", "")
	if len(normalized) != pairCodeLength {
		return "", false
	}
	for i := 0; i < len(normalized); i++ {
		if !strings.ContainsRune(pairCodeAlphabet, rune(normalized[i])) {
			return "", false
		}
	}
	return normalized[:3] + "-" + normalized[3:], true
}

// randomIndex returns a uniformly distributed index in [0, n) from crypto/rand.
// Rejection sampling avoids modulo bias.
func randomIndex(n int) (int, error) {
	if n <= 0 || n > 256 {
		return 0, errors.New("store: random index out of range")
	}
	limit := 256 - (256 % n)
	var buf [1]byte
	for {
		if _, err := rand.Read(buf[:]); err != nil {
			return 0, err
		}
		if int(buf[0]) < limit {
			return int(buf[0]) % n, nil
		}
	}
}

// CreatePairRequest stores a pending request. It removes expired requests
// first, then refuses with ErrTooManyPending when MaxPendingPairRequests are
// already waiting. A transaction-scoped advisory lock makes the limit hold even
// when several hub processes create requests at once.
func (p *Postgres) CreatePairRequest(ctx context.Context, req NewPairRequest) error {
	now := req.CreatedAt
	if now.IsZero() {
		now = time.Now()
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin pair request: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, pairingLockKey); err != nil {
		return fmt.Errorf("store: lock pair requests: %w", err)
	}
	// Expired requests no longer count toward the pending limit.
	if _, err := tx.Exec(ctx, `DELETE FROM pair_requests WHERE expires_at <= $1`, now); err != nil {
		return fmt.Errorf("store: clean up expired pair requests: %w", err)
	}
	var pending int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM pair_requests
		WHERE approved_at IS NULL AND denied_at IS NULL AND collected_at IS NULL
		  AND expires_at > $1`, now).Scan(&pending); err != nil {
		return fmt.Errorf("store: count pending pair requests: %w", err)
	}
	if pending >= MaxPendingPairRequests {
		return ErrTooManyPending
	}
	if _, err := tx.Exec(ctx, `INSERT INTO pair_requests
		(id, code, name, machine, secret_hash, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		req.ID, req.Code, req.Name, req.Machine, req.SecretHash, now, req.ExpiresAt); err != nil {
		return fmt.Errorf("store: insert pair request: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit pair request: %w", err)
	}
	return nil
}

// ApprovePairRequest approves the pending request with the given code and
// returns it. The code is normalized, so case and the dash do not matter. It
// reports a distinct error for an unknown, expired, already-used or denied
// code.
func (p *Postgres) ApprovePairRequest(ctx context.Context, code, approvedName string, now time.Time) (PairRequest, error) {
	normalized, ok := NormalizePairCode(code)
	if !ok {
		return PairRequest{}, ErrPairCodeUnknown
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return PairRequest{}, fmt.Errorf("store: begin approve pair request: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	req, err := readPairRequestByCode(ctx, tx, normalized)
	if err != nil {
		return PairRequest{}, err
	}
	if err := checkPendingPairRequest(req, now); err != nil {
		return PairRequest{}, err
	}
	// Expired approved requests must not keep a name reserved. The current
	// request is not expired (checked above), so it is safe to remove the rest.
	if _, err := tx.Exec(ctx,
		`DELETE FROM pair_requests WHERE expires_at <= $1 AND id <> $2`, now, req.ID); err != nil {
		return PairRequest{}, fmt.Errorf("store: clean up expired pair requests: %w", err)
	}

	name := req.Name
	if approvedName != "" {
		name = approvedName
	}
	// Serialize approvals for this name, then check it inside the same
	// transaction so two racing approvals cannot both reserve it. The partial
	// unique index pair_requests_reserved_name is the database-level guard.
	if err := lockPairingName(ctx, tx, name); err != nil {
		return PairRequest{}, err
	}
	if err := checkNameAvailable(ctx, tx, req.ID, name, now); err != nil {
		return PairRequest{}, err
	}

	var approved *string
	if approvedName != "" {
		approved = &approvedName
	}
	if _, err := tx.Exec(ctx,
		`UPDATE pair_requests SET approved_at = $2, approved_name = $3 WHERE id = $1`,
		req.ID, now, approved); err != nil {
		if isUniqueViolation(err, "pair_requests_reserved_name") {
			return PairRequest{}, &NameInUseError{Name: name, Active: false}
		}
		return PairRequest{}, fmt.Errorf("store: approve pair request: %w", err)
	}
	req.ApprovedAt = &now
	req.ApprovedName = approved
	if err := tx.Commit(ctx); err != nil {
		return PairRequest{}, fmt.Errorf("store: commit pair request approval: %w", err)
	}
	return req, nil
}

// DenyPairRequest denies the pending request with the given code.
func (p *Postgres) DenyPairRequest(ctx context.Context, code string, now time.Time) (PairRequest, error) {
	normalized, ok := NormalizePairCode(code)
	if !ok {
		return PairRequest{}, ErrPairCodeUnknown
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return PairRequest{}, fmt.Errorf("store: begin deny pair request: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	req, err := readPairRequestByCode(ctx, tx, normalized)
	if err != nil {
		return PairRequest{}, err
	}
	if err := checkPendingPairRequest(req, now); err != nil {
		return PairRequest{}, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE pair_requests SET denied_at = $2 WHERE id = $1`, req.ID, now); err != nil {
		return PairRequest{}, fmt.Errorf("store: deny pair request: %w", err)
	}
	req.DeniedAt = &now
	if err := tx.Commit(ctx); err != nil {
		return PairRequest{}, fmt.Errorf("store: commit pair request denial: %w", err)
	}
	return req, nil
}

// PollPairRequest reports a request's status. When the request is approved and
// has not been collected, it creates the paired machine, stores only the token
// hash, marks the request collected, and returns the token. A second poll
// returns ErrPairRequestNotFound, as do an unknown id, a wrong secret and an
// expired request.
func (p *Postgres) PollPairRequest(ctx context.Context, id string, secretHash []byte, now time.Time) (PollResult, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return PollResult{}, fmt.Errorf("store: begin pair poll: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var (
		req          PairRequest
		storedSecret []byte
	)
	err = tx.QueryRow(ctx, `SELECT id, code, name, machine, secret_hash, created_at,
		expires_at, approved_at, denied_at, collected_at, approved_name
		FROM pair_requests WHERE id = $1 FOR UPDATE`, id).Scan(
		&req.ID, &req.Code, &req.Name, &req.Machine, &storedSecret, &req.CreatedAt,
		&req.ExpiresAt, &req.ApprovedAt, &req.DeniedAt, &req.CollectedAt, &req.ApprovedName)
	if errors.Is(err, pgx.ErrNoRows) {
		return PollResult{}, ErrPairRequestNotFound
	}
	if err != nil {
		return PollResult{}, fmt.Errorf("store: read pair request: %w", err)
	}
	// An unknown id and a wrong secret both return the same error; compare the
	// hashes in constant time so a caller cannot distinguish them.
	if subtle.ConstantTimeCompare(storedSecret, secretHash) != 1 {
		return PollResult{}, ErrPairRequestNotFound
	}
	if !now.Before(req.ExpiresAt) || req.CollectedAt != nil {
		return PollResult{}, ErrPairRequestNotFound
	}
	if req.DeniedAt != nil {
		return PollResult{Status: PairDenied}, nil
	}
	if req.ApprovedAt == nil {
		return PollResult{Status: PairPending}, nil
	}

	name := req.Name
	if req.ApprovedName != nil {
		name = *req.ApprovedName
	}
	token, tokenHash, err := NewMachineToken()
	if err != nil {
		return PollResult{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO machines (name, machine, token_hash, paired_at)
		VALUES ($1, $2, $3, $4)`, name, req.Machine, tokenHash, now); err != nil {
		if isUniqueViolation(err, "machines_name_active") {
			return PollResult{}, ErrMachineNameTaken
		}
		return PollResult{}, fmt.Errorf("store: insert paired machine: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE pair_requests SET collected_at = $2 WHERE id = $1`, req.ID, now); err != nil {
		return PollResult{}, fmt.Errorf("store: mark pair request collected: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return PollResult{}, fmt.Errorf("store: commit pair request collection: %w", err)
	}
	return PollResult{Status: PairApproved, Token: token, Name: name}, nil
}

// ListPendingPairRequests returns requests that are waiting for approval, oldest
// first. Expired, approved, denied and collected requests are not included.
func (p *Postgres) ListPendingPairRequests(ctx context.Context, now time.Time) ([]PairRequest, error) {
	rows, err := p.pool.Query(ctx, `SELECT id, code, name, machine, created_at,
		expires_at, approved_at, denied_at, collected_at, approved_name
		FROM pair_requests
		WHERE approved_at IS NULL AND denied_at IS NULL AND collected_at IS NULL
		  AND expires_at > $1
		ORDER BY created_at`, now)
	if err != nil {
		return nil, fmt.Errorf("store: list pending pair requests: %w", err)
	}
	defer rows.Close()

	var requests []PairRequest
	for rows.Next() {
		var req PairRequest
		if err := rows.Scan(&req.ID, &req.Code, &req.Name, &req.Machine, &req.CreatedAt,
			&req.ExpiresAt, &req.ApprovedAt, &req.DeniedAt, &req.CollectedAt, &req.ApprovedName); err != nil {
			return nil, fmt.Errorf("store: scan pair request: %w", err)
		}
		requests = append(requests, req)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read pair requests: %w", err)
	}
	return requests, nil
}

const machineSelect = `SELECT m.id, m.name, m.machine, m.paired_at, m.last_seen_at,
		m.revoked_at, m.internal, m.allowed_terminal, cs.status, cs.received_at
	FROM machines m
	LEFT JOIN machine_client_status cs ON cs.machine_id = m.id`

// rowScanner is satisfied by pgx.Row and pgx.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanMachine reads one machine row selected with machineSelect.
func scanMachine(row rowScanner) (Machine, error) {
	var (
		m              Machine
		statusText     *string
		statusReceived *time.Time
	)
	if err := row.Scan(&m.ID, &m.Name, &m.Machine, &m.PairedAt, &m.LastSeenAt, &m.RevokedAt, &m.Internal, &m.AllowedTerminal,
		&statusText, &statusReceived); err != nil {
		return Machine{}, err
	}
	if statusText != nil && statusReceived != nil {
		m.ClientStatus = &ClientStatus{
			Status:     json.RawMessage(*statusText),
			ReceivedAt: *statusReceived,
		}
	}
	return m, nil
}

// ListMachines returns every paired machine, ordered by name.
func (p *Postgres) ListMachines(ctx context.Context) ([]Machine, error) {
	rows, err := p.pool.Query(ctx, machineSelect+`
		ORDER BY m.name`)
	if err != nil {
		return nil, fmt.Errorf("store: list machines: %w", err)
	}
	defer rows.Close()

	var machines []Machine
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan machine: %w", err)
		}
		machines = append(machines, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read machines: %w", err)
	}
	return machines, nil
}

// MachineByName returns the live machine with the given name. Revoked rows
// with the same name are ignored while a live machine exists. When no live
// machine has the name, a revoked row with that name is returned so callers
// can tell "revoked" from "unknown"; ErrMachineNotFound means no machine has
// the name.
func (p *Postgres) MachineByName(ctx context.Context, name string) (Machine, error) {
	m, err := scanMachine(p.pool.QueryRow(ctx, machineSelect+`
		WHERE m.name = $1 AND m.revoked_at IS NULL`, name))
	if err == nil {
		return m, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Machine{}, fmt.Errorf("store: read live machine by name: %w", err)
	}

	// No live machine has the name. Return the newest revoked row when one
	// exists so the caller can keep answering "revoked"/"not allowed".
	m, err = scanMachine(p.pool.QueryRow(ctx, machineSelect+`
		WHERE m.name = $1
		ORDER BY m.id DESC
		LIMIT 1`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return Machine{}, ErrMachineNotFound
	}
	if err != nil {
		return Machine{}, fmt.Errorf("store: read machine by name: %w", err)
	}
	return m, nil
}

// RevokeMachine revokes the live machine with the given name at once. Revoked
// rows with the same name are left untouched. Revoking an already revoked
// machine (no live row has the name) is a no-op; an unknown name returns
// ErrMachineNotFound.
func (p *Postgres) RevokeMachine(ctx context.Context, name string, now time.Time) error {
	var id int64
	err := p.pool.QueryRow(ctx,
		`UPDATE machines SET revoked_at = $2
		 WHERE name = $1 AND revoked_at IS NULL RETURNING id`, name, now).Scan(&id)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("store: revoke machine: %w", err)
	}
	var exists bool
	if err := p.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM machines WHERE name = $1)`, name).Scan(&exists); err != nil {
		return fmt.Errorf("store: check machine for revoke: %w", err)
	}
	if !exists {
		return ErrMachineNotFound
	}
	return nil
}

// RemoveMachine deletes a revoked machine row by ID. Past events it sent keep
// their history: the paired_machine_id foreign key is ON DELETE SET NULL.
// Internal machines can never be removed. It returns ErrMachineNotFound for an
// unknown id, ErrMachineInternal for an internal machine and
// ErrMachineNotRevoked for an active machine.
func (p *Postgres) RemoveMachine(ctx context.Context, id int64) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin remove machine transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var (
		revokedAt *time.Time
		internal  bool
	)
	err = tx.QueryRow(ctx, `SELECT revoked_at, internal FROM machines WHERE id = $1 FOR UPDATE`, id).
		Scan(&revokedAt, &internal)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrMachineNotFound
	}
	if err != nil {
		return fmt.Errorf("store: read machine for removal: %w", err)
	}
	if internal {
		return ErrMachineInternal
	}
	if revokedAt == nil {
		return ErrMachineNotRevoked
	}
	if _, err := tx.Exec(ctx, `DELETE FROM machines WHERE id = $1`, id); err != nil {
		return fmt.Errorf("store: remove machine: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit machine removal: %w", err)
	}
	return nil
}

// SetMachineTerminal allows or denies browser terminal access for the named
// active machine. It returns ErrMachineNotFound for an unknown or revoked
// machine.
func (p *Postgres) SetMachineTerminal(ctx context.Context, name string, allowed bool) error {
	var id int64
	err := p.pool.QueryRow(ctx,
		`UPDATE machines SET allowed_terminal = $2
		 WHERE name = $1 AND revoked_at IS NULL RETURNING id`, name, allowed).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrMachineNotFound
	}
	if err != nil {
		return fmt.Errorf("store: set machine terminal access: %w", err)
	}
	return nil
}

// CreateInternalMachine creates an active machine row directly, without a
// pairing request, for an internal service such as the gateway. It returns the
// token exactly once; only its hash is stored. A name already used by an active
// machine returns *NameInUseError.
func (p *Postgres) CreateInternalMachine(ctx context.Context, name, machine string, now time.Time) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("store: machine name is required")
	}
	machine = strings.TrimSpace(machine)
	if machine == "" {
		machine = "hub"
	}
	if now.IsZero() {
		now = time.Now()
	}
	token, tokenHash, err := NewMachineToken()
	if err != nil {
		return "", err
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO machines (name, machine, token_hash, paired_at, internal)
		VALUES ($1, $2, $3, $4, true)`, name, machine, tokenHash, now); err != nil {
		if isUniqueViolation(err, "machines_name_active") {
			return "", &NameInUseError{Name: name, Active: true}
		}
		return "", fmt.Errorf("store: insert internal machine: %w", err)
	}
	return token, nil
}

// MachineByTokenHash returns the machine whose token hash matches. Unknown
// hashes return ErrMachineNotFound; revoked machines return ErrMachineRevoked.
func (p *Postgres) MachineByTokenHash(ctx context.Context, tokenHash []byte) (Machine, error) {
	var (
		m          Machine
		storedHash []byte
	)
	err := p.pool.QueryRow(ctx, `SELECT id, name, machine, paired_at, last_seen_at,
		revoked_at, internal, allowed_terminal, token_hash FROM machines WHERE token_hash = $1`, tokenHash).Scan(
		&m.ID, &m.Name, &m.Machine, &m.PairedAt, &m.LastSeenAt, &m.RevokedAt, &m.Internal, &m.AllowedTerminal, &storedHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return Machine{}, ErrMachineNotFound
	}
	if err != nil {
		return Machine{}, fmt.Errorf("store: read machine by token: %w", err)
	}
	// The query already matched the hash; compare it again in constant time so
	// no Go comparison of secret material exists.
	if subtle.ConstantTimeCompare(storedHash, tokenHash) != 1 {
		return Machine{}, ErrMachineNotFound
	}
	if m.RevokedAt != nil {
		return Machine{}, ErrMachineRevoked
	}
	return m, nil
}

// TouchMachine records that a machine was seen at now. It updates last_seen_at
// at most once a minute per machine.
func (p *Postgres) TouchMachine(ctx context.Context, id int64, now time.Time) error {
	_, err := p.pool.Exec(ctx, `UPDATE machines SET last_seen_at = $2::timestamptz
		WHERE id = $1
		  AND (last_seen_at IS NULL OR last_seen_at < $2::timestamptz - interval '1 minute')`, id, now)
	if err != nil {
		return fmt.Errorf("store: update machine last seen: %w", err)
	}
	return nil
}

// readPairRequestByCode reads and locks a request by its normalized code.
func readPairRequestByCode(ctx context.Context, tx pgx.Tx, code string) (PairRequest, error) {
	var req PairRequest
	err := tx.QueryRow(ctx, `SELECT id, code, name, machine, created_at, expires_at,
		approved_at, denied_at, collected_at, approved_name
		FROM pair_requests WHERE code = $1 FOR UPDATE`, code).Scan(
		&req.ID, &req.Code, &req.Name, &req.Machine, &req.CreatedAt, &req.ExpiresAt,
		&req.ApprovedAt, &req.DeniedAt, &req.CollectedAt, &req.ApprovedName)
	if errors.Is(err, pgx.ErrNoRows) {
		return PairRequest{}, ErrPairCodeUnknown
	}
	if err != nil {
		return PairRequest{}, fmt.Errorf("store: read pair request by code: %w", err)
	}
	return req, nil
}

// checkPendingPairRequest reports why a request cannot be approved or denied.
func checkPendingPairRequest(req PairRequest, now time.Time) error {
	if !now.Before(req.ExpiresAt) {
		return ErrPairCodeExpired
	}
	if req.CollectedAt != nil || req.ApprovedAt != nil {
		return ErrPairCodeUsed
	}
	if req.DeniedAt != nil {
		return ErrPairCodeDenied
	}
	return nil
}

// lockPairingName serializes approvals for one display name so two racing
// approvals cannot both pass checkNameAvailable.
func lockPairingName(ctx context.Context, tx pgx.Tx, name string) error {
	const namespace int32 = 0x70616972 // "pair"
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1, hashtext($2))`, namespace, name); err != nil {
		return fmt.Errorf("store: lock pairing name: %w", err)
	}
	return nil
}

// checkNameAvailable reports why name cannot be used for a new pairing: an
// active machine already has it, or another approved, uncollected, unexpired
// request has reserved it. A revoked machine's name is free.
func checkNameAvailable(ctx context.Context, tx pgx.Tx, requestID, name string, now time.Time) error {
	var active bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM machines WHERE name = $1 AND revoked_at IS NULL)`, name,
	).Scan(&active); err != nil {
		return fmt.Errorf("store: check machine name: %w", err)
	}
	if active {
		return &NameInUseError{Name: name, Active: true}
	}

	var reserved bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pair_requests
		WHERE id <> $1
		  AND approved_at IS NOT NULL
		  AND denied_at IS NULL
		  AND collected_at IS NULL
		  AND expires_at > $2
		  AND COALESCE(approved_name, name) = $3
	)`, requestID, now, name).Scan(&reserved); err != nil {
		return fmt.Errorf("store: check approved pairing name: %w", err)
	}
	if reserved {
		return &NameInUseError{Name: name, Active: false}
	}
	return nil
}

// isUniqueViolation reports whether err is a unique-constraint violation for
// the named constraint (or any unique violation when constraint is empty).
func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23505" && (constraint == "" || pgErr.ConstraintName == constraint)
}
