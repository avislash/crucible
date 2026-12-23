package store

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// DefaultPasswordIterations is the PBKDF2-HMAC-SHA256 work factor for
	// password hashes. It follows current OWASP guidance for PBKDF2-SHA256.
	DefaultPasswordIterations = 600_000
	// passwordHashScheme prefixes every stored password hash.
	passwordHashScheme = "pbkdf2-sha256" //nolint:gosec // a hash scheme name, not a credential.
	// passwordSaltBytes is the random salt size.
	passwordSaltBytes = 16
	// passwordKeyBytes is the derived key size (SHA-256 output).
	passwordKeyBytes = 32
	// sessionTokenBytes is the random session token size.
	sessionTokenBytes = 32
)

// Auth errors. They are deliberately distinct so callers can tell an absent
// account from an absent session and from a corrupted hash.
var (
	ErrUserNotFound        = errors.New("store: user not found")
	ErrSessionNotFound     = errors.New("store: session not found")
	ErrInvalidPasswordHash = errors.New("store: invalid password hash")
)

// User is one hub account. PasswordHash is the encoded PBKDF2 value; it is
// never logged or returned to a client.
type User struct {
	ID           int64
	Username     string
	PasswordHash string
}

// HashPassword returns a new encoded password hash using the default work
// factor and a fresh random salt:
//
//	pbkdf2-sha256$<iterations>$<salt base64>$<hash base64>
func HashPassword(password string) (string, error) {
	return hashPassword(password, DefaultPasswordIterations)
}

// hashPassword is HashPassword with an explicit work factor. It exists so
// tests can hash quickly; callers use HashPassword.
func hashPassword(password string, iterations int) (string, error) {
	if iterations <= 0 {
		return "", errors.New("store: password iterations must be positive")
	}
	salt := make([]byte, passwordSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("store: generate password salt: %w", err)
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, iterations, passwordKeyBytes)
	if err != nil {
		return "", fmt.Errorf("store: derive password hash: %w", err)
	}
	return fmt.Sprintf("%s$%d$%s$%s",
		passwordHashScheme,
		iterations,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword reports whether password matches the encoded hash. It reads
// the work factor from the encoding, so hashes written by an older version
// still verify. The comparison is constant time.
func VerifyPassword(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != passwordHashScheme {
		return false, ErrInvalidPasswordHash
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations <= 0 {
		return false, ErrInvalidPasswordHash
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false, ErrInvalidPasswordHash
	}
	want, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false, ErrInvalidPasswordHash
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(want))
	if err != nil {
		return false, ErrInvalidPasswordHash
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// NewSessionToken returns a random opaque session token and its SHA-256 hash.
// The raw token goes in the cookie; only the hash is stored.
func NewSessionToken() (token string, hash []byte, err error) {
	var buf [sessionTokenBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", nil, fmt.Errorf("store: generate session token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(buf[:])
	return token, HashSessionToken(token), nil
}

// HashSessionToken returns the SHA-256 hash the hub stores for a session
// token.
func HashSessionToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// SetUserPassword creates the account if needed, stores passwordHash, and
// revokes every existing session for that user. It is what `crucible server
// reset-login` uses.
func (p *Postgres) SetUserPassword(ctx context.Context, username, passwordHash string, now time.Time) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("store: username is required")
	}
	if passwordHash == "" {
		return errors.New("store: password hash is required")
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin set password: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var userID int64
	if err := tx.QueryRow(ctx, `INSERT INTO users (username, password_hash, created_at, updated_at)
		VALUES ($1, $2, $3, $3)
		ON CONFLICT (username) DO UPDATE
		SET password_hash = EXCLUDED.password_hash, updated_at = EXCLUDED.updated_at
		RETURNING id`, username, passwordHash, now).Scan(&userID); err != nil {
		return fmt.Errorf("store: store password: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("store: revoke sessions: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit set password: %w", err)
	}
	return nil
}

// UserByUsername returns the account with the given name. It returns
// ErrUserNotFound when there is no such account.
func (p *Postgres) UserByUsername(ctx context.Context, username string) (User, error) {
	var u User
	err := p.pool.QueryRow(ctx,
		`SELECT id, username, password_hash FROM users WHERE username = $1`, username).Scan(
		&u.ID, &u.Username, &u.PasswordHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrUserNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("store: read user: %w", err)
	}
	return u, nil
}

// CreateSession stores a session row. Only the token hash is stored.
func (p *Postgres) CreateSession(ctx context.Context, tokenHash []byte, userID int64, createdAt, expiresAt time.Time) error {
	if len(tokenHash) == 0 {
		return errors.New("store: session token hash is required")
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, created_at, expires_at)
		VALUES ($1, $2, $3, $4)`, tokenHash, userID, createdAt, expiresAt); err != nil {
		return fmt.Errorf("store: create session: %w", err)
	}
	return nil
}

// SessionUser returns the user owning the session whose token hash matches,
// provided the session has not expired. It returns ErrSessionNotFound for an
// unknown or expired token.
func (p *Postgres) SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (User, error) {
	var u User
	err := p.pool.QueryRow(ctx, `SELECT u.id, u.username, u.password_hash
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > $2`, tokenHash, now).Scan(
		&u.ID, &u.Username, &u.PasswordHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrSessionNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("store: read session: %w", err)
	}
	return u, nil
}

// DeleteSession removes one session. An unknown token is not an error.
func (p *Postgres) DeleteSession(ctx context.Context, tokenHash []byte) error {
	if _, err := p.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, tokenHash); err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return nil
}

// PurgeExpiredSessions deletes every session whose expiry is at or before now
// and returns how many rows it removed.
func (p *Postgres) PurgeExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	tag, err := p.pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= $1`, now)
	if err != nil {
		return 0, fmt.Errorf("store: purge sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}
