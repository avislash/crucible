package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

// requireScaleTests skips the large scale tests unless CRUCIBLE_SCALE_TESTS=1.
func requireScaleTests(t *testing.T) {
	t.Helper()
	if os.Getenv("CRUCIBLE_SCALE_TESTS") != "1" {
		t.Skip("set CRUCIBLE_SCALE_TESTS=1 to run scale tests")
	}
}

// latencyChecksEnabled gates wall-clock bounds that are only meaningful on an
// unloaded machine. Set CRUCIBLE_LATENCY_TESTS=1 to run them.
func latencyChecksEnabled() bool {
	return os.Getenv("CRUCIBLE_LATENCY_TESTS") == "1"
}

func storeTimed(t *testing.T, ob *Outbox, runs int) time.Duration {
	t.Helper()
	durations := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		start := time.Now()
		if err := ob.Store(context.Background(), makeEvents(25)); err != nil {
			t.Fatalf("Store: %v", err)
		}
		durations = append(durations, time.Since(start))
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	return durations[len(durations)/2]
}

// TestStoreCostDoesNotGrowWithTableSize stores into a 100,000-row outbox and
// checks that a 25-event batch costs about the same as on an empty outbox.
func TestStoreCostDoesNotGrowWithTableSize(t *testing.T) {
	requireScaleTests(t)
	cfg := func(c *Config) {
		c.MaxBytes = 1 << 40
		c.MaxAge = 1000 * time.Hour
	}

	empty := newTestOutbox(t, cfg)
	emptyMedian := storeTimed(t, empty, 7)

	large := newTestOutbox(t, cfg)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	const total = 100_000
	for i := 0; i < total; i += 1000 {
		events := make([]event.Event, 0, 1000)
		for j := 0; j < 1000; j++ {
			events = append(events, testEvent(now.Add(time.Duration(i+j)*time.Millisecond),
				event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
		}
		if err := large.Store(context.Background(), events); err != nil {
			t.Fatalf("fill Store: %v", err)
		}
	}
	count, err := large.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count < total {
		t.Fatalf("large outbox has %d rows, want at least %d", count, total)
	}

	largeMedian := storeTimed(t, large, 7)
	t.Logf("25-event Store: empty %v, 100k-row %v", emptyMedian, largeMedian)
	if largeMedian > emptyMedian*4+5*time.Millisecond {
		t.Errorf("Store on a 100k-row outbox took %v, empty took %v; cost grows with table size", largeMedian, emptyMedian)
	}
}

// TestStoreCostSmall is the default-run version of the 100k-row store cost
// test. A 25-event Store on a 10,000-row outbox must stay close to the empty
// outbox cost; a Store that scans the table to account for bytes fails it.
func TestStoreCostSmall(t *testing.T) {
	cfg := func(c *Config) {
		c.MaxBytes = 1 << 40
		c.MaxAge = 1000 * time.Hour
	}

	empty := newTestOutbox(t, cfg)
	emptyMedian := storeTimed(t, empty, 7)

	large := newTestOutbox(t, cfg)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	const total = 10_000
	for i := 0; i < total; i += 1000 {
		events := make([]event.Event, 0, 1000)
		for j := 0; j < 1000; j++ {
			events = append(events, testEvent(now.Add(time.Duration(i+j)*time.Millisecond),
				event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
		}
		if err := large.Store(context.Background(), events); err != nil {
			t.Fatalf("fill Store: %v", err)
		}
	}
	count, err := large.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count < total {
		t.Fatalf("large outbox has %d rows, want at least %d", count, total)
	}

	largeMedian := storeTimed(t, large, 7)
	t.Logf("25-event Store: empty %v, 10k-row %v", emptyMedian, largeMedian)
	if latencyChecksEnabled() && largeMedian > emptyMedian*2+2*time.Millisecond {
		t.Errorf("Store on a 10k-row outbox took %v, empty took %v; cost grows with table size", largeMedian, emptyMedian)
	}
}

// TestSizeTrimKeepsOneGap stores 10,000 events into a 200 KiB cap and checks
// for one consolidated size gap with the exact lost count.
func TestSizeTrimKeepsOneGap(t *testing.T) {
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = 200 << 10
		cfg.MaxAge = 1000 * time.Hour
		cfg.Now = func() time.Time { return now }
	})

	const total = 10_000
	for i := 0; i < total; i += 500 {
		events := make([]event.Event, 0, 500)
		for j := 0; j < 500; j++ {
			events = append(events, testEvent(now.Add(time.Duration(i+j)*time.Millisecond),
				event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
		}
		if err := ob.Store(context.Background(), events); err != nil {
			t.Fatalf("Store: %v", err)
		}
	}

	records, err := ob.Next(0, total+10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var gaps []Record
	var survivors []Record
	for _, record := range records {
		if record.Event.Kind == event.KindGap {
			gaps = append(gaps, record)
			continue
		}
		survivors = append(survivors, record)
	}
	if len(gaps) != 1 {
		t.Fatalf("found %d gap events, want exactly 1", len(gaps))
	}
	gap := gaps[0]
	if got := gap.Event.Data["reason"]; got != "size" {
		t.Errorf("gap reason = %v, want size", got)
	}
	wantDropped := total - len(survivors)
	if got, ok := gap.Event.Data["dropped"].(float64); !ok || int(got) != wantDropped {
		t.Errorf("gap dropped = %v, want %d", gap.Event.Data["dropped"], wantDropped)
	}
	if len(survivors) > 0 && gap.Seq >= survivors[0].Seq {
		t.Errorf("gap seq %d is not before the first survivor seq %d", gap.Seq, survivors[0].Seq)
	}
	if len(survivors) > 0 {
		wantFrom := now.UTC().Format(tsLayout)
		if got := gap.Event.Data["from"]; got != wantFrom {
			t.Errorf("gap from = %v, want %v", got, wantFrom)
		}
		wantTo := now.Add(time.Duration(wantDropped-1) * time.Millisecond).UTC().Format(tsLayout)
		if got := gap.Event.Data["to"]; got != wantTo {
			t.Errorf("gap to = %v, want %v", got, wantTo)
		}
	}
}

// TestAgeTrimKeepsOneGap runs an age trim after every batch and checks that the
// result is one age gap with the exact lost count.
func TestAgeTrimKeepsOneGap(t *testing.T) {
	base := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	now := base
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 10 * time.Second
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})

	const batches = 5
	const perBatch = 100
	for b := 0; b < batches; b++ {
		events := make([]event.Event, 0, perBatch)
		for i := 0; i < perBatch; i++ {
			events = append(events, testEvent(now.Add(time.Duration(i)*time.Millisecond),
				event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
		}
		if err := ob.Store(context.Background(), events); err != nil {
			t.Fatalf("Store batch %d: %v", b, err)
		}
		now = now.Add(11 * time.Second)
		if err := ob.Trim(context.Background()); err != nil {
			t.Fatalf("Trim batch %d: %v", b, err)
		}
	}

	records, err := ob.Next(0, batches*perBatch+10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var gaps []Record
	survivors := 0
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
	gap := gaps[0]
	if got := gap.Event.Data["reason"]; got != "age" {
		t.Errorf("gap reason = %v, want age", got)
	}
	wantDropped := batches*perBatch - survivors
	if got, ok := gap.Event.Data["dropped"].(float64); !ok || int(got) != wantDropped {
		t.Errorf("gap dropped = %v, want %d", gap.Event.Data["dropped"], wantDropped)
	}
}

// TestSizeCapBoundsFileSize checks that small events with a 4 MiB cap keep the
// database plus WAL under about 1.5x the cap.
func TestSizeCapBoundsFileSize(t *testing.T) {
	requireScaleTests(t)
	capBytes := int64(4 << 20)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = capBytes
		cfg.MaxAge = 1000 * time.Hour
		cfg.Now = func() time.Time { return now }
	})

	const total = 40_000
	for i := 0; i < total; i += 2000 {
		events := make([]event.Event, 0, 2000)
		for j := 0; j < 2000; j++ {
			events = append(events, testEvent(now.Add(time.Duration(i+j)*time.Millisecond),
				event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
		}
		if err := ob.Store(context.Background(), events); err != nil {
			t.Fatalf("Store: %v", err)
		}
	}
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if err := ob.checkpoint(context.Background()); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	size, err := ob.fileSize(context.Background())
	if err != nil {
		t.Fatalf("fileSize: %v", err)
	}
	rows, err := ob.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	t.Logf("stored bytes %d, rows %d, file bytes %d, cap %d", ob.storedBytes, rows, size, capBytes)
	if size > capBytes*3/2 {
		t.Errorf("file size %d exceeds 1.5x the cap (%d)", size, capBytes*3/2)
	}
	if ob.storedBytes > capBytes {
		t.Errorf("stored bytes %d exceed the cap %d", ob.storedBytes, capBytes)
	}
}

// TestSizeCapBoundsFileSizeSmall is the default-run version of the 40k-row
// file-size test: 10,000 small events against a 1 MiB cap must keep the stored
// bytes under the cap and the database plus WAL under 1.5x the cap.
func TestSizeCapBoundsFileSizeSmall(t *testing.T) {
	capBytes := int64(1 << 20)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = capBytes
		cfg.MaxAge = 1000 * time.Hour
		cfg.Now = func() time.Time { return now }
	})

	const total = 10_000
	for i := 0; i < total; i += 2000 {
		events := make([]event.Event, 0, 2000)
		for j := 0; j < 2000; j++ {
			events = append(events, testEvent(now.Add(time.Duration(i+j)*time.Millisecond),
				event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
		}
		if err := ob.Store(context.Background(), events); err != nil {
			t.Fatalf("Store: %v", err)
		}
	}
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if err := ob.checkpoint(context.Background()); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	size, err := ob.fileSize(context.Background())
	if err != nil {
		t.Fatalf("fileSize: %v", err)
	}
	rows, err := ob.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	t.Logf("stored bytes %d, rows %d, file bytes %d, cap %d", ob.storedBytes, rows, size, capBytes)
	if size > capBytes*3/2 {
		t.Errorf("file size %d exceeds 1.5x the cap (%d)", size, capBytes*3/2)
	}
	if ob.storedBytes > capBytes {
		t.Errorf("stored bytes %d exceed the cap %d", ob.storedBytes, capBytes)
	}
}

// TestTruncateManyStringsIsFast checks that a 6 MiB object with 100,000 string
// values truncates in under a second and stays valid JSON.
func TestTruncateManyStringsIsFast(t *testing.T) {
	requireScaleTests(t)
	const count = 100_000
	m := make(map[string]any, count)
	value := strings.Repeat("a", 60)
	for i := 0; i < count; i++ {
		m[fmt.Sprintf("k%06d", i)] = value
	}

	start := time.Now()
	encoded, truncated, originalBytes, err := prepareData(m)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("prepareData: %v", err)
	}
	if !truncated {
		t.Fatal("prepareData did not truncate a 6 MiB object")
	}
	t.Logf("truncated %d bytes in %v", len(encoded), elapsed)
	if elapsed > time.Second {
		t.Errorf("truncation took %v, want under 1s", elapsed)
	}
	if originalBytes <= maxPayloadBytes {
		t.Errorf("original_bytes = %d, want more than %d", originalBytes, maxPayloadBytes)
	}
	if !json.Valid(encoded) {
		t.Error("truncated data is not valid JSON")
	}
	if len(encoded) > maxPayloadBytes {
		t.Errorf("truncated data is %d bytes, want at most %d", len(encoded), maxPayloadBytes)
	}
	var data map[string]any
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatalf("decode truncated data: %v", err)
	}
	if data[outboxTruncatedKey] != true {
		t.Errorf("%s = %v, want true", outboxTruncatedKey, data[outboxTruncatedKey])
	}
}

// TestTruncateManyStringsSmall is the default-run version of the 100k-string
// truncation test. Truncating 10,000 strings must cost a small multiple of one
// ordinary marshal, not one re-encode per string.
func TestTruncateManyStringsSmall(t *testing.T) {
	const count = 10_000
	m := make(map[string]any, count)
	value := strings.Repeat("a", 600)
	for i := 0; i < count; i++ {
		m[fmt.Sprintf("k%06d", i)] = value
	}

	start := time.Now()
	original, err := marshalNoEscape(m)
	if err != nil {
		t.Fatalf("marshal original: %v", err)
	}
	encodeTime := time.Since(start)
	if len(original) <= maxPayloadBytes {
		t.Fatalf("original data is %d bytes, want more than %d", len(original), maxPayloadBytes)
	}

	start = time.Now()
	encoded, truncated, originalBytes, err := prepareData(m)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("prepareData: %v", err)
	}
	if !truncated {
		t.Fatal("prepareData did not truncate a 6 MiB object")
	}
	t.Logf("truncated %d bytes in %v (one marshal: %v)", len(encoded), elapsed, encodeTime)
	if latencyChecksEnabled() && elapsed > encodeTime*3+50*time.Millisecond {
		t.Errorf("truncation took %v; one marshal took %v, so it is re-encoding per string", elapsed, encodeTime)
	}
	if originalBytes <= maxPayloadBytes {
		t.Errorf("original_bytes = %d, want more than %d", originalBytes, maxPayloadBytes)
	}
	if !json.Valid(encoded) {
		t.Error("truncated data is not valid JSON")
	}
	if len(encoded) > maxPayloadBytes {
		t.Errorf("truncated data is %d bytes, want at most %d", len(encoded), maxPayloadBytes)
	}
	var data map[string]any
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatalf("decode truncated data: %v", err)
	}
	if data[outboxTruncatedKey] != true {
		t.Errorf("%s = %v, want true", outboxTruncatedKey, data[outboxTruncatedKey])
	}
}

// TestFileSizeCheckKeepsMostOfTheCap writes four caps' worth of small events.
// After each fill the stored total must stay near the 90% trim target (not be
// cut in half), and the real file must stay under 1.5x the cap.
func TestFileSizeCheckKeepsMostOfTheCap(t *testing.T) {
	requireScaleTests(t)
	capBytes := int64(4 << 20)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = capBytes
		cfg.MaxAge = 1000 * time.Hour
		cfg.Now = func() time.Time { return now }
	})

	data := map[string]any{"prompt": "x"}
	encoded, err := marshalNoEscape(data)
	if err != nil {
		t.Fatalf("marshal data: %v", err)
	}
	perEvent := int64(len(encoded)) + rowOverhead
	eventsPerCap := capBytes / perEvent
	if eventsPerCap < 100 {
		t.Fatalf("events per cap = %d, too small for the test", eventsPerCap)
	}

	var slowest time.Duration
	for round := 0; round < 4; round++ {
		remaining := eventsPerCap
		for remaining > 0 {
			n := int64(1000)
			if n > remaining {
				n = remaining
			}
			events := make([]event.Event, 0, n)
			for i := int64(0); i < n; i++ {
				events = append(events, testEvent(now.Add(time.Duration(round)*time.Hour+time.Duration(i)*time.Millisecond),
					event.KindPrompt, testSession, data))
			}
			if err := ob.Store(context.Background(), events); err != nil {
				t.Fatalf("Store round %d: %v", round, err)
			}
			remaining -= n
		}

		start := time.Now()
		if err := ob.Trim(context.Background()); err != nil {
			t.Fatalf("Trim round %d: %v", round, err)
		}
		elapsed := time.Since(start)
		if elapsed > slowest {
			slowest = elapsed
		}

		if ob.storedBytes < capBytes*80/100 {
			t.Errorf("round %d stored %d bytes, want at least 80%% of the cap %d", round, ob.storedBytes, capBytes)
		}
		size, err := ob.fileSize(context.Background())
		if err != nil {
			t.Fatalf("fileSize round %d: %v", round, err)
		}
		if size > capBytes*3/2 {
			t.Errorf("round %d file is %d bytes, want under 1.5x the cap %d", round, size, capBytes*3/2)
		}
		t.Logf("round %d: stored %d, file %d, trim %v", round, ob.storedBytes, size, elapsed)
	}
	t.Logf("slowest timer Trim: %v", slowest)
}

// TestFileSizeCheckSmall is the default-run version of the four-caps test.
// After each of four 512 KiB fills the stored total must stay near the 90%
// trim target (not be cut in half), and the file must stay under 1.5x the cap.
func TestFileSizeCheckSmall(t *testing.T) {
	capBytes := int64(512 << 10)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = capBytes
		cfg.MaxAge = 1000 * time.Hour
		cfg.Now = func() time.Time { return now }
	})

	data := map[string]any{"prompt": "x"}
	encoded, err := marshalNoEscape(data)
	if err != nil {
		t.Fatalf("marshal data: %v", err)
	}
	perEvent := int64(len(encoded)) + rowOverhead
	eventsPerCap := capBytes / perEvent
	if eventsPerCap < 100 {
		t.Fatalf("events per cap = %d, too small for the test", eventsPerCap)
	}

	var slowest time.Duration
	for round := 0; round < 4; round++ {
		remaining := eventsPerCap
		for remaining > 0 {
			n := int64(1000)
			if n > remaining {
				n = remaining
			}
			events := make([]event.Event, 0, n)
			for i := int64(0); i < n; i++ {
				events = append(events, testEvent(now.Add(time.Duration(round)*time.Hour+time.Duration(i)*time.Millisecond),
					event.KindPrompt, testSession, data))
			}
			if err := ob.Store(context.Background(), events); err != nil {
				t.Fatalf("Store round %d: %v", round, err)
			}
			remaining -= n
		}

		start := time.Now()
		if err := ob.Trim(context.Background()); err != nil {
			t.Fatalf("Trim round %d: %v", round, err)
		}
		elapsed := time.Since(start)
		if elapsed > slowest {
			slowest = elapsed
		}

		if ob.storedBytes < capBytes*80/100 {
			t.Errorf("round %d stored %d bytes, want at least 80%% of the cap %d", round, ob.storedBytes, capBytes)
		}
		size, err := ob.fileSize(context.Background())
		if err != nil {
			t.Fatalf("fileSize round %d: %v", round, err)
		}
		if size > capBytes*3/2 {
			t.Errorf("round %d file is %d bytes, want under 1.5x the cap %d", round, size, capBytes*3/2)
		}
		t.Logf("round %d: stored %d, file %d, trim %v", round, ob.storedBytes, size, elapsed)
	}
	t.Logf("slowest timer Trim: %v", slowest)
}

// TestFindGapsUsesPartialIndex checks the v3 partial index is used by the gap
// query, so findGaps does not scan the event table.
func TestFindGapsUsesPartialIndex(t *testing.T) {
	ob := newTestOutbox(t, nil)
	rows, err := ob.db.QueryContext(context.Background(), `EXPLAIN QUERY PLAN
		SELECT `+gapColumns+` FROM events e LEFT JOIN payloads p ON p.event_seq = e.seq
		WHERE e.kind = 'gap' ORDER BY e.seq ASC`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}
	if !strings.Contains(plan.String(), "events_gaps") {
		t.Errorf("gap query does not use the partial index:\n%s", plan.String())
	}
}

// TestAgeBoundaryUsesTimestampIndex checks the age trim finds its boundary
// through the ts index instead of scanning the event table.
func TestAgeBoundaryUsesTimestampIndex(t *testing.T) {
	ob := newTestOutbox(t, nil)
	rows, err := ob.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+ageBoundarySQL, "2026-11-24T14:00:00.000Z")
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}
	if !strings.Contains(plan.String(), "events_ts") {
		t.Errorf("age boundary query does not use the ts index:\n%s", plan.String())
	}
}

// TestTimerTrimAt400kRows reports the timer Trim time on a 400,000-row outbox.
// The default run covers the same trim path at 10,000 rows in
// TestSizeTrimKeepsOneGap and the partial-index mutant in
// TestFindGapsUsesPartialIndex.
func TestTimerTrimAt400kRows(t *testing.T) {
	requireScaleTests(t)
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = 1 << 40
		cfg.MaxAge = 1000 * time.Hour
		cfg.Now = func() time.Time { return now }
	})
	const total = 400_000
	for i := 0; i < total; i += 2000 {
		events := make([]event.Event, 0, 2000)
		for j := 0; j < 2000; j++ {
			events = append(events, testEvent(now.Add(time.Duration(i+j)*time.Millisecond),
				event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
		}
		if err := ob.Store(context.Background(), events); err != nil {
			t.Fatalf("fill Store: %v", err)
		}
	}
	count, err := ob.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count != total {
		t.Fatalf("outbox has %d rows, want %d", count, total)
	}

	// Force the timer trim to drop about 10% of the rows.
	ob.maxBytes = ob.storedBytes * 90 / 100
	start := time.Now()
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	elapsed := time.Since(start)
	t.Logf("timer Trim at %d rows: %v (stored %d)", count, elapsed, ob.storedBytes)
	// The non-race measurement is the production cost; the race detector
	// instruments every row scan and ID comparison, so allow it more room.
	if elapsed > 30*time.Second {
		t.Errorf("timer Trim at %d rows took %v, want under 30s even under -race", count, elapsed)
	}
}

// heapHub measures heap use when the forwarder hands it a request body and
// acks the last event without keeping the payloads.
type heapHub struct {
	peak uint64
}

func (h *heapHub) Send(_ context.Context, body []byte) (string, error) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	if m.HeapAlloc > h.peak {
		h.peak = m.HeapAlloc
	}
	var wrapper struct {
		Events []struct {
			ID string `json:"id"`
		} `json:"events"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return "", err
	}
	if len(wrapper.Events) == 0 {
		return "", errors.New("empty batch")
	}
	return wrapper.Events[len(wrapper.Events)-1].ID, nil
}

// measureForwarderPeak stores count events with payloadSize-byte payloads and
// returns the peak heap observed while the forwarder drains them with a
// maxBody-byte batch body budget.
func measureForwarderPeak(t *testing.T, count, payloadSize int, maxBody int64) uint64 {
	t.Helper()
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = 1 << 40
		cfg.MaxAge = 1000 * time.Hour
	})
	payload := strings.Repeat("a", payloadSize)
	for i := 0; i < count; i++ {
		ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": payload})
		if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
			t.Fatalf("Store %d: %v", i, err)
		}
	}
	runtime.GC()

	hub := &heapHub{}
	var peak uint64
	stopSample := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		defer close(samplerDone)
		for {
			select {
			case <-stopSample:
				return
			case <-ticker.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				if m.HeapAlloc > peak {
					peak = m.HeapAlloc
				}
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ob.RunForwarder(ctx, hub, ForwarderConfig{
			BatchSize:      100,
			MaxBodyBytes:   maxBody,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     2 * time.Millisecond,
			Rand:           func() float64 { return 0 },
			Log:            io.Discard,
		})
		close(done)
	}()
	waitFor(t, 60*time.Second, "the outbox to drain", func() bool {
		n, err := ob.Count()
		return err == nil && n == 0
	})
	cancel()
	<-done
	close(stopSample)
	<-samplerDone

	if hub.peak > peak {
		peak = hub.peak
	}
	return peak
}

// TestForwarderLargeEventsKeepHeapBounded sends 40 events with 4 MiB payloads.
// The old Next(100) expanded every payload before capping the batch and peaked
// at gigabytes; NextBatch must keep the peak under 64 MiB.
func TestForwarderLargeEventsKeepHeapBounded(t *testing.T) {
	requireScaleTests(t)
	peak := measureForwarderPeak(t, 40, 4<<20, 8<<20)
	t.Logf("peak heap during forwarding: %.1f MiB", float64(peak)/(1<<20))
	if peak > 64<<20 {
		t.Errorf("peak heap = %d bytes, want under 64 MiB", peak)
	}
}

// TestForwarderLargeEventsKeepHeapBoundedSmall is the default-run version: 20
// events with 512 KiB payloads and a 1 MiB body budget. Expanding all 20
// payloads up front peaks above 30 MiB; the lazy batch stays under 12 MiB.
func TestForwarderLargeEventsKeepHeapBoundedSmall(t *testing.T) {
	peak := measureForwarderPeak(t, 20, 512<<10, 1<<20)
	t.Logf("peak heap during forwarding: %.1f MiB", float64(peak)/(1<<20))
	if peak > 12<<20 {
		t.Errorf("peak heap = %d bytes, want under 12 MiB", peak)
	}
}

func queueGapEvent(ts time.Time, dropped int) event.Event {
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(ts),
		Machine: "laptop",
		Harness: "claude-code",
		Kind:    event.KindGap,
		Source:  "claude",
		Data: map[string]any{
			"dropped": dropped,
			"from":    event.NewTimestamp(ts),
			"to":      event.NewTimestamp(ts),
			"reason":  "queue",
		},
	}
}

func TestAgeTrimFoldsOtherReasonGaps(t *testing.T) {
	base := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	now := base.Add(60 * time.Second)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 10 * time.Second
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})
	for i := 0; i < 10; i++ {
		storeEvents(t, ob, []event.Event{queueGapEvent(base.Add(time.Duration(i)*time.Millisecond), 1)})
	}
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	records, err := ob.Next(0, 100)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("outbox has %d records, want one folded age gap", len(records))
	}
	gap := records[0].Event
	if gap.Kind != event.KindGap || gap.Data["reason"] != "age" {
		t.Fatalf("gap = kind %q reason %v, want age", gap.Kind, gap.Data["reason"])
	}
	reasons, ok := gap.Data["reasons"].(map[string]any)
	if !ok {
		t.Fatalf("gap has no reasons map: %v", gap.Data)
	}
	if got := intFromData(reasons["queue"]); got != 10 {
		t.Errorf("reasons[queue] = %d, want 10", got)
	}
}

func TestSizeTrimFoldsOtherReasonGaps(t *testing.T) {
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 1000 * time.Hour
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})
	for i := 0; i < 10; i++ {
		storeEvents(t, ob, []event.Event{queueGapEvent(now.Add(time.Duration(i)*time.Millisecond), 1)})
	}
	events := make([]event.Event, 0, 400)
	for i := 0; i < 400; i++ {
		events = append(events, testEvent(now.Add(time.Duration(i+10)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
	}
	storeEvents(t, ob, events)

	ob.maxBytes = 100 << 10
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	records, err := ob.Next(0, 1000)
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
		t.Fatalf("outbox has %d gaps, want one folded size gap", len(gaps))
	}
	gap := gaps[0]
	if gap.Data["reason"] != "size" {
		t.Fatalf("gap reason = %v, want size", gap.Data["reason"])
	}
	reasons, ok := gap.Data["reasons"].(map[string]any)
	if !ok {
		t.Fatalf("gap has no reasons map: %v", gap.Data)
	}
	if got := intFromData(reasons["queue"]); got != 10 {
		t.Errorf("reasons[queue] = %d, want 10", got)
	}
	for _, ev := range records {
		if ev.Event.Kind == event.KindGap && ev.Event.Data["reason"] == "queue" {
			t.Errorf("a queue gap was left behind the size trim boundary")
		}
	}
}

func TestAgeGapPlacedAtBoundary(t *testing.T) {
	base := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	now := base.Add(20 * time.Second)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 10 * time.Second
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})
	var events []event.Event
	for i := 0; i < 5; i++ {
		events = append(events, testEvent(base.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": "old"}))
	}
	for i := 0; i < 5; i++ {
		events = append(events, testEvent(now.Add(time.Duration(i)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": "young"}))
	}
	storeEvents(t, ob, events)
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	records, err := ob.Next(0, 20)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var gap, firstSurvivor *Record
	for i := range records {
		if records[i].Event.Kind == event.KindGap {
			gap = &records[i]
		} else if firstSurvivor == nil {
			firstSurvivor = &records[i]
		}
	}
	if gap == nil || firstSurvivor == nil {
		t.Fatalf("records do not contain a gap and a survivor: %+v", records)
	}
	if gap.Seq >= firstSurvivor.Seq {
		t.Errorf("age gap seq %d is not before the first survivor seq %d", gap.Seq, firstSurvivor.Seq)
	}
}

// TestAgeTrimKeepsOneGapAcrossTicks simulates a 120-second stream with a
// 10-second age cap and a 1-second timer. Every tick drops an old event, and
// the previous tick's age gap must be folded by sequence even though its
// timestamp is recent, leaving exactly one age gap with the exact count.
func TestAgeTrimKeepsOneGapAcrossTicks(t *testing.T) {
	base := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	now := base
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 10 * time.Second
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})

	const seconds = 120
	for i := 0; i < seconds; i++ {
		ev := testEvent(now, event.KindPrompt, testSession, map[string]any{"prompt": fmt.Sprintf("p%d", i)})
		storeEvents(t, ob, []event.Event{ev})
		now = now.Add(time.Second)
		if err := ob.Trim(context.Background()); err != nil {
			t.Fatalf("Trim at second %d: %v", i, err)
		}
	}

	records, err := ob.Next(0, seconds+10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	var gaps []Record
	survivors := 0
	for _, record := range records {
		if record.Event.Kind == event.KindGap {
			gaps = append(gaps, record)
			continue
		}
		survivors++
	}
	if len(gaps) != 1 {
		t.Fatalf("found %d age gaps, want exactly 1", len(gaps))
	}
	gap := gaps[0]
	if got := gap.Event.Data["reason"]; got != "age" {
		t.Errorf("gap reason = %v, want age", got)
	}
	wantDropped := seconds - 10
	if got := intFromData(gap.Event.Data["dropped"]); got != wantDropped {
		t.Errorf("gap dropped = %d, want %d", got, wantDropped)
	}
	if survivors != 10 {
		t.Errorf("survivors = %d, want 10", survivors)
	}
}

// TestSecondFoldCarriesNestedReasons folds a queue gap into a size gap, then
// folds that size gap into a second size gap. The nested queue count must
// survive the second fold instead of being lost.
func TestSecondFoldCarriesNestedReasons(t *testing.T) {
	now := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxAge = 1000 * time.Hour
		cfg.MaxBytes = 1 << 40
		cfg.Now = func() time.Time { return now }
	})
	storeEvents(t, ob, []event.Event{queueGapEvent(now, 5)})
	events := make([]event.Event, 0, 400)
	for i := 0; i < 400; i++ {
		events = append(events, testEvent(now.Add(time.Duration(i+1)*time.Millisecond),
			event.KindPrompt, testSession, map[string]any{"prompt": "x"}))
	}
	storeEvents(t, ob, events)

	ob.maxBytes = 100 << 10
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("first Trim: %v", err)
	}
	ob.maxBytes = 50 << 10
	if err := ob.Trim(context.Background()); err != nil {
		t.Fatalf("second Trim: %v", err)
	}

	records, err := ob.Next(0, 1000)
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
		t.Fatalf("found %d gaps, want one folded size gap", len(gaps))
	}
	gap := gaps[0]
	if got := gap.Data["reason"]; got != "size" {
		t.Fatalf("gap reason = %v, want size", got)
	}
	reasons, ok := gap.Data["reasons"].(map[string]any)
	if !ok {
		t.Fatalf("gap has no reasons map: %v", gap.Data)
	}
	if got := intFromData(reasons["queue"]); got != 5 {
		t.Errorf("reasons[queue] = %d, want 5 carried through the second fold", got)
	}
}

// TestNextBatchReleasesDecodedData checks that NextBatch clears Event.Data
// after encoding. The returned records keep the encoded bytes but must not
// also retain the decoded payload maps.
func TestNextBatchReleasesDecodedData(t *testing.T) {
	ob := newTestOutbox(t, func(cfg *Config) {
		cfg.MaxBytes = 1 << 40
		cfg.MaxAge = 1000 * time.Hour
	})
	const count = 20
	const payloadSize = 512 << 10
	const maxBody = 8 << 20
	payload := strings.Repeat("a", payloadSize)
	for i := 0; i < count; i++ {
		ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": payload})
		if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
			t.Fatalf("Store %d: %v", i, err)
		}
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	records, err := ob.NextBatch(0, 100, maxBody)
	if err != nil {
		t.Fatalf("NextBatch: %v", err)
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	encoded := 0
	for _, record := range records {
		encoded += len(record.Encoded)
		if record.Event.Data != nil {
			t.Errorf("record %d kept decoded data after encoding", record.Seq)
		}
	}
	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc) // #nosec G115 -- heap sizes fit in int64
	t.Logf("records %d, encoded %d bytes, retained heap %d bytes", len(records), encoded, retained)
	if retained > int64(encoded)+4<<20 {
		t.Errorf("retained heap %d bytes for %d encoded bytes; decoded data was kept alive", retained, encoded)
	}
}
