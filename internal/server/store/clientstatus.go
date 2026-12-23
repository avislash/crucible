package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ClientStatus is the latest status report a machine sent to the hub.
type ClientStatus struct {
	// Status is the validated status JSON as stored, and as the admin API
	// returns it.
	Status json.RawMessage
	// ReceivedAt is the hub's clock when the report was accepted.
	ReceivedAt time.Time
}

// UpsertClientStatus stores the latest status for machineID and updates
// received_at. It keeps one row per machine. changed reports whether the
// status differs from the one stored before (or was newly stored), so the API
// can log only actual changes. The status is passed as JSON text and cast to
// jsonb by PostgreSQL.
func (p *Postgres) UpsertClientStatus(ctx context.Context, machineID int64, status json.RawMessage, receivedAt time.Time) (bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("store: begin client status transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var changed bool
	err = tx.QueryRow(ctx,
		`SELECT status IS DISTINCT FROM $2::jsonb
		 FROM machine_client_status
		 WHERE machine_id = $1
		 FOR UPDATE`,
		machineID, string(status)).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		changed = true
	} else if err != nil {
		return false, fmt.Errorf("store: read client status: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO machine_client_status (machine_id, status, received_at)
		 VALUES ($1, $2::jsonb, $3)
		 ON CONFLICT (machine_id) DO UPDATE
		 SET status = EXCLUDED.status, received_at = EXCLUDED.received_at`,
		machineID, string(status), receivedAt); err != nil {
		return false, fmt.Errorf("store: upsert client status: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("store: commit client status: %w", err)
	}
	return changed, nil
}
