package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/hubkey"
)

func TestPrepareEventContentBackfillsOnlyWithKey(t *testing.T) {
	databaseURL, st := newCLIPairStore(t)
	ctx := context.Background()
	ev := event.Event{
		V:       event.Version,
		ID:      "0123456789abcdef",
		TS:      event.NewTimestamp(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)),
		Machine: "laptop",
		Session: "cs_0123456789abcdef",
		Harness: "claude-code",
		Kind:    event.KindPrompt,
		Source:  "hook",
		Target:  "shell",
		Data:    map[string]any{"prompt": "plaintext row"},
	}
	raw, err := ev.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	data, err := json.Marshal(ev.Data)
	if err != nil {
		t.Fatalf("marshal data: %v", err)
	}
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test schema: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, `INSERT INTO events
		(id, ts, machine, session, harness, kind, source, target, data, raw)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10::jsonb)`,
		ev.ID, ev.TS.Time, ev.Machine, ev.Session, ev.Harness, string(ev.Kind),
		ev.Source, ev.Target, string(data), string(raw)); err != nil {
		t.Fatalf("insert plaintext row: %v", err)
	}

	contentIsNull := func() bool {
		t.Helper()
		var null bool
		if err := conn.QueryRow(ctx, `SELECT content IS NULL FROM events WHERE id = $1`, ev.ID).Scan(&null); err != nil {
			t.Fatalf("read content nullability: %v", err)
		}
		return null
	}

	// Without a key, the backfill does nothing and the startup line says
	// plaintext rows remain.
	t.Setenv("CRUCIBLE_PAYLOAD_KEY_FILE", "")
	var noKeyLog bytes.Buffer
	noKey := loadAPIEventKey(&noKeyLog)
	prepareEventContent(ctx, st, noKey, &noKeyLog)
	if !strings.Contains(noKeyLog.String(), "plaintext rows remain") {
		t.Errorf("log = %q, want plaintext rows remain", noKeyLog.String())
	}
	if !contentIsNull() {
		t.Fatal("plaintext row was converted without a key")
	}

	// With a usable key, startup converts the plaintext row and a second run
	// changes nothing.
	keyPath := t.TempDir() + "/payload.key"
	if err := hubkey.WritePayloadKey(keyPath); err != nil {
		t.Fatalf("WritePayloadKey: %v", err)
	}
	t.Setenv("CRUCIBLE_PAYLOAD_KEY_FILE", keyPath)
	var keyLog bytes.Buffer
	key := loadAPIEventKey(&keyLog)
	if key == nil {
		t.Fatalf("loadAPIEventKey returned nil; log = %q", keyLog.String())
	}
	prepareEventContent(ctx, st, key, &keyLog)
	if !strings.Contains(keyLog.String(), "converted 1 rows") {
		t.Errorf("log = %q, want converted 1 rows", keyLog.String())
	}
	if contentIsNull() {
		t.Fatal("plaintext row was not converted with a key")
	}
	keyLog.Reset()
	prepareEventContent(ctx, st, key, &keyLog)
	if !strings.Contains(keyLog.String(), "converted 0 rows") {
		t.Errorf("second run log = %q, want converted 0 rows", keyLog.String())
	}
}
