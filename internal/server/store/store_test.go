package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/hubkey"
)

const testSession = "cs_0123456789abcdef"

// testDB is a store bound to a schema created for one test.
type testDB struct {
	store  *Postgres
	url    string
	schema string
	key    *hubkey.PayloadKey
}

func newStoreTestKey(t *testing.T) *hubkey.PayloadKey {
	t.Helper()
	raw := make([]byte, hubkey.PayloadKeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate event key: %v", err)
	}
	key, err := hubkey.NewPayloadKey(raw)
	if err != nil {
		t.Fatalf("NewPayloadKey: %v", err)
	}
	return key
}

func testDatabaseURL(t *testing.T) string {
	t.Helper()
	databaseURL := os.Getenv("CRUCIBLE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CRUCIBLE_TEST_DATABASE_URL is not set; skipping PostgreSQL store tests")
	}
	return databaseURL
}

// createTestSchema creates a fresh schema and schedules its removal. Each test
// gets its own schema, so tests never see one another's rows and never touch
// the public schema.
func createTestSchema(t *testing.T) (databaseURL, schema string) {
	t.Helper()
	databaseURL = testDatabaseURL(t)
	schema = fmt.Sprintf("crucible_test_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()

	ctx := context.Background()
	admin, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to CRUCIBLE_TEST_DATABASE_URL: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("create test schema: %v", err)
	}
	_ = admin.Close(ctx)

	t.Cleanup(func() {
		conn, err := pgx.Connect(context.Background(), databaseURL)
		if err != nil {
			t.Logf("cleanup: connect: %v", err)
			return
		}
		defer func() { _ = conn.Close(context.Background()) }()
		if _, err := conn.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			t.Logf("cleanup: drop schema: %v", err)
		}
	})
	return databaseURL, schema
}

func openTestPool(t *testing.T, databaseURL, schema string) *Postgres {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	p, err := openPool(context.Background(), cfg, io.Discard, databaseURL)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	return p
}

func newTestDB(t *testing.T) *testDB {
	t.Helper()
	databaseURL, schema := createTestSchema(t)
	p := openTestPool(t, databaseURL, schema)
	t.Cleanup(p.Close)
	key := newStoreTestKey(t)
	p.SetEventKey(key)
	return &testDB{store: p, url: databaseURL, schema: schema, key: key}
}

// reopen opens a second store on the same schema, as a restarting hub process
// would.
func (db *testDB) reopen(t *testing.T) *Postgres {
	t.Helper()
	p := openTestPool(t, db.url, db.schema)
	t.Cleanup(p.Close)
	p.SetEventKey(db.key)
	return p
}

// decryptStoredEvent opens one stored row's sealed content.
func (db *testDB) decryptStoredEvent(t *testing.T, id string) event.Event {
	t.Helper()
	var content []byte
	if err := db.store.pool.QueryRow(context.Background(),
		`SELECT content FROM events WHERE id = $1`, id).Scan(&content); err != nil {
		t.Fatalf("read event content %s: %v", id, err)
	}
	plain, err := db.key.OpenEventContent(id, content)
	if err != nil {
		t.Fatalf("open event content %s: %v", id, err)
	}
	var ev event.Event
	if err := json.Unmarshal(plain, &ev); err != nil {
		t.Fatalf("decode event content %s: %v", id, err)
	}
	return ev
}

func testEvent(ts time.Time, data map[string]any) event.Event {
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(ts),
		Machine: "laptop",
		Session: testSession,
		Harness: "claude-code",
		Kind:    event.KindPrompt,
		Source:  "claude",
		Target:  "shell",
		Data:    data,
	}
}

func countEvents(t *testing.T, p *Postgres) int {
	t.Helper()
	var n int
	if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM events`).Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

func TestMigrationsRunTwice(t *testing.T) {
	db := newTestDB(t)
	// The first Open applied migrations 1 through 12. A second Open must find
	// them recorded and do nothing.
	p2 := db.reopen(t)

	var versions int
	if err := p2.pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM schema_migrations`).Scan(&versions); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if versions != 12 {
		t.Errorf("schema_migrations has %d rows, want 12", versions)
	}

	var exists bool
	if err := p2.pool.QueryRow(context.Background(),
		`SELECT to_regclass('events') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("check events table: %v", err)
	}
	if !exists {
		t.Error("events table does not exist")
	}

	// Migration 0002 added seq as an identity column with a unique index.
	var identity string
	if err := p2.pool.QueryRow(context.Background(),
		`SELECT is_identity FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = 'events' AND column_name = 'seq'`,
	).Scan(&identity); err != nil {
		t.Fatalf("check seq identity: %v", err)
	}
	if identity != "YES" {
		t.Errorf("events.seq is_identity = %q, want YES", identity)
	}

	var unique bool
	if err := p2.pool.QueryRow(context.Background(),
		`SELECT i.indisunique FROM pg_index i
		 JOIN pg_class c ON c.oid = i.indexrelid
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE c.relname = 'events_seq' AND n.nspname = current_schema()`,
	).Scan(&unique); err != nil {
		t.Fatalf("check seq index: %v", err)
	}
	if !unique {
		t.Error("events_seq is not a unique index")
	}
}

// TestMigration0003PairingSchema checks the pairing tables and the event
// attribution column created by migration 0003.
func TestMigration0003PairingSchema(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	for _, table := range []string{"machines", "pair_requests"} {
		var exists bool
		if err := db.store.pool.QueryRow(ctx,
			`SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if !exists {
			t.Errorf("table %s does not exist", table)
		}
	}

	// machines columns: id is an identity primary key, and name and token_hash
	// are unique.
	var identity string
	if err := db.store.pool.QueryRow(ctx,
		`SELECT is_identity FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = 'machines' AND column_name = 'id'`,
	).Scan(&identity); err != nil {
		t.Fatalf("check machines.id identity: %v", err)
	}
	if identity != "YES" {
		t.Errorf("machines.id is_identity = %q, want YES", identity)
	}

	for _, tc := range []struct {
		table, column string
		partial       bool
	}{
		// machines.name is unique only among active (non-revoked) rows.
		{"machines", "name", true},
		{"machines", "token_hash", false},
		{"pair_requests", "code", false},
	} {
		var partial bool
		if err := db.store.pool.QueryRow(ctx,
			`SELECT COALESCE(bool_and(i.indpred IS NOT NULL), false) FROM pg_index i
			 JOIN pg_class c ON c.oid = i.indexrelid
			 JOIN pg_namespace n ON n.oid = c.relnamespace
			 JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
			 WHERE i.indisunique AND c.relname NOT LIKE '%_pkey'
			   AND n.nspname = current_schema()
			   AND i.indrelid = to_regclass($1) AND a.attname = $2`,
			tc.table, tc.column).Scan(&partial); err != nil {
			t.Fatalf("check unique index on %s.%s: %v", tc.table, tc.column, err)
		}
		if partial != tc.partial {
			t.Errorf("%s.%s unique index partial = %v, want %v", tc.table, tc.column, partial, tc.partial)
		}
	}

	// The approved-name reservation index is unique and partial.
	var reservedIndex bool
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) > 0 FROM pg_index i
		 JOIN pg_class c ON c.oid = i.indexrelid
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE c.relname = 'pair_requests_reserved_name'
		   AND n.nspname = current_schema()
		   AND i.indisunique AND i.indpred IS NOT NULL`,
	).Scan(&reservedIndex); err != nil {
		t.Fatalf("check pair_requests_reserved_name: %v", err)
	}
	if !reservedIndex {
		t.Error("pair_requests_reserved_name is missing, not unique, or not partial")
	}

	// pair_requests must allow the lifecycle timestamps to be NULL.
	for _, column := range []string{"approved_at", "denied_at", "collected_at", "approved_name"} {
		var nullable string
		if err := db.store.pool.QueryRow(ctx,
			`SELECT is_nullable FROM information_schema.columns
			 WHERE table_schema = current_schema() AND table_name = 'pair_requests' AND column_name = $1`,
			column).Scan(&nullable); err != nil {
			t.Fatalf("check pair_requests.%s nullability: %v", column, err)
		}
		if nullable != "YES" {
			t.Errorf("pair_requests.%s is_nullable = %q, want YES", column, nullable)
		}
	}

	// events.paired_machine_id is a nullable bigint with a foreign key to
	// machines(id).
	var dataType, nullable string
	if err := db.store.pool.QueryRow(ctx,
		`SELECT data_type, is_nullable FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = 'events' AND column_name = 'paired_machine_id'`,
	).Scan(&dataType, &nullable); err != nil {
		t.Fatalf("check events.paired_machine_id: %v", err)
	}
	if dataType != "bigint" || nullable != "YES" {
		t.Errorf("events.paired_machine_id = %s nullable=%s, want bigint nullable=YES", dataType, nullable)
	}

	var fk bool
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) > 0 FROM information_schema.table_constraints
		 WHERE table_schema = current_schema() AND table_name = 'events'
		   AND constraint_type = 'FOREIGN KEY' AND constraint_name LIKE '%paired_machine%'`,
	).Scan(&fk); err != nil {
		t.Fatalf("check events foreign key: %v", err)
	}
	if !fk {
		t.Error("events has no foreign key on paired_machine_id")
	}
}

// TestMigration0005InternalColumn checks that migration 0005 adds the internal
// marker and backfills the gateway rows created before it existed.
func TestMigration0005InternalColumn(t *testing.T) {
	databaseURL, schema := createTestSchema(t)
	quoted := pgx.Identifier{schema}.Sanitize()
	ctx := context.Background()

	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to CRUCIBLE_TEST_DATABASE_URL: %v", err)
	}
	if _, err := conn.Exec(ctx, "SET search_path TO "+quoted); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("set search_path: %v", err)
	}
	// Bring the schema to version 4 by hand, then store machines the way the
	// old code did (without the internal column).
	for _, name := range []string{"0001_events.sql", "0002_event_seq.sql", "0003_pairing.sql", "0004_payloads.sql"} {
		sqlBytes, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			_ = conn.Close(ctx)
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := conn.Exec(ctx, string(sqlBytes)); err != nil {
			_ = conn.Close(ctx)
			t.Fatalf("apply migration %s: %v", name, err)
		}
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE schema_migrations (
		version    integer PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES (1), (2), (3), (4)`); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("record migrations 1-4: %v", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO machines (name, machine, token_hash, paired_at)
		VALUES ('gateway', 'hub', $1, now()), ('laptop', 'laptop', $2, now())`,
		[]byte("hash-gateway"), []byte("hash-laptop")); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("insert pre-0005 machines: %v", err)
	}
	if err := conn.Close(ctx); err != nil {
		t.Fatalf("close setup connection: %v", err)
	}

	p := openTestPool(t, databaseURL, schema)
	t.Cleanup(p.Close)

	// Opening applied 0005: the column is a non-null boolean defaulting false.
	var dataType, nullable, columnDefault string
	if err := p.pool.QueryRow(ctx,
		`SELECT data_type, is_nullable, column_default FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = 'machines' AND column_name = 'internal'`,
	).Scan(&dataType, &nullable, &columnDefault); err != nil {
		t.Fatalf("check machines.internal: %v", err)
	}
	if dataType != "boolean" || nullable != "NO" || columnDefault != "false" {
		t.Errorf("machines.internal = %s nullable=%s default=%s, want boolean NO false",
			dataType, nullable, columnDefault)
	}

	// The pre-existing gateway row is marked internal; the laptop row is not.
	for name, want := range map[string]bool{"gateway": true, "laptop": false} {
		var internal bool
		if err := p.pool.QueryRow(ctx,
			`SELECT internal FROM machines WHERE name = $1`, name).Scan(&internal); err != nil {
			t.Fatalf("read internal for %s: %v", name, err)
		}
		if internal != want {
			t.Errorf("machines.%s internal = %v, want %v", name, internal, want)
		}
	}

	// A machine created after the migration by add-internal is internal too.
	if _, err := p.CreateInternalMachine(ctx, "gw", "hub", time.Now()); err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	var internal bool
	if err := p.pool.QueryRow(ctx,
		`SELECT internal FROM machines WHERE name = 'gw'`).Scan(&internal); err != nil {
		t.Fatalf("read internal for gw: %v", err)
	}
	if !internal {
		t.Error("a machine created by CreateInternalMachine is not marked internal")
	}
}

// TestMigration0007PurgeIndexes checks the indexes the orphan-block purge
// relies on: btree indexes on the two scalar reference columns, a GIN index on
// the request-block array, and an index on last_used_at for the grace filter.
func TestMigration0007PurgeIndexes(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	for _, name := range []string{
		"model_calls_request_skeleton",
		"model_calls_response_block",
		"model_calls_request_blocks",
		"payload_blocks_last_used_at",
	} {
		var exists bool
		if err := db.store.pool.QueryRow(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM pg_class c
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE c.relname = $1 AND n.nspname = current_schema()
			)`, name).Scan(&exists); err != nil {
			t.Fatalf("check index %s: %v", name, err)
		}
		if !exists {
			t.Errorf("index %s does not exist", name)
		}
	}

	var method string
	if err := db.store.pool.QueryRow(ctx,
		`SELECT am.amname FROM pg_class c
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 JOIN pg_am am ON am.oid = c.relam
		 WHERE c.relname = 'model_calls_request_blocks' AND n.nspname = current_schema()`,
	).Scan(&method); err != nil {
		t.Fatalf("check request_blocks index method: %v", err)
	}
	if method != "gin" {
		t.Errorf("model_calls_request_blocks method = %q, want gin", method)
	}
}

func TestConcurrentMigrations(t *testing.T) {
	databaseURL, schema := createTestSchema(t)
	const openers = 2
	errs := make(chan error, openers)
	for i := 0; i < openers; i++ {
		go func() {
			cfg, err := pgxpool.ParseConfig(databaseURL)
			if err != nil {
				errs <- err
				return
			}
			cfg.ConnConfig.RuntimeParams["search_path"] = schema
			p, err := openPool(context.Background(), cfg, io.Discard, databaseURL)
			if err != nil {
				errs <- err
				return
			}
			p.Close()
			errs <- nil
		}()
	}
	for i := 0; i < openers; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent open %d: %v", i, err)
		}
	}
}

func TestInsertBatchStoresRows(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	parent := "cs_fedcba9876543210"

	first := testEvent(base, map[string]any{"prompt": "one", "n": 1})
	second := testEvent(base.Add(time.Millisecond), map[string]any{"tool": "Bash", "exit_code": 0})
	second.ParentSession = &parent
	second.Span = &event.Span{TraceID: "trace", SpanID: "span"}
	third := testEvent(base.Add(2*time.Millisecond), map[string]any{"prompt": "three"})

	// A sessionless gap: event.Validate allows an empty session only for a gap,
	// and the wire format encodes it as JSON null.
	gapTS := base.Add(3 * time.Millisecond)
	gap := event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(gapTS),
		Machine: "laptop",
		Session: "",
		Harness: "claude-code",
		Kind:    event.KindGap,
		Source:  "outbox",
		Data: map[string]any{
			"dropped": 2,
			"from":    event.NewTimestamp(gapTS),
			"to":      event.NewTimestamp(gapTS),
			"reason":  "size",
		},
	}

	if _, err := db.store.InsertEvents(ctx, []event.Event{first, second, third, gap}, 0); err != nil {
		t.Fatalf("InsertEvents: %v", err)
	}
	if got := countEvents(t, db.store); got != 4 {
		t.Fatalf("events count = %d, want 4", got)
	}

	for _, want := range []event.Event{first, second, third, gap} {
		var (
			gotID          string
			gotTS          time.Time
			gotMachine     string
			gotSession     string
			gotSessionNull bool
			gotParent      string
			gotParentNull  bool
			gotHarness     string
			gotKind        string
			gotSource      string
			gotTargetNull  bool
			gotDataNull    bool
			gotRawNull     bool
			gotContentNull bool
			gotReceived    bool
		)
		err := db.store.pool.QueryRow(ctx, `SELECT
			id, ts, machine, COALESCE(session, ''), session IS NULL,
			COALESCE(parent_session, ''), parent_session IS NULL,
			harness, kind, source, target IS NULL, data IS NULL, raw IS NULL,
			content IS NULL, received_at IS NOT NULL
			FROM events WHERE id = $1`, want.ID).Scan(
			&gotID, &gotTS, &gotMachine, &gotSession, &gotSessionNull,
			&gotParent, &gotParentNull, &gotHarness, &gotKind, &gotSource,
			&gotTargetNull, &gotDataNull, &gotRawNull, &gotContentNull, &gotReceived)
		if err != nil {
			t.Fatalf("read event %s: %v", want.ID, err)
		}
		if gotID != want.ID {
			t.Errorf("id = %q, want %q", gotID, want.ID)
		}
		if !gotTS.Equal(want.TS.Time) {
			t.Errorf("ts = %v, want %v", gotTS, want.TS.Time)
		}
		if gotMachine != want.Machine {
			t.Errorf("machine = %q, want %q", gotMachine, want.Machine)
		}
		if gotSession != want.Session {
			t.Errorf("session = %q, want %q", gotSession, want.Session)
		}
		// An empty event session (only a gap may have one) is stored as NULL.
		if wantSessionNull := want.Session == ""; gotSessionNull != wantSessionNull {
			t.Errorf("session IS NULL = %v, want %v for event %s", gotSessionNull, wantSessionNull, want.ID)
		}
		wantParent := ""
		if want.ParentSession != nil {
			wantParent = *want.ParentSession
		}
		if gotParent != wantParent {
			t.Errorf("parent_session = %q, want %q", gotParent, wantParent)
		}
		if wantParentNull := want.ParentSession == nil; gotParentNull != wantParentNull {
			t.Errorf("parent_session IS NULL = %v, want %v for event %s", gotParentNull, wantParentNull, want.ID)
		}
		if gotHarness != want.Harness {
			t.Errorf("harness = %q, want %q", gotHarness, want.Harness)
		}
		if gotKind != string(want.Kind) {
			t.Errorf("kind = %q, want %q", gotKind, want.Kind)
		}
		if gotSource != want.Source {
			t.Errorf("source = %q, want %q", gotSource, want.Source)
		}
		if !gotTargetNull || !gotDataNull || !gotRawNull {
			t.Errorf("plaintext columns not NULL for %s: target=%v data=%v raw=%v",
				want.ID, gotTargetNull, gotDataNull, gotRawNull)
		}
		if gotContentNull {
			t.Errorf("content IS NULL for %s", want.ID)
		}
		if !gotReceived {
			t.Error("received_at is NULL")
		}

		got := db.decryptStoredEvent(t, want.ID)
		if got.ID != want.ID || got.Target != want.Target || got.Session != want.Session ||
			got.Machine != want.Machine || got.Kind != want.Kind || got.Source != want.Source ||
			got.Harness != want.Harness {
			t.Errorf("decoded event = %+v, want %+v", got, want)
		}
		assertJSONEqual(t, "data", string(mustMarshal(t, got.Data)), mustMarshal(t, want.Data))
	}
}

func TestDuplicateIDsAreIgnored(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ts := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	first := testEvent(ts, map[string]any{"prompt": "first"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{first}, 0); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	// The same ID with different data must not overwrite the stored row.
	replacement := first
	replacement.Data = map[string]any{"prompt": "replacement"}
	if _, err := db.store.InsertEvents(ctx, []event.Event{replacement}, 0); err != nil {
		t.Fatalf("duplicate insert: %v", err)
	}
	if got := countEvents(t, db.store); got != 1 {
		t.Fatalf("events count after duplicate = %d, want 1", got)
	}
	gotFirst := db.decryptStoredEvent(t, first.ID)
	assertJSONEqual(t, "data", string(mustMarshal(t, gotFirst.Data)), mustMarshal(t, first.Data))

	// A batch may itself contain a duplicate ID; it must be stored once.
	other := testEvent(ts.Add(time.Millisecond), map[string]any{"prompt": "other"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{other, other, testEvent(ts.Add(2*time.Millisecond), map[string]any{"prompt": "third"})}, 0); err != nil {
		t.Fatalf("batch with duplicates: %v", err)
	}
	if got := countEvents(t, db.store); got != 3 {
		t.Errorf("events count = %d, want 3", got)
	}
}

func TestRollbackLeavesNothing(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ts := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	good := testEvent(ts, map[string]any{"prompt": "good"})
	// A channel cannot be encoded as JSON, so the second insert fails after the
	// first row was written in the transaction.
	bad := testEvent(ts.Add(time.Millisecond), map[string]any{"value": make(chan int)})

	if _, err := db.store.InsertEvents(ctx, []event.Event{good, bad}, 0); err == nil {
		t.Fatal("InsertEvents accepted an unencodable event")
	}
	if got := countEvents(t, db.store); got != 0 {
		t.Errorf("events count after rollback = %d, want 0", got)
	}
}

func TestInsertEmptyBatch(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.store.InsertEvents(context.Background(), nil, 0); err != nil {
		t.Fatalf("InsertEvents(nil): %v", err)
	}
	if got := countEvents(t, db.store); got != 0 {
		t.Errorf("events count = %d, want 0", got)
	}
}

func TestPing(t *testing.T) {
	db := newTestDB(t)
	if err := db.store.Ping(context.Background()); err != nil {
		t.Errorf("Ping: %v", err)
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return data
}

func decodeJSON(t *testing.T, label, data string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(data), &value); err != nil {
		t.Fatalf("decode %s %q: %v", label, data, err)
	}
	return value
}

func assertJSONEqual(t *testing.T, label, got string, want []byte) {
	t.Helper()
	gotValue := decodeJSON(t, label, got)
	wantValue := decodeJSON(t, label+" (expected)", string(want))
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Errorf("%s = %s, want %s", label, got, want)
	}
}

// TestMigration0002FillsExistingRows starts from a schema that has migration
// 0001 only, stores rows, then opens the store so 0002 runs. It checks that the
// rows that predate seq receive values and that new inserts continue after
// them.
func TestMigration0002FillsExistingRows(t *testing.T) {
	databaseURL, schema := createTestSchema(t)
	quoted := pgx.Identifier{schema}.Sanitize()
	ctx := context.Background()

	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to CRUCIBLE_TEST_DATABASE_URL: %v", err)
	}
	if _, err := conn.Exec(ctx, "SET search_path TO "+quoted); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("set search_path: %v", err)
	}
	migrationSQL, err := migrationFiles.ReadFile("migrations/0001_events.sql")
	if err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("read migration 0001: %v", err)
	}
	if _, err := conn.Exec(ctx, string(migrationSQL)); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("apply migration 0001: %v", err)
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE schema_migrations (
		version    integer PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES (1)`); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("record migration 0001: %v", err)
	}
	for _, id := range []string{"evt_before_one", "evt_before_two"} {
		if _, err := conn.Exec(ctx, `INSERT INTO events
			(id, ts, machine, session, parent_session, harness, kind, source, target, data, raw)
			VALUES ($1, now(), 'laptop', $2, NULL, 'claude-code', 'prompt', 'claude', 'shell', '{}'::jsonb, '{}'::jsonb)`,
			id, testSession); err != nil {
			_ = conn.Close(ctx)
			t.Fatalf("insert pre-seq row %s: %v", id, err)
		}
	}
	if err := conn.Close(ctx); err != nil {
		t.Fatalf("close setup connection: %v", err)
	}

	p := openTestPool(t, databaseURL, schema)
	t.Cleanup(p.Close)
	p.SetEventKey(newStoreTestKey(t))

	// Opening applied 0002. Both old rows have a distinct positive seq.
	var count int
	if err := p.pool.QueryRow(ctx,
		`SELECT COUNT(DISTINCT seq) FROM events WHERE seq IS NOT NULL`).Scan(&count); err != nil {
		t.Fatalf("count distinct seq: %v", err)
	}
	if count != 2 {
		t.Fatalf("distinct seq for the two pre-existing rows = %d, want 2", count)
	}
	var maxBefore int64
	if err := p.pool.QueryRow(ctx, `SELECT MAX(seq) FROM events`).Scan(&maxBefore); err != nil {
		t.Fatalf("max seq: %v", err)
	}
	if maxBefore <= 0 {
		t.Fatalf("max seq = %d, want a positive value", maxBefore)
	}

	// A row stored after the migration continues the sequence.
	stored, err := p.InsertEvents(ctx, []event.Event{testEvent(time.Now(), map[string]any{"prompt": "after"})}, 0)
	if err != nil {
		t.Fatalf("InsertEvents after migration: %v", err)
	}
	if len(stored) != 1 {
		t.Fatalf("InsertEvents returned %d rows, want 1", len(stored))
	}
	if stored[0].Seq <= maxBefore {
		t.Errorf("new seq = %d, want greater than the pre-existing max %d", stored[0].Seq, maxBefore)
	}
}

func TestInsertReturnsOnlyNewRowsInSeqOrder(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ts := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	a := testEvent(ts, map[string]any{"prompt": "a"})
	b := testEvent(ts.Add(time.Millisecond), map[string]any{"prompt": "b"})
	c := testEvent(ts.Add(2*time.Millisecond), map[string]any{"prompt": "c"})

	// The duplicate within the batch must be stored once and returned once.
	stored, err := db.store.InsertEvents(ctx, []event.Event{a, b, a, c}, 0)
	if err != nil {
		t.Fatalf("InsertEvents: %v", err)
	}
	if len(stored) != 3 {
		t.Fatalf("InsertEvents returned %d rows, want 3", len(stored))
	}
	for i, want := range []event.Event{a, b, c} {
		if stored[i].Event.ID != want.ID {
			t.Errorf("row %d id = %q, want %q", i, stored[i].Event.ID, want.ID)
		}
		if i > 0 && stored[i].Seq <= stored[i-1].Seq {
			t.Errorf("row %d seq = %d, want greater than the previous %d", i, stored[i].Seq, stored[i-1].Seq)
		}
	}

	// A resend of stored rows returns nothing.
	stored, err = db.store.InsertEvents(ctx, []event.Event{a, b, c}, 0)
	if err != nil {
		t.Fatalf("duplicate resend: %v", err)
	}
	if len(stored) != 0 {
		t.Errorf("duplicate resend returned %d rows, want 0", len(stored))
	}

	// A batch mixing a duplicate and a new event returns only the new one.
	d := testEvent(ts.Add(3*time.Millisecond), map[string]any{"prompt": "d"})
	stored, err = db.store.InsertEvents(ctx, []event.Event{b, d}, 0)
	if err != nil {
		t.Fatalf("mixed batch: %v", err)
	}
	if len(stored) != 1 || stored[0].Event.ID != d.ID {
		t.Fatalf("mixed batch returned %v, want only event %q", stored, d.ID)
	}
	if stored[0].Seq <= 0 {
		t.Errorf("new event seq = %d, want positive", stored[0].Seq)
	}
}

func TestReplayEvents(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	makeEvent := func(session, machine, prompt string, offset time.Duration) event.Event {
		ev := testEvent(base.Add(offset), map[string]any{"prompt": prompt})
		ev.Session = session
		ev.Machine = machine
		return ev
	}
	const sessionA = "cs_aaaaaaaaaaaaaaaa"
	const sessionB = "cs_bbbbbbbbbbbbbbbb"
	a := makeEvent(sessionA, "laptop", "a", 0)
	b := makeEvent(sessionB, "laptop", "b", time.Millisecond)
	c := makeEvent(sessionA, "desktop", "c", 2*time.Millisecond)

	stored, err := db.store.InsertEvents(ctx, []event.Event{a, b, c}, 0)
	if err != nil {
		t.Fatalf("InsertEvents: %v", err)
	}
	if len(stored) != 3 {
		t.Fatalf("InsertEvents returned %d rows, want 3", len(stored))
	}

	ids := func(rows []StoredEvent) []string {
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = row.Event.ID
		}
		return out
	}

	cases := []struct {
		name             string
		after            int64
		session, machine string
		limit            int
		want             []string
	}{
		{"everything", 0, "", "", 10, []string{a.ID, b.ID, c.ID}},
		{"after first", stored[0].Seq, "", "", 10, []string{b.ID, c.ID}},
		{"after last", stored[2].Seq, "", "", 10, nil},
		{"session filter", 0, sessionA, "", 10, []string{a.ID, c.ID}},
		{"machine filter", 0, "", "desktop", 10, []string{c.ID}},
		{"both filters", 0, sessionA, "desktop", 10, []string{c.ID}},
		{"limit", 0, "", "", 2, []string{a.ID, b.ID}},
		{"limit and filter", 0, sessionA, "", 1, []string{a.ID}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := db.store.ReplayEvents(ctx, tc.after, tc.session, tc.machine, tc.limit)
			if err != nil {
				t.Fatalf("ReplayEvents: %v", err)
			}
			gotIDs := ids(got)
			if len(gotIDs) != len(tc.want) {
				t.Fatalf("ReplayEvents returned %v, want %v", gotIDs, tc.want)
			}
			for i := range tc.want {
				if gotIDs[i] != tc.want[i] {
					t.Errorf("row %d = %q, want %q", i, gotIDs[i], tc.want[i])
				}
			}
		})
	}
}
