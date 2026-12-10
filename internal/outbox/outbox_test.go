package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"github.com/avislash/crucible/internal/event"
)

const testSession = "cs_0123456789abcdef"

func testEvent(ts time.Time, kind event.Kind, session string, data map[string]any) event.Event {
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(ts),
		Machine: "laptop",
		Session: session,
		Harness: "claude-code",
		Kind:    kind,
		Source:  "claude",
		Data:    data,
	}
}

func newTestOutbox(t *testing.T, mutate func(*Config)) *Outbox {
	t.Helper()
	cfg := Config{
		Path: filepath.Join(t.TempDir(), "state", "crucible", "outbox.db"),
		Log:  io.Discard,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	ob, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := ob.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return ob
}

func eventIDs(events []event.Event) []string {
	ids := make([]string, len(events))
	for i, ev := range events {
		ids[i] = ev.ID
	}
	return ids
}

func requireIDs(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s has %d events, want %d: got %v", label, len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s event %d = %q, want %q", label, i, got[i], want[i])
		}
	}
}

func TestOrderAcrossBatchesAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "crucible", "outbox.db")
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	ob, err := Open(Config{Path: path, Log: io.Discard, Now: clock})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var want []string
	for batch := 0; batch < 5; batch++ {
		events := make([]event.Event, 0, 3)
		for i := 0; i < 3; i++ {
			ev := testEvent(now.Add(time.Duration(batch*3+i)*time.Millisecond), event.KindPrompt, testSession,
				map[string]any{"prompt": fmt.Sprintf("batch-%d-event-%d", batch, i)})
			events = append(events, ev)
			want = append(want, ev.ID)
		}
		if err := ob.Store(context.Background(), events); err != nil {
			t.Fatalf("Store batch %d: %v", batch, err)
		}
	}
	if err := ob.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(Config{Path: path, Log: io.Discard, Now: clock})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	recent, err := reopened.Recent(100)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	requireIDs(t, "Recent", eventIDs(recent), want)

	var next []string
	after := int64(0)
	for {
		records, err := reopened.Next(after, 4)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if len(records) == 0 {
			break
		}
		for _, record := range records {
			next = append(next, record.Event.ID)
			after = record.Seq
		}
	}
	requireIDs(t, "Next", next, want)
}

func TestRecentReturnsLastNOldestFirst(t *testing.T) {
	ob := newTestOutbox(t, nil)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	var all []event.Event
	for i := 0; i < 6; i++ {
		ev := testEvent(now.Add(time.Duration(i)*time.Second), event.KindPrompt, testSession,
			map[string]any{"prompt": fmt.Sprintf("p%d", i)})
		all = append(all, ev)
	}
	if err := ob.Store(context.Background(), all); err != nil {
		t.Fatalf("Store: %v", err)
	}

	recent, err := ob.Recent(2)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	requireIDs(t, "Recent(2)", eventIDs(recent), eventIDs(all[4:]))

	none, err := ob.Recent(0)
	if err != nil {
		t.Fatalf("Recent(0): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("Recent(0) returned %d events", len(none))
	}
}

func TestSizeCapRecordsOneGap(t *testing.T) {
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.Now = func() time.Time { return now }
	})

	const count = 10
	events := make([]event.Event, 0, count)
	sizes := make([]int64, 0, count)
	var total int64
	for i := 0; i < count; i++ {
		ev := testEvent(now.Add(time.Duration(i)*time.Millisecond), event.KindPrompt, testSession,
			map[string]any{"prompt": strings.Repeat("a", 200), "index": i})
		events = append(events, ev)
		encoded, err := marshalNoEscape(ev.Data)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		size := int64(len(encoded)) + rowOverhead
		sizes = append(sizes, size)
		total += size
	}

	maxBytes := total / 2
	// The trim target is fixed at 90% of the cap. Do not use sizeTrimPercent
	// here: a mutant that trims to 100% must fail this test.
	target := maxBytes * 9 / 10
	wantDropped := 0
	remaining := total
	for remaining > target && wantDropped < len(sizes) {
		remaining -= sizes[wantDropped]
		wantDropped++
	}
	ob.maxBytes = maxBytes

	if err := ob.Store(context.Background(), events); err != nil {
		t.Fatalf("Store: %v", err)
	}

	recent, err := ob.Recent(count + 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	var gaps []event.Event
	var survivors []string
	for _, ev := range recent {
		if ev.Kind == event.KindGap {
			gaps = append(gaps, ev)
			continue
		}
		survivors = append(survivors, ev.ID)
	}
	if len(gaps) != 1 {
		t.Fatalf("Recent has %d gap events, want exactly 1", len(gaps))
	}
	gap := gaps[0]
	if got := gap.Data["reason"]; got != "size" {
		t.Errorf("gap reason = %v, want size", got)
	}
	if got, ok := gap.Data["dropped"].(float64); !ok || int(got) != wantDropped {
		t.Errorf("gap dropped = %v, want %d", gap.Data["dropped"], wantDropped)
	}
	if got := gap.Data["from"]; got != events[0].TS.Time.UTC().Format(tsLayout) {
		t.Errorf("gap from = %v, want %v", got, events[0].TS)
	}
	if got := gap.Data["to"]; got != events[wantDropped-1].TS.Time.UTC().Format(tsLayout) {
		t.Errorf("gap to = %v, want %v", got, events[wantDropped-1].TS)
	}
	if gap.Session != events[0].Session {
		t.Errorf("gap session = %q, want the first dropped event's %q", gap.Session, events[0].Session)
	}
	requireIDs(t, "size survivors", survivors, eventIDs(events[wantDropped:]))
}

func TestAgeCapRecordsOneGap(t *testing.T) {
	base := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	now := base
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = time.Hour
		cfg.Now = func() time.Time { return now }
	})

	old := make([]event.Event, 0, 3)
	for i := 0; i < 3; i++ {
		// Inside the cap when stored, outside it after the clock advances.
		old = append(old, testEvent(base.Add(-30*time.Minute).Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": fmt.Sprintf("old-%d", i)}))
	}
	fresh := make([]event.Event, 0, 4)
	for i := 0; i < 4; i++ {
		fresh = append(fresh, testEvent(base.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": fmt.Sprintf("fresh-%d", i)}))
	}
	all := append(append([]event.Event{}, old...), fresh...)
	if err := ob.Store(context.Background(), all); err != nil {
		t.Fatalf("Store: %v", err)
	}

	// The size cap is far away, so storing alone must not record a gap.
	recent, err := ob.Recent(100)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	for _, ev := range recent {
		if ev.Kind == event.KindGap {
			t.Fatal("Store recorded a gap before the age trim")
		}
	}

	now = base.Add(45 * time.Minute) // cutoff is base-15m: the old events are out.
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}

	recent, err = ob.Recent(100)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	var gaps []event.Event
	var survivors []string
	for _, ev := range recent {
		if ev.Kind == event.KindGap {
			gaps = append(gaps, ev)
			continue
		}
		survivors = append(survivors, ev.ID)
	}
	if len(gaps) != 1 {
		t.Fatalf("Recent has %d gap events, want exactly 1", len(gaps))
	}
	gap := gaps[0]
	if got := gap.Data["reason"]; got != "age" {
		t.Errorf("gap reason = %v, want age", got)
	}
	if got, ok := gap.Data["dropped"].(float64); !ok || int(got) != len(old) {
		t.Errorf("gap dropped = %v, want %d", gap.Data["dropped"], len(old))
	}
	if got := gap.Data["from"]; got != old[0].TS.Time.UTC().Format(tsLayout) {
		t.Errorf("gap from = %v, want %v", got, old[0].TS)
	}
	if got := gap.Data["to"]; got != old[len(old)-1].TS.Time.UTC().Format(tsLayout) {
		t.Errorf("gap to = %v, want %v", got, old[len(old)-1].TS)
	}
	requireIDs(t, "age survivors", survivors, eventIDs(fresh))
}

func TestLargePayloadIsTruncatedToValidJSON(t *testing.T) {
	cases := []struct {
		name string
		unit string
	}{
		{name: "ascii", unit: "x"},
		{name: "utf8", unit: "日"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ob := newTestOutbox(t, nil)
			big := strings.Repeat(tc.unit, 6<<20/len(tc.unit))
			ev := testEvent(time.Now(), event.KindToolStart, testSession, map[string]any{
				"tool":   "Read",
				"output": big,
			})
			if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
				t.Fatalf("Store: %v", err)
			}
			recent, err := ob.Recent(1)
			if err != nil {
				t.Fatalf("Recent: %v", err)
			}
			if len(recent) != 1 {
				t.Fatalf("Recent returned %d events", len(recent))
			}
			data := recent[0].Data
			if got := data[outboxTruncatedKey]; got != true {
				t.Errorf("%s = %v, want true", outboxTruncatedKey, got)
			}
			original, ok := data["original_bytes"].(float64)
			if !ok || int(original) <= maxPayloadBytes {
				t.Errorf("original_bytes = %v, want more than %d", data["original_bytes"], maxPayloadBytes)
			}
			output, ok := data["output"].(string)
			if !ok {
				t.Fatalf("output = %T, want a string", data["output"])
			}
			if !utf8.ValidString(output) {
				t.Error("truncated output is not valid UTF-8")
			}
			if len(output) >= len(big) {
				t.Errorf("output was not truncated: %d bytes", len(output))
			}
			if !strings.HasPrefix(big, output) {
				t.Error("truncated output is not a prefix of the original")
			}
			encoded, err := marshalNoEscape(data)
			if err != nil {
				t.Fatalf("marshal truncated data: %v", err)
			}
			if !json.Valid(encoded) {
				t.Error("stored data is not valid JSON")
			}
			if len(encoded) > maxPayloadBytes {
				t.Errorf("stored data is %d bytes, want at most %d", len(encoded), maxPayloadBytes)
			}
		})
	}
}

func TestCompressedPayloadRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "crucible", "outbox.db")
	ob, err := Open(Config{Path: path, Log: io.Discard})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	prompt := strings.Repeat("a", 100<<10)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": prompt})
	if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
		t.Fatalf("Store: %v", err)
	}

	var compressed int
	if err := ob.db.QueryRowContext(context.Background(), `SELECT compressed FROM events WHERE id = ?`, ev.ID).Scan(&compressed); err != nil {
		t.Fatalf("read compressed flag: %v", err)
	}
	if compressed != 1 {
		t.Errorf("compressed = %d, want 1 for a 100 KiB payload", compressed)
	}
	var payloads int
	if err := ob.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM payloads`).Scan(&payloads); err != nil {
		t.Fatalf("count payloads: %v", err)
	}
	if payloads != 1 {
		t.Errorf("payloads table has %d rows, want 1", payloads)
	}

	if err := ob.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(Config{Path: path, Log: io.Discard})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	recent, err := reopened.Recent(1)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recent) != 1 {
		t.Fatalf("Recent returned %d events", len(recent))
	}
	if got, _ := recent[0].Data["prompt"].(string); got != prompt {
		t.Errorf("round-tripped prompt length = %d, want %d", len(got), len(prompt))
	}
}

func TestSmallPayloadIsStoredInline(t *testing.T) {
	ob := newTestOutbox(t, nil)
	prompt := strings.Repeat("a", 1000)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": prompt})
	if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	var compressed int
	if err := ob.db.QueryRowContext(context.Background(), `SELECT compressed FROM events WHERE id = ?`, ev.ID).Scan(&compressed); err != nil {
		t.Fatalf("read compressed flag: %v", err)
	}
	if compressed != 0 {
		t.Errorf("compressed = %d, want 0 for a 1000-byte payload", compressed)
	}
	recent, err := ob.Recent(1)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if got, _ := recent[0].Data["prompt"].(string); got != prompt {
		t.Errorf("round-tripped prompt length = %d, want %d", len(got), len(prompt))
	}
}

func TestFileModesArePrivate(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)

	base := t.TempDir()
	path := filepath.Join(base, "state", "crucible", "outbox.db")
	ob, err := Open(Config{Path: path, Log: io.Discard})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = ob.Close() }()

	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "hello"})
	if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
		t.Fatalf("Store: %v", err)
	}

	dir := filepath.Dir(path)
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat folder: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Errorf("folder mode = %04o, want 0700", perm)
	}
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatalf("stat %s: %v", file, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", filepath.Base(file), perm)
		}
	}
}

func TestNextAndAck(t *testing.T) {
	ob := newTestOutbox(t, nil)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	var events []event.Event
	for i := 0; i < 5; i++ {
		events = append(events, testEvent(now.Add(time.Duration(i)*time.Second), event.KindPrompt, testSession,
			map[string]any{"prompt": fmt.Sprintf("p%d", i)}))
	}
	if err := ob.Store(context.Background(), events); err != nil {
		t.Fatalf("Store: %v", err)
	}

	first, err := ob.Next(0, 2)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(first) != 2 || first[0].Event.ID != events[0].ID || first[1].Event.ID != events[1].ID {
		t.Fatalf("Next(0, 2) = %+v", first)
	}
	if err := ob.Ack(first[1].Seq); err != nil {
		t.Fatalf("Ack: %v", err)
	}

	rest, err := ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next after ack: %v", err)
	}
	if len(rest) != 3 {
		t.Fatalf("Next after ack returned %d events, want 3", len(rest))
	}
	requireIDs(t, "rest", []string{rest[0].Event.ID, rest[1].Event.ID, rest[2].Event.ID}, eventIDs(events[2:]))

	count, err := ob.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count != 3 {
		t.Errorf("Count = %d, want 3", count)
	}
	if err := ob.Ack(rest[2].Seq); err != nil {
		t.Fatalf("Ack all: %v", err)
	}
	count, err = ob.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count != 0 {
		t.Errorf("Count after acking everything = %d, want 0", count)
	}
}

func TestAckDeletesPayloads(t *testing.T) {
	ob := newTestOutbox(t, nil)
	prompt := strings.Repeat("a", 100<<10)
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": prompt})
	if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	records, err := ob.Next(0, 1)
	if err != nil || len(records) != 1 {
		t.Fatalf("Next = %v, %v", records, err)
	}
	if err := ob.Ack(records[0].Seq); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	var payloads int
	if err := ob.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM payloads`).Scan(&payloads); err != nil {
		t.Fatalf("count payloads: %v", err)
	}
	if payloads != 0 {
		t.Errorf("payloads table still has %d rows", payloads)
	}
}

func TestStoreFailureDropsRowAndRecordsGap(t *testing.T) {
	var log bytes.Buffer
	ob := newTestOutbox(t, func(cfg *Config) { cfg.Log = &log })

	now := time.Now()
	const secret = "payload-must-not-reach-the-log"
	first := testEvent(now, event.KindPrompt, testSession, map[string]any{"prompt": secret})
	second := testEvent(now.Add(time.Millisecond), event.KindPrompt, testSession, map[string]any{"prompt": secret})
	// A duplicate ID makes the second row fail inside its transaction; the
	// first row is still stored and the failed row becomes a write gap.
	second.ID = first.ID

	if err := ob.Store(context.Background(), []event.Event{first, second}); err != nil {
		t.Fatalf("Store returned %v; it handles row failures itself", err)
	}
	// The next successful batch carries the pending write gap.
	next := testEvent(now.Add(2*time.Millisecond), event.KindPrompt, testSession, map[string]any{"prompt": "next"})
	if err := ob.Store(context.Background(), []event.Event{next}); err != nil {
		t.Fatalf("Store next: %v", err)
	}

	recent, readErr := ob.Recent(10)
	if readErr != nil {
		t.Fatalf("Recent: %v", readErr)
	}
	if len(recent) != 3 {
		t.Fatalf("Recent returned %d events, want first + gap + next", len(recent))
	}
	if recent[0].ID != first.ID {
		t.Errorf("first stored event = %q, want %q", recent[0].ID, first.ID)
	}
	gap := recent[1]
	if gap.Kind != event.KindGap {
		t.Fatalf("kind = %q, want gap", gap.Kind)
	}
	if got := gap.Data["reason"]; got != "write" {
		t.Errorf("gap reason = %v, want write", got)
	}
	if got, ok := gap.Data["dropped"].(float64); !ok || int(got) != 1 {
		t.Errorf("gap dropped = %v, want 1", gap.Data["dropped"])
	}
	if gap.Session != second.Session {
		t.Errorf("gap session = %q, want %q", gap.Session, second.Session)
	}
	if recent[2].ID != next.ID {
		t.Errorf("last stored event = %q, want %q", recent[2].ID, next.ID)
	}
	if strings.Contains(log.String(), secret) {
		t.Errorf("write-failure log contains payload data:\n%s", log.String())
	}
}

func TestSizeTrimReadsSessionlessGap(t *testing.T) {
	now := time.Now()
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = 500
		cfg.Now = func() time.Time { return now }
	})

	// A sessionless gap for the same reason must be read (NULL session) and
	// folded into the new gap rather than failing the trim.
	oldGap := event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(now.Add(-time.Second)),
		Machine: "laptop",
		Session: "",
		Harness: "crucible",
		Kind:    event.KindGap,
		Source:  "crucible",
		Data: map[string]any{
			"dropped": 7,
			"from":    event.NewTimestamp(now.Add(-2 * time.Second)),
			"to":      event.NewTimestamp(now.Add(-time.Second)),
			"reason":  "size",
		},
	}
	if err := ob.Store(context.Background(), []event.Event{oldGap}); err != nil {
		t.Fatalf("Store gap: %v", err)
	}

	const count = 10
	events := make([]event.Event, 0, count)
	for i := 0; i < count; i++ {
		events = append(events, testEvent(now.Add(time.Duration(i)*time.Millisecond), event.KindPrompt, testSession,
			map[string]any{"prompt": strings.Repeat("a", 100)}))
	}
	if err := ob.Store(context.Background(), events); err != nil {
		t.Fatalf("Store events: %v", err)
	}

	records, err := ob.Next(0, count+10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var gaps []Record
	var survivors int
	for _, record := range records {
		if record.Event.Kind == event.KindGap {
			gaps = append(gaps, record)
			continue
		}
		survivors++
	}
	if len(gaps) != 1 {
		t.Fatalf("found %d gap events, want exactly 1", len(gaps))
	}
	gap := gaps[0].Event
	if got := gap.Data["reason"]; got != "size" {
		t.Errorf("gap reason = %v, want size", got)
	}
	wantDropped := 7 + (count - survivors)
	if got, ok := gap.Data["dropped"].(float64); !ok || int(got) != wantDropped {
		t.Errorf("gap dropped = %v, want %d", gap.Data["dropped"], wantDropped)
	}
	if gap.Session != testSession {
		t.Errorf("gap session = %q, want the first dropped event's %q", gap.Session, testSession)
	}
}

func TestSessionlessGapRoundTrips(t *testing.T) {
	ob := newTestOutbox(t, nil)
	now := time.Now()
	gap := event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(now),
		Machine: "laptop",
		Session: "",
		Harness: "crucible",
		Kind:    event.KindGap,
		Source:  "crucible",
		Data: map[string]any{
			"dropped": 2,
			"from":    event.NewTimestamp(now.Add(-time.Second)),
			"to":      event.NewTimestamp(now),
			"reason":  "limit",
		},
	}
	if err := gap.Validate(); err != nil {
		t.Fatalf("Validate sessionless gap: %v", err)
	}
	if err := ob.Store(context.Background(), []event.Event{gap}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	recent, err := ob.Recent(1)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recent) != 1 {
		t.Fatalf("Recent returned %d events", len(recent))
	}
	if recent[0].Session != "" {
		t.Errorf("session = %q, want empty", recent[0].Session)
	}
	if got := recent[0].Data["dropped"]; got != float64(2) {
		t.Errorf("dropped = %v, want 2", got)
	}
	encoded, err := marshalNoEscape(recent[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"session":null`) {
		t.Errorf("sessionless gap was not encoded as null: %s", encoded)
	}
}

// TestTrimGapIDOrderMatchesSequence covers the in-order case. The no-room
// case, where a fresh ID may sort out of order, is covered by
// TestNoRoomGapIDDoesNotRewriteIDs.
func TestTrimGapIDOrderMatchesSequence(t *testing.T) {
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 1000 * time.Hour
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})
	events := make([]event.Event, 0, 6)
	for i := 0; i < 6; i++ {
		events = append(events, testEvent(now.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": strings.Repeat("a", 200)}))
		// Give the next ID a different millisecond so the gap has room.
		time.Sleep(time.Millisecond)
	}
	storeEvents(t, ob, events)
	ob.maxBytes = ob.storedBytes * 3 / 4
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	records, err := ob.Next(0, 100)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var gap bool
	for i, record := range records {
		if record.Event.Kind == event.KindGap {
			gap = true
		}
		if i > 0 && record.Seq <= records[i-1].Seq {
			t.Errorf("sequence %d came after %d", record.Seq, records[i-1].Seq)
		}
		if i > 0 && record.Event.ID <= records[i-1].Event.ID {
			t.Errorf("ID %q came after %q in sequence order", record.Event.ID, records[i-1].Event.ID)
		}
	}
	if !gap {
		t.Error("size trim did not record a gap")
	}
}

// TestRejectGapIDOrderMatchesSequence covers the in-order case. The no-room
// case is covered by TestNoRoomGapIDDoesNotRewriteIDs.
func TestRejectGapIDOrderMatchesSequence(t *testing.T) {
	ob := newTestOutbox(t, nil)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	events := make([]event.Event, 0, 3)
	for i := 0; i < 3; i++ {
		events = append(events, testEvent(now.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": fmt.Sprintf("p%d", i)}))
		time.Sleep(time.Millisecond)
	}
	storeEvents(t, ob, events)

	records, err := ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var mid Record
	for _, record := range records {
		if record.Event.ID == events[1].ID {
			mid = record
		}
	}
	if mid.Event.ID == "" {
		t.Fatal("did not find the middle event")
	}
	if err := ob.Reject(context.Background(), mid.Seq, mid.Event, "rejected"); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	records, err = ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next after reject: %v", err)
	}
	var gap bool
	for i, record := range records {
		if record.Event.Kind == event.KindGap {
			gap = true
		}
		if i > 0 && record.Event.ID <= records[i-1].Event.ID {
			t.Errorf("ID %q came after %q in sequence order", record.Event.ID, records[i-1].Event.ID)
		}
	}
	if !gap {
		t.Error("Reject did not record a gap")
	}
}

func adjacentEventID(t *testing.T, ms uint64, entropy byte) string {
	t.Helper()
	var e [10]byte
	e[9] = entropy
	u, err := ulid.New(ms, bytes.NewReader(e[:]))
	if err != nil {
		t.Fatalf("ulid.New: %v", err)
	}
	return "evt_" + u.String()
}

func testEventWithID(id string, ts time.Time, data map[string]any) event.Event {
	ev := testEvent(ts, event.KindPrompt, testSession, data)
	ev.ID = id
	return ev
}

// TestNoRoomGapIDDoesNotRewriteIDs forces adjacent neighbour ULIDs. The gap
// cannot sort between them, so it gets a fresh ID and may sort out of order.
// Sequence order is authoritative; no existing row's ID may change, the gap
// must still be stored at the boundary, and the trim must not be deferred.
func TestNoRoomGapIDDoesNotRewriteIDs(t *testing.T) {
	var log bytes.Buffer
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 10 * time.Second
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
		cfg.Log = &log
	})
	ms := uint64(now.UnixMilli())
	old := now.Add(-20 * time.Second)

	first := []event.Event{
		testEventWithID(adjacentEventID(t, ms, 1), now, map[string]any{"prompt": "young-1"}),
		testEventWithID(adjacentEventID(t, ms, 2), old, map[string]any{"prompt": "old-1"}),
		testEventWithID(adjacentEventID(t, ms, 3), now, map[string]any{"prompt": "young-2"}),
	}
	storeEvents(t, ob, first)
	// A forwarder batch covers the young row at seq 3. The old reassignment
	// path deferred the whole trim while a batch was in flight; with IDs
	// immutable the trim must run anyway and place the gap at seq 2.
	ob.setInflight(3, 3)
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("first Trim: %v", err)
	}
	ob.clearInflight()
	records, err := ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("after first trim outbox has %d records, want 3", len(records))
	}
	if records[0].Event.ID != first[0].ID || records[2].Event.ID != first[2].ID {
		t.Errorf("trim rewrote an existing ID: got %q and %q, want %q and %q",
			records[0].Event.ID, records[2].Event.ID, first[0].ID, first[2].ID)
	}
	if records[1].Event.Kind != event.KindGap || records[1].Seq != 2 {
		t.Errorf("gap = kind %q seq %d, want gap at boundary seq 2", records[1].Event.Kind, records[1].Seq)
	}

	// A second no-room trim within 10 s must not add another log line.
	second := []event.Event{
		testEventWithID(adjacentEventID(t, ms, 4), now, map[string]any{"prompt": "young-3"}),
		testEventWithID(adjacentEventID(t, ms, 5), old, map[string]any{"prompt": "old-2"}),
		testEventWithID(adjacentEventID(t, ms, 6), now, map[string]any{"prompt": "young-4"}),
	}
	storeEvents(t, ob, second)
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("second Trim: %v", err)
	}
	records, err = ob.Next(0, 10)
	if err != nil {
		t.Fatalf("Next after second trim: %v", err)
	}
	// The second age trim folds the first age gap (seq 2) into the new gap at
	// seq 5, so the surviving records are the four young rows and one gap.
	if len(records) != 5 {
		t.Fatalf("after second trim outbox has %d records, want 5", len(records))
	}
	wantIDs := []string{first[0].ID, first[2].ID, second[0].ID, "", second[2].ID}
	for i, want := range wantIDs {
		if records[i].Event.Kind == event.KindGap {
			if records[i].Seq != 5 {
				t.Errorf("gap at record %d has seq %d, want 5", i, records[i].Seq)
			}
			continue
		}
		if records[i].Event.ID != want {
			t.Errorf("record %d ID = %q, want unchanged %q", i, records[i].Event.ID, want)
		}
	}
	if got := strings.Count(log.String(), "out of order"); got != 1 {
		t.Errorf("out-of-order gap logged %d times, want once in 10 s", got)
	}
}
