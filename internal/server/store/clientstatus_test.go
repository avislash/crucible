package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func testClientStatusJSON(t *testing.T, routeMode string) json.RawMessage {
	t.Helper()
	status, err := json.Marshal(map[string]any{
		"route_mode":              routeMode,
		"relay_ok":                true,
		"hub_reachable":           true,
		"recording_model_calls":   false,
		"recording_hook_events":   true,
		"ca_expires_at":           nil,
		"ca_hosts":                []string{"example.com"},
		"remote_control_possible": false,
		"version":                 "0.1.0",
		"uptime_s":                int64(7),
	})
	if err != nil {
		t.Fatalf("marshal client status: %v", err)
	}
	return status
}

func TestUpsertClientStatusKeepsOneRow(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	m, _ := collectMachine(t, db, now, "laptop", "laptop")

	first := testClientStatusJSON(t, "proxy")
	changed, err := db.store.UpsertClientStatus(ctx, m.ID, first, now)
	if err != nil {
		t.Fatalf("UpsertClientStatus(first): %v", err)
	}
	if !changed {
		t.Error("first upsert reported not changed")
	}

	second := testClientStatusJSON(t, "off")
	changed, err = db.store.UpsertClientStatus(ctx, m.ID, second, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("UpsertClientStatus(second): %v", err)
	}
	if !changed {
		t.Error("status change reported not changed")
	}

	// Repeating the same status keeps one row, reports no change, and updates
	// received_at to the hub's clock.
	later := now.Add(2 * time.Minute)
	changed, err = db.store.UpsertClientStatus(ctx, m.ID, second, later)
	if err != nil {
		t.Fatalf("UpsertClientStatus(repeat): %v", err)
	}
	if changed {
		t.Error("repeated identical status reported changed")
	}

	var count int
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM machine_client_status WHERE machine_id = $1`, m.ID).Scan(&count); err != nil {
		t.Fatalf("count client status rows: %v", err)
	}
	if count != 1 {
		t.Errorf("client status rows = %d, want 1", count)
	}
	var received time.Time
	if err := db.store.pool.QueryRow(ctx,
		`SELECT received_at FROM machine_client_status WHERE machine_id = $1`, m.ID).Scan(&received); err != nil {
		t.Fatalf("read received_at: %v", err)
	}
	if !received.Equal(later) {
		t.Errorf("received_at = %s, want %s", received, later)
	}

	machines, err := db.store.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	var found *Machine
	for i := range machines {
		if machines[i].ID == m.ID {
			found = &machines[i]
		}
	}
	if found == nil {
		t.Fatal("laptop machine missing from ListMachines")
	}
	if found.ClientStatus == nil {
		t.Fatal("ListMachines returned no client status")
	}
	if !found.ClientStatus.ReceivedAt.Equal(later) {
		t.Errorf("ListMachines received_at = %s, want %s", found.ClientStatus.ReceivedAt, later)
	}
	var stored struct {
		RouteMode string `json:"route_mode"`
	}
	if err := json.Unmarshal(found.ClientStatus.Status, &stored); err != nil {
		t.Fatalf("decode stored status %s: %v", found.ClientStatus.Status, err)
	}
	if stored.RouteMode != "off" {
		t.Errorf("stored route_mode = %q, want off", stored.RouteMode)
	}

	// An unknown machine cannot have a status.
	if _, err := db.store.UpsertClientStatus(ctx, 999999, first, now); err == nil {
		t.Error("UpsertClientStatus accepted an unknown machine id")
	}
}

func TestRemoveMachineDeletesClientStatus(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	m, _ := collectMachine(t, db, now, "laptop", "laptop")
	if _, err := db.store.UpsertClientStatus(ctx, m.ID, testClientStatusJSON(t, "proxy"), now); err != nil {
		t.Fatalf("UpsertClientStatus: %v", err)
	}
	if err := db.store.RevokeMachine(ctx, "laptop", now); err != nil {
		t.Fatalf("RevokeMachine: %v", err)
	}
	if err := db.store.RemoveMachine(ctx, m.ID); err != nil {
		t.Fatalf("RemoveMachine: %v", err)
	}

	var count int
	if err := db.store.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM machine_client_status WHERE machine_id = $1`, m.ID).Scan(&count); err != nil {
		t.Fatalf("count client status after machine removal: %v", err)
	}
	if count != 0 {
		t.Errorf("client status rows after machine removal = %d, want 0", count)
	}
}

// TestMigration0012OnCurrentSchema builds a schema at the previous migration
// (0001-0011), stores a machine, then opens the store so 0012 applies on top.
func TestMigration0012OnCurrentSchema(t *testing.T) {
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
	migrations := []string{
		"0001_events.sql",
		"0002_event_seq.sql",
		"0003_pairing.sql",
		"0004_payloads.sql",
		"0005_machine_internal.sql",
		"0006_auth.sql",
		"0007_purge_indexes.sql",
		"0008_machine_terminal.sql",
		"0009_incomplete_reason.sql",
		"0010_machine_delete_fk.sql",
		"0011_event_content.sql",
	}
	for _, name := range migrations {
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
	if _, err := conn.Exec(ctx, `INSERT INTO schema_migrations (version)
		SELECT generate_series(1, 11)`); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("record migrations 1-11: %v", err)
	}
	var machineID int64
	if err := conn.QueryRow(ctx, `INSERT INTO machines (name, machine, token_hash, paired_at)
		VALUES ('laptop', 'laptop', $1, now()) RETURNING id`,
		HashToken("existing-machine")).Scan(&machineID); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("insert pre-0012 machine: %v", err)
	}
	if err := conn.Close(ctx); err != nil {
		t.Fatalf("close setup connection: %v", err)
	}

	p := openTestPool(t, databaseURL, schema)
	t.Cleanup(p.Close)

	var has12 bool
	if err := p.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = 12)`).Scan(&has12); err != nil {
		t.Fatalf("check migration 12 record: %v", err)
	}
	if !has12 {
		t.Fatal("migration 0012 was not applied on top of the current schema")
	}

	var deleteRule string
	if err := p.pool.QueryRow(ctx, `SELECT c.confdeltype::text
		FROM pg_constraint c
		JOIN pg_class t ON t.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE n.nspname = current_schema()
		  AND t.relname = 'machine_client_status'
		  AND c.contype = 'f'`).Scan(&deleteRule); err != nil {
		t.Fatalf("check machine_client_status foreign key: %v", err)
	}
	if deleteRule != "c" {
		t.Errorf("machine_client_status foreign key delete rule = %q, want cascade (c)", deleteRule)
	}

	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	changed, err := p.UpsertClientStatus(ctx, machineID, testClientStatusJSON(t, "proxy"), now)
	if err != nil {
		t.Fatalf("UpsertClientStatus after migration 0012: %v", err)
	}
	if !changed {
		t.Error("first upsert after migration reported not changed")
	}
}
