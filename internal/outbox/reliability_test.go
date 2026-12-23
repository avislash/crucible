package outbox

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

func TestWriteFailureWaitsOnceAndGapAppearsAfterLockRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "crucible", "outbox.db")
	var log bytes.Buffer
	ob, err := Open(Config{
		Path:        path,
		Log:         &log,
		BusyTimeout: 100 * time.Millisecond,
		MaxBytes:    1 << 40,
		MaxAge:      1000 * time.Hour,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = ob.Close() }()

	// Hold the write lock in a separate connection.
	blocker, err := sql.Open("sqlite", dsnFor(path, false, DefaultBusyTimeout)+"&_txlock=immediate")
	if err != nil {
		t.Fatalf("open blocker: %v", err)
	}
	blocker.SetMaxOpenConns(1)
	tx, err := blocker.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}

	first := makeEvents(5)
	start := time.Now()
	if err := ob.Store(context.Background(), first); err != nil {
		t.Fatalf("Store while locked: %v", err)
	}
	elapsed := time.Since(start)
	// The latency bound is opt-in: loading the machine easily adds more than
	// 80ms to a single wait. Set CRUCIBLE_LATENCY_TESTS=1 to run it.
	if latencyChecksEnabled() && elapsed > 180*time.Millisecond {
		t.Errorf("Store waited %v; a single busy timeout is 100ms, a double wait would be about 200ms", elapsed)
	}

	// A second failure within 10 seconds must not add a log line.
	if err := ob.Store(context.Background(), makeEvents(5)); err != nil {
		t.Fatalf("second Store while locked: %v", err)
	}
	if got := strings.Count(log.String(), "dropping events after a write failure"); got != 1 {
		t.Errorf("write failure was logged %d times, want once", got)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("release blocker: %v", err)
	}
	_ = blocker.Close()

	third := makeEvents(3)
	if err := ob.Store(context.Background(), third); err != nil {
		t.Fatalf("Store after lock release: %v", err)
	}

	records, err := ob.Next(0, 100)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(records) != 1+len(third) {
		t.Fatalf("outbox has %d records, want the gap plus %d events", len(records), len(third))
	}
	gap := records[0].Event
	if gap.Kind != event.KindGap {
		t.Fatalf("first record kind = %q, want gap", gap.Kind)
	}
	if got := gap.Data["reason"]; got != "write" {
		t.Errorf("gap reason = %v, want write", got)
	}
	if got, ok := gap.Data["dropped"].(float64); !ok || int(got) != 10 {
		t.Errorf("gap dropped = %v, want 10", gap.Data["dropped"])
	}
	for i, record := range records[1:] {
		if record.Event.ID != third[i].ID {
			t.Errorf("event %d = %q, want %q", i, record.Event.ID, third[i].ID)
		}
	}
}

func TestOpenReadOnlyMissingCreatesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "crucible", "outbox.db")
	if _, err := OpenReadOnly(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenReadOnly(missing) = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenReadOnly created the database file")
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenReadOnly created the state folder")
	}
}

func TestOpenReadOnlyRejectsWrites(t *testing.T) {
	ob := newTestOutbox(t, nil)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})
	if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	path := ob.Path()
	if err := ob.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if _, err := ro.db.ExecContext(context.Background(), "CREATE TABLE nope (x INTEGER)"); err == nil {
		t.Fatal("OpenReadOnly connection accepted a write")
	}
	recent, err := ro.Recent(1)
	if err != nil {
		t.Fatalf("Recent on read-only: %v", err)
	}
	if len(recent) != 1 || recent[0].ID != ev.ID {
		t.Errorf("read-only Recent = %+v, want the stored event", recent)
	}
}

func TestWideStateFolderIsLoggedNotChanged(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state", "crucible")
	if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- deliberately wide for the test
		t.Fatalf("create folder: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { // #nosec G302 -- deliberately wide for the test
		t.Fatalf("chmod folder: %v", err)
	}

	var log bytes.Buffer
	ob, err := Open(Config{Path: filepath.Join(dir, "outbox.db"), Log: &log})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = ob.Close() }()

	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat folder: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o755 {
		t.Errorf("folder mode = %04o, want 0755 unchanged", perm)
	}
	out := log.String()
	if !strings.Contains(out, dir) || !strings.Contains(out, "0755") {
		t.Errorf("log does not warn about the wide folder %q:\n%s", dir, out)
	}
}

func TestOpenRejectsUnknownSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "crucible", "outbox.db")
	if err := prepareFile(path); err != nil {
		t.Fatalf("prepareFile: %v", err)
	}
	db, err := sql.Open("sqlite", dsnFor(path, false, DefaultBusyTimeout))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), "PRAGMA user_version = 99"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	_ = db.Close()

	if _, err := Open(Config{Path: path}); err == nil {
		t.Fatal("Open accepted an unknown schema version")
	} else if !strings.Contains(err.Error(), "unsupported schema version") {
		t.Errorf("Open error = %v, want an unsupported schema version error", err)
	}
}

func TestRecentSkipsAndRejectReplacesCorruptRow(t *testing.T) {
	var log bytes.Buffer
	ob := newTestOutbox(t, func(cfg *Config) { cfg.Log = &log })

	good := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "good"})
	if err := ob.Store(context.Background(), []event.Event{good}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	badID := event.NewID()
	ts := time.Now().UTC().Format(tsLayout)
	if _, err := ob.db.ExecContext(context.Background(), `INSERT INTO events
		(id, ts, machine, session, parent_session, harness, kind, source, target, span, data, compressed, size_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		badID, ts, "laptop", testSession, nil, "claude-code", "prompt", "claude", "", nil,
		[]byte("not json"), 0, 100); err != nil {
		t.Fatalf("insert corrupt row: %v", err)
	}

	recent, err := ob.Recent(10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recent) != 1 || recent[0].ID != good.ID {
		t.Fatalf("Recent returned %+v, want only the good event", recent)
	}
	// A second read must not log the same row again.
	if _, err := ob.Recent(10); err != nil {
		t.Fatalf("second Recent: %v", err)
	}
	if got := strings.Count(log.String(), "skipping unreadable event"); got != 1 {
		t.Errorf("unreadable row was logged %d times, want once", got)
	}

	records, err := ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var bad *Record
	for i := range records {
		if records[i].Err != nil {
			bad = &records[i]
			break
		}
	}
	if bad == nil {
		t.Fatal("Next did not return the corrupt row with Err set")
	}
	if err := ob.Reject(context.Background(), bad.Seq, bad.Event, "corrupt"); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	recent, err = ob.Recent(10)
	if err != nil {
		t.Fatalf("Recent after reject: %v", err)
	}
	var gap *event.Event
	for i := range recent {
		if recent[i].Kind == event.KindGap {
			gap = &recent[i]
			break
		}
	}
	if gap == nil {
		t.Fatal("Reject did not store a gap")
	}
	if got := gap.Data["reason"]; got != "corrupt" {
		t.Errorf("gap reason = %v, want corrupt", got)
	}
	if got, ok := gap.Data["dropped"].(float64); !ok || int(got) != 1 {
		t.Errorf("gap dropped = %v, want 1", gap.Data["dropped"])
	}
	if got := gap.Session; got != testSession {
		t.Errorf("gap session = %q, want %q", got, testSession)
	}
}

func TestRecentSkipsInvalidEventFields(t *testing.T) {
	ob := newTestOutbox(t, nil)
	good := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "good"})
	if err := ob.Store(context.Background(), []event.Event{good}); err != nil {
		t.Fatalf("Store: %v", err)
	}

	// Valid JSON, but the row is not a valid event: its ID, machine, harness,
	// and source are empty or malformed.
	data, err := json.Marshal(map[string]any{"prompt": "x"})
	if err != nil {
		t.Fatalf("marshal data: %v", err)
	}
	ts := time.Now().UTC().Format(tsLayout)
	if _, err := ob.db.ExecContext(context.Background(), `INSERT INTO events
		(id, ts, machine, session, parent_session, harness, kind, source, target, span, data, compressed, size_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"not-a-ulid", ts, "", testSession, nil, "", "prompt", "", "", nil,
		data, 0, 100); err != nil {
		t.Fatalf("insert invalid row: %v", err)
	}

	recent, err := ob.Recent(10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recent) != 1 || recent[0].ID != good.ID {
		t.Fatalf("Recent returned %+v, want only the good event", recent)
	}

	records, err := ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var bad *Record
	for i := range records {
		if records[i].Err != nil {
			bad = &records[i]
			break
		}
	}
	if bad == nil {
		t.Fatal("Next did not return the invalid row with Err set")
	}
	if err := ob.Reject(context.Background(), bad.Seq, bad.Event, "corrupt"); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	recent, err = ob.Recent(10)
	if err != nil {
		t.Fatalf("Recent after reject: %v", err)
	}
	var gap *event.Event
	for i := range recent {
		if recent[i].Kind == event.KindGap {
			gap = &recent[i]
			break
		}
	}
	if gap == nil {
		t.Fatal("Reject did not store a valid gap for the invalid row")
	}
	if gap.Machine != "unknown" {
		t.Errorf("gap machine = %q, want unknown", gap.Machine)
	}
}

func checkStoredBytes(t *testing.T, ob *Outbox) {
	t.Helper()
	var sum int64
	if err := ob.db.QueryRowContext(context.Background(), `SELECT COALESCE(SUM(size_bytes), 0) FROM events`).Scan(&sum); err != nil {
		t.Fatalf("read size sum: %v", err)
	}
	if ob.storedBytes != sum {
		t.Errorf("storedBytes = %d, want database sum %d", ob.storedBytes, sum)
	}
}

func TestStoredBytesAccounting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "crucible", "outbox.db")
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	cfg := Config{
		Path:     path,
		MaxAge:   10 * time.Second,
		MaxBytes: 1 << 40,
		Now:      func() time.Time { return now },
	}
	ob, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	storeEvents(t, ob, makeEvents(5))
	checkStoredBytes(t, ob)

	if err := ob.Ack(2); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	checkStoredBytes(t, ob)

	records, err := ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var rejected Record
	for _, record := range records {
		if record.Seq == 3 {
			rejected = record
		}
	}
	if rejected.Event.ID == "" {
		t.Fatal("did not find event at sequence 3")
	}
	if err := ob.Reject(context.Background(), rejected.Seq, rejected.Event, "rejected"); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	checkStoredBytes(t, ob)

	now = now.Add(20 * time.Second)
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	checkStoredBytes(t, ob)

	if err := ob.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(cfg)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	checkStoredBytes(t, reopened)
	if err := reopened.Close(); err != nil {
		t.Fatalf("close reopened: %v", err)
	}
}

func TestV1MigrationAddsRowOverhead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "crucible", "outbox.db")
	if err := prepareFile(path); err != nil {
		t.Fatalf("prepareFile: %v", err)
	}
	db, err := sql.Open("sqlite", dsnFor(path, false, DefaultBusyTimeout))
	if err != nil {
		t.Fatalf("open v1 database: %v", err)
	}
	for _, stmt := range schemaV1 {
		if _, err := db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("create v1 schema: %v", err)
		}
	}
	data, err := json.Marshal(map[string]any{"prompt": "x"})
	if err != nil {
		t.Fatalf("marshal data: %v", err)
	}
	ts := time.Now().UTC().Format(tsLayout)
	if _, err := db.ExecContext(context.Background(), `INSERT INTO events
		(id, ts, machine, session, parent_session, harness, kind, source, target, span, data, compressed, size_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.NewID(), ts, "laptop", testSession, nil, "claude-code", "prompt", "claude", "", nil,
		data, 0, len(data)); err != nil {
		t.Fatalf("insert v1 row: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), "PRAGMA user_version = 1"); err != nil {
		t.Fatalf("set v1 version: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v1 database: %v", err)
	}

	ob, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open migrated: %v", err)
	}
	defer func() { _ = ob.Close() }()
	checkStoredBytes(t, ob)

	var size int64
	if err := ob.db.QueryRowContext(context.Background(), `SELECT size_bytes FROM events`).Scan(&size); err != nil {
		t.Fatalf("read migrated size: %v", err)
	}
	want := int64(len(data)) + rowOverhead
	if size != want {
		t.Errorf("size_bytes = %d, want %d (v1 data plus row overhead)", size, want)
	}
	var version int
	if err := ob.db.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("user_version = %d, want %d", version, schemaVersion)
	}
	var index string
	if err := ob.db.QueryRowContext(context.Background(), `SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'events_gaps'`).Scan(&index); err != nil {
		t.Errorf("v3 partial index was not created: %v", err)
	}
}

func TestNewOutboxUsesIncrementalAutoVacuum(t *testing.T) {
	ob := newTestOutbox(t, nil)
	var autoVacuum int
	if err := ob.db.QueryRowContext(context.Background(), "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		t.Fatalf("read auto_vacuum: %v", err)
	}
	if autoVacuum != 2 {
		t.Errorf("auto_vacuum = %d, want 2 (INCREMENTAL)", autoVacuum)
	}
}

func TestMigratedV1EnablesIncrementalAutoVacuum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "crucible", "outbox.db")
	if err := prepareFile(path); err != nil {
		t.Fatalf("prepareFile: %v", err)
	}
	// Simulate a database written before auto_vacuum was set in the DSN:
	// journal_mode WAL runs first, so the file header records auto_vacuum=0.
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open old v1 database: %v", err)
	}
	for _, stmt := range schemaV1 {
		if _, err := db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("create v1 schema: %v", err)
		}
	}
	if _, err := db.ExecContext(context.Background(), "PRAGMA user_version = 1"); err != nil {
		t.Fatalf("set v1 version: %v", err)
	}
	var before int
	if err := db.QueryRowContext(context.Background(), "PRAGMA auto_vacuum").Scan(&before); err != nil {
		t.Fatalf("read old auto_vacuum: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close old v1 database: %v", err)
	}
	if before != 0 {
		t.Fatalf("test setup: old database auto_vacuum = %d, want 0", before)
	}

	ob, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open migrated: %v", err)
	}
	defer func() { _ = ob.Close() }()
	var after int
	if err := ob.db.QueryRowContext(context.Background(), "PRAGMA auto_vacuum").Scan(&after); err != nil {
		t.Fatalf("read migrated auto_vacuum: %v", err)
	}
	if after != 2 {
		t.Errorf("migrated auto_vacuum = %d, want 2 (INCREMENTAL)", after)
	}

	// The pragma value on the migration connection can read 2 before the file
	// header is rewritten. Reopen without any auto_vacuum pragma and check the
	// file itself.
	if err := ob.Close(); err != nil {
		t.Fatalf("close migrated outbox: %v", err)
	}
	plain, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("reopen migrated database: %v", err)
	}
	defer func() { _ = plain.Close() }()
	var reopened int
	if err := plain.QueryRowContext(context.Background(), "PRAGMA auto_vacuum").Scan(&reopened); err != nil {
		t.Fatalf("read reopened auto_vacuum: %v", err)
	}
	if reopened != 2 {
		t.Errorf("reopened migrated file auto_vacuum = %d, want 2 (INCREMENTAL)", reopened)
	}
}

func TestIncrementalVacuumShrinksFileAfterDelete(t *testing.T) {
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = 1 << 40
		cfg.MaxAge = 1000 * time.Hour
	})
	storeEvents(t, ob, makeEvents(5000))
	if err := ob.checkpoint(context.Background()); err != nil {
		t.Fatalf("checkpoint before delete: %v", err)
	}
	before, err := ob.fileSize(context.Background())
	if err != nil {
		t.Fatalf("fileSize before delete: %v", err)
	}

	records, err := ob.Next(0, 10000)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(records) != 5000 {
		t.Fatalf("outbox has %d records, want 5000", len(records))
	}
	if err := ob.Ack(records[len(records)-1].Seq); err != nil {
		t.Fatalf("Ack: %v", err)
	}

	ob.maxBytes = 256 << 10
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	after, err := ob.fileSize(context.Background())
	if err != nil {
		t.Fatalf("fileSize after Trim: %v", err)
	}
	t.Logf("file size before delete %d, after Trim %d, cap %d", before, after, ob.maxBytes)
	if after >= before {
		t.Errorf("file size %d did not shrink from %d after deleting rows and trimming", after, before)
	}
	if after > ob.maxBytes*3/2 {
		t.Errorf("file size %d is above 1.5x the cap %d; incremental vacuum did not run", after, ob.maxBytes)
	}
}

func TestJournalSizeLimitIsSet(t *testing.T) {
	ob := newTestOutbox(t, func(cfg *Config) { cfg.MaxBytes = 8 << 20 })
	var limit int64
	if err := ob.db.QueryRowContext(context.Background(), "PRAGMA journal_size_limit").Scan(&limit); err != nil {
		t.Fatalf("read journal_size_limit: %v", err)
	}
	want := int64(2 << 20)
	if limit != want {
		t.Errorf("journal_size_limit = %d, want %d", limit, want)
	}
}

func TestUsedFileSizeExcludesFreePages(t *testing.T) {
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = 1 << 40
		cfg.MaxAge = 1000 * time.Hour
	})
	storeEvents(t, ob, makeEvents(400))
	if err := ob.checkpoint(context.Background()); err != nil {
		t.Fatalf("checkpoint before delete: %v", err)
	}
	full, err := ob.fileSize(context.Background())
	if err != nil {
		t.Fatalf("fileSize: %v", err)
	}

	records, err := ob.Next(0, 1000)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if err := ob.Ack(records[len(records)-1].Seq); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if err := ob.checkpoint(context.Background()); err != nil {
		t.Fatalf("checkpoint after delete: %v", err)
	}

	var freePages, pageSize int64
	if err := ob.db.QueryRowContext(context.Background(), "PRAGMA freelist_count").Scan(&freePages); err != nil {
		t.Fatalf("read freelist_count: %v", err)
	}
	if err := ob.db.QueryRowContext(context.Background(), "PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatalf("read page_size: %v", err)
	}
	if freePages == 0 {
		t.Fatalf("outbox has no free pages after deleting rows; the test cannot distinguish used from file size")
	}
	used, err := ob.usedFileSize(context.Background())
	if err != nil {
		t.Fatalf("usedFileSize: %v", err)
	}
	t.Logf("file size %d, used %d, free pages %d, page size %d", full, used, freePages, pageSize)
	if used >= full {
		t.Errorf("usedFileSize = %d, fileSize = %d; free pages were counted as used", used, full)
	}
	if got, want := full-used, freePages*pageSize; got < want {
		t.Errorf("file size minus used = %d, want at least %d for %d free pages", got, want, freePages)
	}
}

// TestStoreMergesFailedBatchAtEachStep injects a failure at each
// mergePreparedLocked call site in Store, one at a time, and checks the batch
// is folded into the pending write gap.
func TestStoreMergesFailedBatchAtEachStep(t *testing.T) {
	steps := []string{"begin", "prepare-gap", "insert-gap", "insert-prepared", "commit"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			ob := newTestOutbox(t, func(cfg *Config) {
				cfg.MaxBytes = 1 << 40
				cfg.MaxAge = 1000 * time.Hour
			})

			// Seed a pending gap so the gap insert paths run.
			seed := makeEvents(3)
			ob.failStep = func(s string) error {
				if s == "begin" {
					return errors.New("seed failure")
				}
				return nil
			}
			if err := ob.Store(context.Background(), seed); err != nil {
				t.Fatalf("seed Store: %v", err)
			}
			ob.failStep = nil
			if ob.pendingGap.count != len(seed) {
				t.Fatalf("seed pending gap count = %d, want %d", ob.pendingGap.count, len(seed))
			}

			batch := makeEvents(5)
			ob.failStep = func(s string) error {
				if s == step {
					return errors.New("injected " + step)
				}
				return nil
			}
			if err := ob.Store(context.Background(), batch); err != nil {
				t.Fatalf("Store with %s failure: %v", step, err)
			}
			ob.failStep = nil
			want := len(seed) + len(batch)
			if ob.pendingGap.count != want {
				t.Fatalf("pending gap count after %s failure = %d, want %d", step, ob.pendingGap.count, want)
			}

			good := makeEvents(2)
			if err := ob.Store(context.Background(), good); err != nil {
				t.Fatalf("Store after failure: %v", err)
			}
			records, err := ob.Next(0, 100)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if len(records) != 1+len(good) {
				t.Fatalf("outbox has %d records, want the gap plus %d events", len(records), len(good))
			}
			gap := records[0].Event
			if gap.Kind != event.KindGap || gap.Data["reason"] != "write" {
				t.Fatalf("first record = kind %q reason %v, want a write gap", gap.Kind, gap.Data["reason"])
			}
			if got := intFromData(gap.Data["dropped"]); got != want {
				t.Errorf("write gap dropped = %d, want %d", got, want)
			}
			for i, record := range records[1:] {
				if record.Event.ID != good[i].ID {
					t.Errorf("event %d = %q, want %q", i, record.Event.ID, good[i].ID)
				}
			}
		})
	}
}

// testGapEvent builds one stored gap event with a loss count and reason.
func testGapEvent(now time.Time, reason string, dropped int) event.Event {
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(now),
		Machine: "laptop",
		Session: "",
		Harness: "crucible",
		Kind:    event.KindGap,
		Source:  "crucible",
		Data: map[string]any{
			"dropped": dropped,
			"from":    event.NewTimestamp(now.Add(-time.Minute)),
			"to":      event.NewTimestamp(now),
			"reason":  reason,
		},
	}
}

// TestPendingGapPreservesLostGapCountAndReason checks that a gap standing for N
// losses, lost to a write failure, keeps N and its reason instead of folding
// into one unreasoned "write" loss.
func TestPendingGapPreservesLostGapCountAndReason(t *testing.T) {
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = 1 << 40
		cfg.MaxAge = 1000 * time.Hour
	})

	now := time.Now()
	normal := testEvent(now, event.KindPrompt, testSession, map[string]any{"prompt": "lost"})
	lostGap := testGapEvent(now.Add(time.Millisecond), "late", 5)
	lostGap.Data["reasons"] = map[string]any{"rejected": 2}

	ob.failStep = func(step string) error {
		if step == "begin" {
			return errors.New("injected write failure")
		}
		return nil
	}
	if err := ob.Store(context.Background(), []event.Event{normal, lostGap}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	ob.failStep = nil

	// One ordinary event is the write loss; the gap's 5+2 losses are kept by
	// reason rather than counted as one event.
	if ob.pendingGap.count != 1 {
		t.Errorf("pending gap count = %d, want 1 (the ordinary event)", ob.pendingGap.count)
	}
	if got := ob.pendingGap.reasons["late"]; got != 5 {
		t.Errorf("pending late losses = %d, want 5", got)
	}
	if got := ob.pendingGap.reasons["rejected"]; got != 2 {
		t.Errorf("pending rejected losses = %d, want 2", got)
	}

	good := testEvent(now.Add(2*time.Millisecond), event.KindPrompt, testSession, map[string]any{"prompt": "good"})
	if err := ob.Store(context.Background(), []event.Event{good}); err != nil {
		t.Fatalf("Store good: %v", err)
	}

	records, err := ob.Next(0, 100)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("outbox has %d records, want the write gap plus the good event", len(records))
	}
	gap := records[0].Event
	if gap.Kind != event.KindGap || gap.Data["reason"] != "write" {
		t.Fatalf("first record = kind %q reason %v, want a write gap", gap.Kind, gap.Data["reason"])
	}
	if got := intFromData(gap.Data["dropped"]); got != 1 {
		t.Errorf("write gap dropped = %d, want 1", got)
	}
	reasons, ok := gap.Data["reasons"].(map[string]any)
	if !ok {
		t.Fatalf("write gap reasons = %v, want a reasons map", gap.Data["reasons"])
	}
	if got := intFromData(reasons["late"]); got != 5 {
		t.Errorf("write gap late losses = %d, want 5", got)
	}
	if got := intFromData(reasons["rejected"]); got != 2 {
		t.Errorf("write gap rejected losses = %d, want 2", got)
	}
	total := intFromData(gap.Data["dropped"]) + intFromData(reasons["late"]) + intFromData(reasons["rejected"])
	if total != 8 {
		t.Errorf("write gap total losses = %d, want 8", total)
	}
	if records[1].Event.ID != good.ID {
		t.Errorf("second record = %q, want %q", records[1].Event.ID, good.ID)
	}
}

// TestAgeTrimFoldsAgeGapPastBoundary covers a clock anomaly: hook times far in
// the past record an age gap at a high sequence, then a lower sequence ages out
// and moves the boundary below that gap. The trim must fold the later age gap
// instead of leaving a second one beside the new gap.
func TestAgeTrimFoldsAgeGapPastBoundary(t *testing.T) {
	base := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	now := base
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 10 * time.Second
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})

	// seq1 is still inside the age cap at the first trim. seq2 and seq3 carry
	// anomalous hook times far in the past, so the first trim records an age
	// gap at seq3.
	storeEvents(t, ob, []event.Event{
		testEvent(base.Add(-5*time.Second), event.KindPrompt, testSession, map[string]any{"prompt": "later-old"}),
		testEvent(base.Add(-20*time.Second), event.KindPrompt, testSession, map[string]any{"prompt": "anomaly-1"}),
		testEvent(base.Add(-20*time.Second), event.KindPrompt, testSession, map[string]any{"prompt": "anomaly-2"}),
	})
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("first Trim: %v", err)
	}

	// seq1 now ages out. The boundary is 1, below the age gap at seq3.
	now = base.Add(6 * time.Second)
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("second Trim: %v", err)
	}

	records, err := ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var gaps []event.Event
	for _, record := range records {
		if record.Event.Kind == event.KindGap {
			gaps = append(gaps, record.Event)
		}
	}
	if len(gaps) != 1 {
		t.Fatalf("found %d age gaps, want exactly 1", len(gaps))
	}
	gap := gaps[0]
	if got := gap.Data["reason"]; got != "age" {
		t.Errorf("gap reason = %v, want age", got)
	}
	if got := intFromData(gap.Data["dropped"]); got != 3 {
		t.Errorf("gap dropped = %d, want 3 (two anomalous events and the later one)", got)
	}
}

// TestRejectLeavesReplacedRowAlone covers a trim replacing a row at the same
// sequence while the forwarder still holds the original record. Reject must not
// overwrite the replacement gap and lose its reason and count.
func TestRejectLeavesReplacedRowAlone(t *testing.T) {
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 1000 * time.Hour
		cfg.Now = func() time.Time { return now }
	})

	original := testEvent(now, event.KindPrompt, testSession, map[string]any{"prompt": "original"})
	storeEvents(t, ob, []event.Event{original})
	records, err := ob.Next(0, 1)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(records) != 1 || records[0].Event.ID != original.ID {
		t.Fatalf("Next = %+v, want the original event", records)
	}
	stale := records[0]

	// A size trim replaces the event at seq1 with a gap.
	ob.maxBytes = 100
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	records, err = ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next after trim: %v", err)
	}
	if len(records) != 1 || records[0].Event.Kind != event.KindGap {
		t.Fatalf("after trim records = %+v, want one gap", records)
	}
	replaced := records[0]
	reason := replaced.Event.Data["reason"]
	dropped := intFromData(replaced.Event.Data["dropped"])
	if reason != "size" || dropped != 1 {
		t.Fatalf("trim gap = reason %v dropped %d, want size and 1", reason, dropped)
	}

	if err := ob.Reject(context.Background(), stale.Seq, stale.Event, "hub-rejected"); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	records, err = ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next after reject: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("after reject records = %+v, want the replacement gap", records)
	}
	if records[0].Event.ID != replaced.Event.ID {
		t.Errorf("Reject replaced the trim gap: id %q, want %q", records[0].Event.ID, replaced.Event.ID)
	}
	if got := records[0].Event.Data["reason"]; got != reason {
		t.Errorf("gap reason = %v, want the trim's %v", got, reason)
	}
	if got := intFromData(records[0].Event.Data["dropped"]); got != dropped {
		t.Errorf("gap dropped = %d, want the trim's %d", got, dropped)
	}
}
