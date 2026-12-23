package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

// insertPlaintextEvent inserts a pre-encryption row directly by SQL, as a hub
// upgraded from the old schema would have.
func insertPlaintextEvent(t *testing.T, db *testDB, ev event.Event) {
	t.Helper()
	raw, err := ev.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal plaintext event: %v", err)
	}
	data, err := json.Marshal(ev.Data)
	if err != nil {
		t.Fatalf("marshal plaintext data: %v", err)
	}
	var session any
	if ev.Session != "" {
		session = ev.Session
	}
	if _, err := db.store.pool.Exec(context.Background(), `INSERT INTO events
		(id, ts, machine, session, parent_session, harness, kind, source, target, data, raw)
		VALUES ($1, $2, $3, $4, NULL, $5, $6, $7, $8, $9::jsonb, $10::jsonb)`,
		ev.ID, ev.TS.Time, ev.Machine, session, ev.Harness, string(ev.Kind),
		ev.Source, ev.Target, string(data), string(raw)); err != nil {
		t.Fatalf("insert plaintext event %s: %v", ev.ID, err)
	}
}

// insertRawRow inserts a pre-encryption row with a chosen raw value (nil for
// a missing raw column, or JSON text that is not a valid event object).
func insertRawRow(t *testing.T, db *testDB, id string, raw any) {
	t.Helper()
	if _, err := db.store.pool.Exec(context.Background(), `INSERT INTO events
		(id, ts, machine, harness, kind, source, target, data, raw)
		VALUES ($1, $2, 'laptop', 'claude-code', 'prompt', 'hook', '', '{}'::jsonb, $3::jsonb)`,
		id, time.Now().UTC(), raw); err != nil {
		t.Fatalf("insert raw row %s: %v", id, err)
	}
}

func TestBackfillEventContentSkipsUnreadableRowInMiddle(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	var logOut bytes.Buffer
	db.store.log = &logOut

	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	first := testEvent(base, map[string]any{"prompt": "first"})
	last := testEvent(base.Add(2*time.Millisecond), map[string]any{"prompt": "last"})
	insertPlaintextEvent(t, db, first)
	badID := event.NewID()
	insertRawRow(t, db, badID, nil)
	insertPlaintextEvent(t, db, last)

	converted, err := db.store.BackfillEventContent(ctx, db.key)
	if err != nil {
		t.Fatalf("BackfillEventContent with a bad middle row: %v", err)
	}
	if converted != 2 {
		t.Errorf("converted = %d, want 2", converted)
	}
	var remaining, badExists int
	if err := db.store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM events WHERE content IS NULL`).Scan(&remaining); err != nil {
		t.Fatalf("count null content: %v", err)
	}
	if remaining != 0 {
		t.Errorf("rows with content IS NULL = %d, want 0", remaining)
	}
	if err := db.store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM events WHERE id = $1`, badID).Scan(&badExists); err != nil {
		t.Fatalf("count bad row: %v", err)
	}
	if badExists != 0 {
		t.Error("unreadable row was not dropped")
	}
	if !strings.Contains(logOut.String(), "dropped 1") {
		t.Errorf("backfill log = %q, want a dropped count", logOut.String())
	}
	replayed, err := db.store.ReplayEvents(ctx, 0, "", "", 10)
	if err != nil {
		t.Fatalf("ReplayEvents after backfill: %v", err)
	}
	if len(replayed) != 2 {
		t.Errorf("ReplayEvents returned %d rows, want 2", len(replayed))
	}
}

func TestBackfillEventContentSealsValidJSONAsIs(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	var logOut bytes.Buffer
	db.store.log = &logOut

	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	good := testEvent(base, map[string]any{"prompt": "good"})
	insertPlaintextEvent(t, db, good)
	badID := event.NewID()
	insertRawRow(t, db, badID, `{"ts": 123}`)
	var rawBefore []byte
	if err := db.store.pool.QueryRow(ctx, `SELECT raw FROM events WHERE id = $1`, badID).Scan(&rawBefore); err != nil {
		t.Fatalf("read raw before backfill: %v", err)
	}

	converted, err := db.store.BackfillEventContent(ctx, db.key)
	if err != nil {
		t.Fatalf("BackfillEventContent: %v", err)
	}
	if converted != 2 {
		t.Errorf("converted = %d, want 2 (good + sealed raw)", converted)
	}
	var content []byte
	if err := db.store.pool.QueryRow(ctx, `SELECT content FROM events WHERE id = $1`, badID).Scan(&content); err != nil {
		t.Fatalf("read sealed content: %v", err)
	}
	if content == nil {
		t.Fatal("valid-JSON row was not sealed")
	}
	plain, err := db.key.OpenEventContent(badID, content)
	if err != nil {
		t.Fatalf("open sealed raw content: %v", err)
	}
	if !bytes.Equal(plain, rawBefore) {
		t.Errorf("sealed raw = %s, want the raw bytes unchanged %s", plain, rawBefore)
	}
	if !strings.Contains(logOut.String(), "skipped 1") {
		t.Errorf("backfill log = %q, want a skipped count", logOut.String())
	}
}

func TestMigration0011EventContentSchema(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	conn, err := db.store.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()

	for _, column := range []string{"data", "raw", "target"} {
		var nullable string
		if err := conn.QueryRow(ctx,
			`SELECT is_nullable FROM information_schema.columns
			 WHERE table_schema = current_schema() AND table_name = 'events' AND column_name = $1`,
			column).Scan(&nullable); err != nil {
			t.Fatalf("check events.%s nullability: %v", column, err)
		}
		if nullable != "YES" {
			t.Errorf("events.%s is_nullable = %q, want YES", column, nullable)
		}
	}
	var dataType, nullable string
	if err := conn.QueryRow(ctx,
		`SELECT data_type, is_nullable FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = 'events' AND column_name = 'content'`,
	).Scan(&dataType, &nullable); err != nil {
		t.Fatalf("check events.content: %v", err)
	}
	if dataType != "bytea" || nullable != "YES" {
		t.Errorf("events.content = %s nullable=%s, want bytea YES", dataType, nullable)
	}
	var indexColumns int
	if err := conn.QueryRow(ctx,
		`SELECT COUNT(*) FROM pg_index i
		 JOIN pg_class idx ON idx.oid = i.indexrelid
		 JOIN pg_class tbl ON tbl.oid = i.indrelid
		 JOIN pg_namespace n ON n.oid = tbl.relnamespace
		 JOIN pg_attribute a ON a.attrelid = tbl.oid AND a.attnum = ANY(i.indkey)
		 WHERE n.nspname = current_schema() AND idx.relname = 'events_received_at'
		   AND a.attname = 'received_at'`).Scan(&indexColumns); err != nil {
		t.Fatalf("check events_received_at index: %v", err)
	}
	if indexColumns == 0 {
		t.Error("events_received_at index on received_at is missing")
	}
}

func TestBackfillEventContentConvertsAndIsIdempotent(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	marker := "MARKER-" + "7f3a"
	email := "someone" + "@" + "example.org"
	secret := "sk-ant-" + "oat01-" + strings.Repeat("k", 12)

	first := testEvent(now, map[string]any{
		"prompt": "mail " + email + " with " + secret + " " + marker,
		marker:   "map key " + marker,
		"metadata": map[string]any{
			"user_id": `{"account_uuid":"account-raw-1","device_id":"device-raw-1"}`,
		},
	})
	first.Target = "curl " + marker + " " + email
	second := testEvent(now.Add(time.Millisecond), map[string]any{"prompt": "second"})
	insertPlaintextEvent(t, db, first)
	insertPlaintextEvent(t, db, second)

	converted, err := db.store.BackfillEventContent(ctx, db.key)
	if err != nil {
		t.Fatalf("BackfillEventContent: %v", err)
	}
	if converted != 2 {
		t.Errorf("first backfill converted = %d, want 2", converted)
	}

	for _, id := range []string{first.ID, second.ID} {
		var dataNull, rawNull, targetNull, contentNull bool
		if err := db.store.pool.QueryRow(ctx, `SELECT
			data IS NULL, raw IS NULL, target IS NULL, content IS NULL
			FROM events WHERE id = $1`, id).Scan(&dataNull, &rawNull, &targetNull, &contentNull); err != nil {
			t.Fatalf("read converted row %s: %v", id, err)
		}
		if !dataNull || !rawNull || !targetNull {
			t.Errorf("converted row %s still has plaintext columns: data=%v raw=%v target=%v",
				id, dataNull, rawNull, targetNull)
		}
		if contentNull {
			t.Errorf("converted row %s has content IS NULL", id)
		}
	}

	replayed, err := db.store.ReplayEvents(ctx, 0, "", "", 10)
	if err != nil {
		t.Fatalf("ReplayEvents after backfill: %v", err)
	}
	if len(replayed) != 2 {
		t.Fatalf("ReplayEvents returned %d rows, want 2", len(replayed))
	}
	var gotFirst event.Event
	for _, row := range replayed {
		if row.Event.ID == first.ID {
			gotFirst = row.Event
		}
	}
	blob, err := json.Marshal(gotFirst)
	if err != nil {
		t.Fatalf("marshal replayed event: %v", err)
	}
	text := string(blob)
	if !strings.Contains(text, marker) {
		t.Errorf("replayed event lost the marker: %s", text)
	}
	for _, forbidden := range []string{email, secret, "account-raw-1", "device-raw-1"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("replayed event contains %q: %s", forbidden, text)
		}
	}
	if !strings.Contains(text, db.key.PseudonymEmail(email)) {
		t.Errorf("replayed event lacks the email pseudonym: %s", text)
	}
	if !strings.Contains(gotFirst.Target, marker) || strings.Contains(gotFirst.Target, email) {
		t.Errorf("replayed target = %q, want marker and no email", gotFirst.Target)
	}
	if !strings.Contains(text, `[redacted:anthropic]`) {
		t.Errorf("replayed event lacks the redacted secret marker: %s", text)
	}

	// A second run must change nothing, including leaving each ciphertext byte
	// identical.
	before := make(map[string][]byte)
	rows, err := db.store.pool.Query(ctx, `SELECT id, content FROM events`)
	if err != nil {
		t.Fatalf("read content before second run: %v", err)
	}
	for rows.Next() {
		var id string
		var content []byte
		if err := rows.Scan(&id, &content); err != nil {
			rows.Close()
			t.Fatalf("scan content: %v", err)
		}
		before[id] = append([]byte(nil), content...)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("read content rows: %v", err)
	}

	converted, err = db.store.BackfillEventContent(ctx, db.key)
	if err != nil {
		t.Fatalf("second BackfillEventContent: %v", err)
	}
	if converted != 0 {
		t.Errorf("second backfill converted = %d, want 0", converted)
	}
	rows, err = db.store.pool.Query(ctx, `SELECT id, content FROM events`)
	if err != nil {
		t.Fatalf("read content after second run: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var content []byte
		if err := rows.Scan(&id, &content); err != nil {
			t.Fatalf("scan content: %v", err)
		}
		if !bytes.Equal(before[id], content) {
			t.Errorf("content for %s changed on the second backfill", id)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read content after second run: %v", err)
	}
}

func TestBackfillEventContentResumesAfterInterruption(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	var events []event.Event
	for i := 0; i < 3; i++ {
		ev := testEvent(base.Add(time.Duration(i)*time.Millisecond), map[string]any{"prompt": "p"})
		events = append(events, ev)
		insertPlaintextEvent(t, db, ev)
	}

	// Simulate a process stopping after converting one batch of two rows.
	converted, lastSeq, more, err := db.store.backfillEventContentBatch(ctx, db.key, 0, 2)
	if err != nil {
		t.Fatalf("first batch: %v", err)
	}
	if converted != 2 || !more || lastSeq <= 0 {
		t.Fatalf("first batch = (converted=%d, lastSeq=%d, more=%v), want 2, positive, true",
			converted, lastSeq, more)
	}
	var remaining int
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM events WHERE content IS NULL`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining plaintext rows: %v", err)
	}
	if remaining != 1 {
		t.Fatalf("remaining plaintext rows after interrupted batch = %d, want 1", remaining)
	}

	// A fresh run finishes the unconverted row and leaves the first two alone.
	converted, err = db.store.BackfillEventContent(ctx, db.key)
	if err != nil {
		t.Fatalf("resumed BackfillEventContent: %v", err)
	}
	if converted != 1 {
		t.Errorf("resumed backfill converted = %d, want 1", converted)
	}
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM events WHERE content IS NULL`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining plaintext rows: %v", err)
	}
	if remaining != 0 {
		t.Errorf("plaintext rows remaining after resumed backfill = %d, want 0", remaining)
	}
	replayed, err := db.store.ReplayEvents(ctx, 0, "", "", 10)
	if err != nil {
		t.Fatalf("ReplayEvents after resumed backfill: %v", err)
	}
	if len(replayed) != len(events) {
		t.Errorf("ReplayEvents returned %d rows, want %d", len(replayed), len(events))
	}
}

func TestBackfillEventContentWithoutKeyDoesNothing(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ev := testEvent(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC), map[string]any{"prompt": "plain"})
	insertPlaintextEvent(t, db, ev)

	if _, err := db.store.BackfillEventContent(ctx, nil); !errors.Is(err, ErrEventKeyMissing) {
		t.Fatalf("BackfillEventContent(nil) error = %v, want ErrEventKeyMissing", err)
	}
	var contentNull bool
	if err := db.store.pool.QueryRow(ctx,
		`SELECT content IS NULL FROM events WHERE id = $1`, ev.ID).Scan(&contentNull); err != nil {
		t.Fatalf("read plaintext row: %v", err)
	}
	if !contentNull {
		t.Error("BackfillEventContent(nil) changed a plaintext row")
	}
}

func TestReplayEventContentFailsSafely(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	marker := "MARKER-" + "7f3a"
	a := testEvent(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC), map[string]any{"prompt": marker + " a"})
	b := testEvent(time.Date(2026, 12, 10, 9, 0, 1, 0, time.UTC), map[string]any{"prompt": marker + " b"})
	stored, err := db.store.InsertEvents(ctx, []event.Event{a, b}, 0)
	if err != nil {
		t.Fatalf("InsertEvents: %v", err)
	}
	if len(stored) != 2 {
		t.Fatalf("InsertEvents returned %d rows, want 2", len(stored))
	}
	seqA, seqB := stored[0].Seq, stored[1].Seq

	assertSafeReplayError := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("ReplayEvents succeeded where content should fail to open")
		}
		if strings.Contains(err.Error(), marker) {
			t.Errorf("ReplayEvents error contains event content: %v", err)
		}
	}

	t.Run("tampered content byte", func(t *testing.T) {
		var content []byte
		if err := db.store.pool.QueryRow(ctx,
			`SELECT content FROM events WHERE id = $1`, a.ID).Scan(&content); err != nil {
			t.Fatalf("read content: %v", err)
		}
		tampered := append([]byte(nil), content...)
		tampered[len(tampered)-1] ^= 0x01
		if _, err := db.store.pool.Exec(ctx,
			`UPDATE events SET content = $1 WHERE id = $2`, tampered, a.ID); err != nil {
			t.Fatalf("tamper content: %v", err)
		}
		_, err := db.store.ReplayEvents(ctx, 0, "", "", 10)
		assertSafeReplayError(t, err)
		// Restore the row for the later cases.
		if _, err := db.store.pool.Exec(ctx,
			`UPDATE events SET content = $1 WHERE id = $2`, content, a.ID); err != nil {
			t.Fatalf("restore content: %v", err)
		}
	})

	t.Run("wrong key", func(t *testing.T) {
		db.store.SetEventKey(newStoreTestKey(t))
		_, err := db.store.ReplayEvents(ctx, 0, "", "", 10)
		assertSafeReplayError(t, err)
		db.store.SetEventKey(db.key)
	})

	t.Run("content copied onto another row ID", func(t *testing.T) {
		if _, err := db.store.pool.Exec(ctx,
			`UPDATE events SET content = (SELECT content FROM events WHERE id = $1) WHERE id = $2`,
			a.ID, b.ID); err != nil {
			t.Fatalf("copy content: %v", err)
		}
		_, err := db.store.ReplayEvents(ctx, seqA, "", "", 10)
		assertSafeReplayError(t, err)
		if seqB <= seqA {
			t.Fatalf("test setup: seqB = %d, want > seqA = %d", seqB, seqA)
		}
	})

	t.Run("missing content", func(t *testing.T) {
		if _, err := db.store.pool.Exec(ctx,
			`UPDATE events SET content = NULL WHERE id = $1`, b.ID); err != nil {
			t.Fatalf("clear content: %v", err)
		}
		var logOut bytes.Buffer
		db.store.log = &logOut
		replayed, err := db.store.ReplayEvents(ctx, 0, "", "", 10)
		if err != nil {
			t.Fatalf("ReplayEvents across a NULL-content row: %v", err)
		}
		if len(replayed) != 1 || replayed[0].Event.ID != a.ID {
			t.Errorf("ReplayEvents rows = %v, want only the row with content", idsOf(replayed))
		}
		if !strings.Contains(logOut.String(), "skipped 1") {
			t.Errorf("replay log = %q, want a skipped count", logOut.String())
		}
	})
}

func TestReplayEventContentIDMismatchDirect(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ev := testEvent(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC), map[string]any{"prompt": "MARKER-" + "7f3a"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{ev}, 0); err != nil {
		t.Fatalf("InsertEvents: %v", err)
	}
	var content []byte
	if err := db.store.pool.QueryRow(ctx, `SELECT content FROM events WHERE id = $1`, ev.ID).Scan(&content); err != nil {
		t.Fatalf("read content: %v", err)
	}
	// Open with the wrong event ID fails authentication.
	if _, err := db.key.OpenEventContent("evt_wrong_id", content); err == nil {
		t.Fatal("OpenEventContent with the wrong event ID succeeded")
	} else if strings.Contains(err.Error(), "MARKER") {
		t.Errorf("OpenEventContent error contains content: %v", err)
	}
	// Seal event JSON whose ID differs from the row's ID, authenticated with
	// the row ID so opening succeeds, then check ReplayEvents rejects the ID
	// mismatch.
	wrong := ev
	wrong.ID = event.NewID()
	for wrong.ID == ev.ID {
		wrong.ID = event.NewID()
	}
	otherPlain, err := wrong.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	bad, err := db.key.SealEventContent(ev.ID, otherPlain)
	if err != nil {
		t.Fatalf("SealEventContent: %v", err)
	}
	if _, err := db.store.pool.Exec(ctx, `UPDATE events SET content = $1 WHERE id = $2`, bad, ev.ID); err != nil {
		t.Fatalf("store mismatched content: %v", err)
	}
	_, err = db.store.ReplayEvents(ctx, 0, "", "", 10)
	if err == nil {
		t.Fatal("ReplayEvents accepted content whose event ID differs from the row ID")
	}
	if strings.Contains(err.Error(), "MARKER") {
		t.Errorf("ReplayEvents ID mismatch error contains content: %v", err)
	}
}

func TestPurgeEventsUsesReceivedAtNotTS(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Old client timestamp, but the hub received it just now: it must stay.
	oldTS := testEvent(now.Add(-60*24*time.Hour), map[string]any{"prompt": "old ts"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{oldTS}, 0); err != nil {
		t.Fatalf("InsertEvents old ts: %v", err)
	}
	// Fresh client timestamp, but the hub received it 60 days ago: it goes.
	oldReceived := testEvent(now, map[string]any{"prompt": "old received"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{oldReceived}, 0); err != nil {
		t.Fatalf("InsertEvents old received: %v", err)
	}
	if _, err := db.store.pool.Exec(ctx,
		`UPDATE events SET received_at = now() - interval '60 days' WHERE id = $1`, oldReceived.ID); err != nil {
		t.Fatalf("age received_at: %v", err)
	}

	removed, err := db.store.PurgeEvents(ctx, now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("PurgeEvents: %v", err)
	}
	if removed != 1 {
		t.Errorf("PurgeEvents removed %d rows, want 1", removed)
	}
	replayed, err := db.store.ReplayEvents(ctx, 0, "", "", 10)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	if len(replayed) != 1 || replayed[0].Event.ID != oldTS.ID {
		t.Errorf("remaining events = %v, want only the fresh received_at event", idsOf(replayed))
	}
}

func idsOf(rows []StoredEvent) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = row.Event.ID
	}
	return out
}

func TestPurgeEventsBatched(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	const total = 25000
	if _, err := db.store.pool.Exec(ctx, `INSERT INTO events
		(id, ts, machine, harness, kind, source, received_at)
		SELECT 'evt_purge_' || g, now(), 'laptop', 'claude-code', 'prompt', 'hook',
			now() - interval '60 days'
		FROM generate_series(1, $1) AS g`, total); err != nil {
		t.Fatalf("insert old events: %v", err)
	}

	var batches []int64
	oldHook := eventPurgeBatchHook
	eventPurgeBatchHook = func(n int64) { batches = append(batches, n) }
	t.Cleanup(func() { eventPurgeBatchHook = oldHook })

	removed, err := db.store.PurgeEvents(ctx, now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("PurgeEvents: %v", err)
	}
	if removed != total {
		t.Errorf("PurgeEvents removed %d rows, want %d", removed, total)
	}
	positive := 0
	var sum int64
	for _, n := range batches {
		if n > eventPurgeBatchSize {
			t.Errorf("one purge statement removed %d rows, cap is %d", n, eventPurgeBatchSize)
		}
		if n > 0 {
			positive++
			sum += n
		}
	}
	if positive < 3 {
		t.Errorf("purge used %d non-empty statements %v, want several batches", positive, batches)
	}
	if sum != total {
		t.Errorf("batch counts sum to %d, want %d (%v)", sum, total, batches)
	}
	var remaining int
	if err := db.store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM events`).Scan(&remaining); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if remaining != 0 {
		t.Errorf("events remaining after purge = %d, want 0", remaining)
	}
}

func TestEventKeyMissingRefusesStoreOperations(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	db.store.SetEventKey(nil)
	ev := testEvent(time.Now(), map[string]any{"prompt": "x"})
	if _, err := db.store.InsertEvents(ctx, []event.Event{ev}, 0); !errors.Is(err, ErrEventKeyMissing) {
		t.Errorf("InsertEvents without key error = %v, want ErrEventKeyMissing", err)
	}
	if _, err := db.store.ReplayEvents(ctx, 0, "", "", 10); !errors.Is(err, ErrEventKeyMissing) {
		t.Errorf("ReplayEvents without key error = %v, want ErrEventKeyMissing", err)
	}
	var count int
	if err := db.store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM events`).Scan(&count); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if count != 0 {
		t.Errorf("store stored %d events without a key, want 0", count)
	}
}
