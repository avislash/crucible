package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCoverageHashPasswordValidation(t *testing.T) {
	for _, iterations := range []int{0, -1} {
		if _, err := hashPassword("synthetic-password", iterations); err == nil {
			t.Errorf("hashPassword(iterations=%d) returned no error", iterations)
		}
	}
	// A positive work factor succeeds.
	encoded, err := hashPassword("synthetic-password", 1)
	if err != nil || !strings.HasPrefix(encoded, passwordHashScheme+"$1$") {
		t.Errorf("hashPassword(1) = (%q, %v)", encoded, err)
	}
}

func TestCoverageAuthValidation(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	if err := db.store.SetUserPassword(ctx, " ", "hash", time.Now()); err == nil {
		t.Error("SetUserPassword accepted an empty username")
	}
	if err := db.store.SetUserPassword(ctx, "alice", "", time.Now()); err == nil {
		t.Error("SetUserPassword accepted an empty password hash")
	}
	if err := db.store.CreateSession(ctx, nil, 1, time.Now(), time.Now().Add(time.Hour)); err == nil {
		t.Error("CreateSession accepted an empty token hash")
	}
}

func TestCoverageDeleteSessionError(t *testing.T) {
	db := newTestDB(t)
	db.store.Close()
	if err := db.store.DeleteSession(context.Background(), HashSessionToken("synthetic")); err == nil {
		t.Error("DeleteSession on a closed pool returned no error")
	}
}

func TestCoverageNameInUseError(t *testing.T) {
	active := &NameInUseError{Name: "laptop", Active: true}
	if msg := active.Error(); !strings.Contains(msg, "paired machine is already named") {
		t.Errorf("active Error() = %q", msg)
	}
	if !errors.Is(active, ErrMachineNameTaken) {
		t.Error("active error does not unwrap to ErrMachineNameTaken")
	}

	reserved := &NameInUseError{Name: "laptop", Active: false}
	if msg := reserved.Error(); !strings.Contains(msg, "already approved for another pairing request") {
		t.Errorf("reserved Error() = %q", msg)
	}
	if !errors.Is(reserved, ErrMachineNameTaken) {
		t.Error("reserved error does not unwrap to ErrMachineNameTaken")
	}
}

func TestCoverageCreatePairRequestErrors(t *testing.T) {
	t.Run("closed pool", func(t *testing.T) {
		db := newTestDB(t)
		db.store.Close()
		if err := db.store.CreatePairRequest(context.Background(), coveragePairRequest(t, "closed")); err == nil {
			t.Error("CreatePairRequest on a closed pool returned no error")
		}
	})

	t.Run("cleanup failure", func(t *testing.T) {
		db := newTestDB(t)
		if _, err := db.store.pool.Exec(context.Background(), `DROP TABLE pair_requests`); err != nil {
			t.Fatalf("drop pair_requests: %v", err)
		}
		if err := db.store.CreatePairRequest(context.Background(), coveragePairRequest(t, "no-table")); err == nil ||
			!strings.Contains(err.Error(), "clean up") {
			t.Errorf("CreatePairRequest(no table) = %v, want a cleanup error", err)
		}
	})

	t.Run("duplicate id", func(t *testing.T) {
		db := newTestDB(t)
		req := coveragePairRequest(t, "duplicate-id")
		if err := db.store.CreatePairRequest(context.Background(), req); err != nil {
			t.Fatalf("first CreatePairRequest: %v", err)
		}
		if err := db.store.CreatePairRequest(context.Background(), req); err == nil ||
			!strings.Contains(err.Error(), "insert pair request") {
			t.Errorf("CreatePairRequest(duplicate id) = %v, want an insert error", err)
		}
	})
}

func coveragePairRequest(t *testing.T, id string) NewPairRequest {
	t.Helper()
	code, err := NewPairCode()
	if err != nil {
		t.Fatalf("NewPairCode: %v", err)
	}
	_, secretHash, err := NewPairSecret()
	if err != nil {
		t.Fatalf("NewPairSecret: %v", err)
	}
	now := time.Now()
	return NewPairRequest{
		ID:         id,
		Code:       code,
		Name:       "coverage-machine",
		Machine:    "coverage-host",
		SecretHash: secretHash,
		CreatedAt:  now,
		ExpiresAt:  now.Add(PairRequestTTL),
	}
}

func TestCoverageDenyPairRequestErrors(t *testing.T) {
	t.Run("closed pool", func(t *testing.T) {
		db := newTestDB(t)
		db.store.Close()
		if _, err := db.store.DenyPairRequest(context.Background(), "ABC-DEF", time.Now()); err == nil {
			t.Error("DenyPairRequest on a closed pool returned no error")
		}
	})

	t.Run("missing table", func(t *testing.T) {
		db := newTestDB(t)
		if _, err := db.store.pool.Exec(context.Background(), `DROP TABLE pair_requests`); err != nil {
			t.Fatalf("drop pair_requests: %v", err)
		}
		if _, err := db.store.DenyPairRequest(context.Background(), "ABC-DEF", time.Now()); err == nil ||
			!strings.Contains(err.Error(), "read pair request by code") {
			t.Errorf("DenyPairRequest(no table) = %v, want a read error", err)
		}
	})

	t.Run("update failure", func(t *testing.T) {
		db := newTestDB(t)
		now := time.Now()
		_, code, _ := createPairRequest(t, db, now, "coverage-deny", "coverage-host")
		const trigger = `CREATE FUNCTION coverage_deny_fail() RETURNS trigger AS $$
			BEGIN RAISE EXCEPTION 'synthetic deny failure'; END; $$ LANGUAGE plpgsql;
			CREATE TRIGGER coverage_deny_fail_trigger BEFORE UPDATE ON pair_requests
			FOR EACH ROW EXECUTE FUNCTION coverage_deny_fail()`
		if _, err := db.store.pool.Exec(context.Background(), trigger); err != nil {
			t.Fatalf("create deny trigger: %v", err)
		}
		if _, err := db.store.DenyPairRequest(context.Background(), code, now); err == nil ||
			!strings.Contains(err.Error(), "deny pair request") {
			t.Errorf("DenyPairRequest(trigger) = %v, want an update error", err)
		}
	})
}

func TestCoverageInsertPayloadBlocksErrors(t *testing.T) {
	t.Run("closed pool", func(t *testing.T) {
		db := newTestDB(t)
		db.store.Close()
		if err := db.store.InsertPayloadBlocks(context.Background(), []PayloadBlock{testBlock(testHash(1), 3)}); err == nil {
			t.Error("InsertPayloadBlocks on a closed pool returned no error")
		}
	})

	t.Run("missing table", func(t *testing.T) {
		db := newTestDB(t)
		if _, err := db.store.pool.Exec(context.Background(), `DROP TABLE payload_blocks`); err != nil {
			t.Fatalf("drop payload_blocks: %v", err)
		}
		if err := db.store.InsertPayloadBlocks(context.Background(), []PayloadBlock{testBlock(testHash(1), 3)}); err == nil ||
			!strings.Contains(err.Error(), "insert payload block") {
			t.Errorf("InsertPayloadBlocks(no table) = %v, want an insert error", err)
		}
	})
}

func TestCoverageApplyMigrationExecError(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	conn, err := db.store.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	if err := db.store.applyMigration(ctx, conn, 999999, []byte("THIS IS NOT SQL")); err == nil ||
		!strings.Contains(err.Error(), "apply migration 999999") {
		t.Errorf("applyMigration(bad SQL) = %v, want an apply error", err)
	}
}

func TestCoverageRedactError(t *testing.T) {
	plain := errors.New("synthetic failure")
	if got := redactError(plain, ""); !errors.Is(got, plain) {
		t.Error("redactError with no URL changed the error")
	}
	if got := redactError(plain, "postgres://user:secret@127.0.0.1/db"); got.Error() != plain.Error() {
		t.Error("redactError without a URL in the message changed the error")
	}

	const databaseURL = "postgres://user:synthetic-db-secret@127.0.0.1:5432/crucible?sslmode=disable" //nolint:gosec // synthetic test value, not a credential.
	err := fmt.Errorf("dial %s failed with password synthetic-db-secret", databaseURL)
	got := redactError(err, databaseURL)
	if strings.Contains(got.Error(), databaseURL) {
		t.Errorf("redacted error still contains the URL: %v", got)
	}
	if strings.Contains(got.Error(), "synthetic-db-secret") {
		t.Errorf("redacted error still contains the password: %v", got)
	}
	if !strings.Contains(got.Error(), "[database URL]") || !strings.Contains(got.Error(), "[password]") {
		t.Errorf("redacted error = %v, want both placeholders", got)
	}

	// An unparsable URL is still replaced as a literal, but there is no
	// password to extract.
	unparsable := "postgres://user:secret@bad host/db" //nolint:gosec // synthetic test value, not a credential.
	err = fmt.Errorf("parse %s", unparsable)
	got = redactError(err, unparsable)
	if strings.Contains(got.Error(), unparsable) {
		t.Errorf("redacted error still contains the unparsable URL: %v", got)
	}
}

func TestCoverageOpenErrors(t *testing.T) {
	ctx := context.Background()

	// An invalid URL fails at parse time.
	if _, err := Open(ctx, "postgres://bad host/db", io.Discard); err == nil {
		t.Error("Open(invalid URL) returned no error")
	}

	// An unreachable database fails at ping time, and the password is redacted.
	const databaseURL = "postgres://user:synthetic-db-secret@127.0.0.1:1/crucible?sslmode=disable&connect_timeout=1" //nolint:gosec // synthetic test value, not a credential.
	shortCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := Open(shortCtx, databaseURL, io.Discard)
	if err == nil {
		t.Fatal("Open(unreachable) returned no error")
	}
	if strings.Contains(err.Error(), "synthetic-db-secret") {
		t.Errorf("Open error contains the password: %v", err)
	}
}

func TestCoverageOpenPoolErrors(t *testing.T) {
	ctx := context.Background()

	// NewWithConfig rejects an invalid pool configuration.
	cfg, err := pgxpool.ParseConfig("postgres://user@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	cfg.MaxConns = 1
	cfg.MinConns = 2
	if _, err := openPool(ctx, cfg, io.Discard, ""); err == nil {
		t.Error("openPool(invalid pool config) returned no error")
	}

	// A reachable config pointing at a closed port fails at ping time.
	cfg, err = pgxpool.ParseConfig("postgres://user:synthetic-db-secret@127.0.0.1:1/db?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := openPool(shortCtx, cfg, io.Discard, cfg.ConnConfig.Host); err == nil {
		t.Error("openPool(unreachable) returned no error")
	}
}

func TestCoverageSetUserPasswordClosedPool(t *testing.T) {
	db := newTestDB(t)
	db.store.Close()
	if err := db.store.SetUserPassword(context.Background(), "alice", "synthetic-hash", time.Now()); err == nil ||
		!strings.Contains(err.Error(), "begin set password") {
		t.Errorf("SetUserPassword(closed pool) = %v, want a begin error", err)
	}
	// The remaining branches (the insert, session delete and commit failures)
	// require a database fault inside the transaction; the validation and
	// success paths are covered by the existing tests.
}

func TestCoverageOpenPoolMigrateError(t *testing.T) {
	databaseURL := testDatabaseURL(t)
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	// A search_path that does not exist makes the migration's CREATE TABLE
	// fail after the pool connects successfully.
	cfg.ConnConfig.RuntimeParams["search_path"] = "crucible_coverage_missing_schema"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := openPool(ctx, cfg, io.Discard, databaseURL); err == nil ||
		!strings.Contains(err.Error(), "schema_migrations") {
		t.Errorf("openPool(missing search_path) = %v, want a migration error", err)
	}
}

func TestCoverageApplyMigrationRecordError(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	conn, err := db.store.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	// The migration drops the version table, so recording the version fails.
	if err := db.store.applyMigration(ctx, conn, 424242, []byte("DROP TABLE schema_migrations")); err == nil ||
		!strings.Contains(err.Error(), "record migration 424242") {
		t.Errorf("applyMigration(record failure) = %v, want a record error", err)
	}
}
