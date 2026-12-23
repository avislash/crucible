package store

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestHashPasswordFormatAndVerify(t *testing.T) {
	const password = "correct horse battery staple" //nolint:gosec // test fixture, not a real credential.
	encoded, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}

	parts := strings.Split(encoded, "$")
	if len(parts) != 4 {
		t.Fatalf("hash = %q, want four $-separated parts", encoded)
	}
	if parts[0] != "pbkdf2-sha256" {
		t.Errorf("scheme = %q, want pbkdf2-sha256", parts[0])
	}
	if parts[1] != "600000" {
		t.Errorf("iterations = %q, want 600000", parts[1])
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode salt: %v", err)
	}
	if len(salt) != 16 {
		t.Errorf("salt length = %d, want 16", len(salt))
	}
	key, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		t.Fatalf("decode hash: %v", err)
	}
	if len(key) != 32 {
		t.Errorf("hash length = %d, want 32", len(key))
	}

	ok, err := VerifyPassword(password, encoded)
	if err != nil || !ok {
		t.Errorf("VerifyPassword(correct) = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = VerifyPassword("wrong password", encoded)
	if err != nil {
		t.Fatalf("VerifyPassword(wrong): %v", err)
	}
	if ok {
		t.Error("VerifyPassword accepted a wrong password")
	}

	// Two hashes of the same password use different salts.
	other, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword (second): %v", err)
	}
	if other == encoded {
		t.Error("two hashes of the same password are identical; the salt is not random")
	}
}

func TestVerifyPasswordRejectsMalformedHashes(t *testing.T) {
	for _, encoded := range []string{
		"",
		"pbkdf2-sha256",
		"pbkdf2-sha256$600000$onlythree",
		"pbkdf2-sha256$0$c2FsdA==$aGFzaA==",
		"pbkdf2-sha256$abc$c2FsdA==$aGFzaA==",
		"scrypt$600000$c2FsdA==$aGFzaA==",
		"pbkdf2-sha256$1000$!!!$aGFzaA==",
		"pbkdf2-sha256$1000$c2FsdA==$!!!",
	} {
		if _, err := VerifyPassword("x", encoded); !errors.Is(err, ErrInvalidPasswordHash) {
			t.Errorf("VerifyPassword(%q) error = %v, want ErrInvalidPasswordHash", encoded, err)
		}
	}
}

func TestHashPasswordWithIterations(t *testing.T) {
	// A low work factor keeps the test quick while exercising the encoding
	// path; production always uses DefaultPasswordIterations.
	encoded, err := hashPassword("quick", 1000)
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	if !strings.HasPrefix(encoded, "pbkdf2-sha256$1000$") {
		t.Errorf("hash = %q, want the 1000-iteration prefix", encoded)
	}
	ok, err := VerifyPassword("quick", encoded)
	if err != nil || !ok {
		t.Errorf("VerifyPassword = (%v, %v), want (true, nil)", ok, err)
	}
}

func TestNewSessionTokenIsRandomAndHashed(t *testing.T) {
	token, hash, err := NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken: %v", err)
	}
	if token == "" {
		t.Error("token is empty")
	}
	if len(hash) != 32 {
		t.Errorf("hash length = %d, want 32", len(hash))
	}
	if got := HashSessionToken(token); string(got) != string(hash) {
		t.Error("HashSessionToken does not match NewSessionToken's hash")
	}
	other, _, err := NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken (second): %v", err)
	}
	if other == token {
		t.Error("two session tokens are identical")
	}
}

func TestSetUserPasswordAndSessions(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	hash, err := HashPassword("first-password-123") //nolint:gosec // test fixture.
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := db.store.SetUserPassword(ctx, "admin", hash, now); err != nil {
		t.Fatalf("SetUserPassword: %v", err)
	}
	user, err := db.store.UserByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if user.Username != "admin" || user.PasswordHash != hash {
		t.Errorf("user = %+v, want admin with the stored hash", user)
	}
	if _, err := db.store.UserByUsername(ctx, "nobody"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("UserByUsername(unknown) = %v, want ErrUserNotFound", err)
	}

	_, tokenHash, err := NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken: %v", err)
	}
	if err := db.store.CreateSession(ctx, tokenHash, user.ID, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	got, err := db.store.SessionUser(ctx, tokenHash, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("SessionUser: %v", err)
	}
	if got.ID != user.ID {
		t.Errorf("SessionUser ID = %d, want %d", got.ID, user.ID)
	}
	if _, err := db.store.SessionUser(ctx, tokenHash, now.Add(2*time.Hour)); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("SessionUser after expiry = %v, want ErrSessionNotFound", err)
	}

	// reset-login (SetUserPassword) revokes every session.
	if err := db.store.SetUserPassword(ctx, "admin", hash, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("SetUserPassword (reset): %v", err)
	}
	if _, err := db.store.SessionUser(ctx, tokenHash, now.Add(4*time.Minute)); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("SessionUser after reset = %v, want ErrSessionNotFound", err)
	}

	// DeleteSession removes a row; an unknown token is not an error.
	_, secondHash, err := NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken (second): %v", err)
	}
	if err := db.store.CreateSession(ctx, secondHash, user.ID, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession (second): %v", err)
	}
	if err := db.store.DeleteSession(ctx, secondHash); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if err := db.store.DeleteSession(ctx, secondHash); err != nil {
		t.Errorf("DeleteSession of an absent token: %v", err)
	}

	// PurgeExpiredSessions removes only expired rows.
	_, expiredHash, err := NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken (expired): %v", err)
	}
	_, liveHash, err := NewSessionToken()
	if err != nil {
		t.Fatalf("NewSessionToken (live): %v", err)
	}
	if err := db.store.CreateSession(ctx, expiredHash, user.ID, now, now.Add(time.Minute)); err != nil {
		t.Fatalf("CreateSession (expired): %v", err)
	}
	if err := db.store.CreateSession(ctx, liveHash, user.ID, now, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession (live): %v", err)
	}
	removed, err := db.store.PurgeExpiredSessions(ctx, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("PurgeExpiredSessions: %v", err)
	}
	if removed != 1 {
		t.Errorf("PurgeExpiredSessions removed %d, want 1", removed)
	}
	if _, err := db.store.SessionUser(ctx, liveHash, now.Add(2*time.Minute)); err != nil {
		t.Errorf("live session was purged: %v", err)
	}
}
