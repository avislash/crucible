// Package store implements the hub's PostgreSQL event store.
//
// The HTTP API depends on the Store interface so it can be tested without a
// database; Postgres is the production implementation. The schema is created
// by embedded, numbered SQL migrations applied at start under a PostgreSQL
// advisory lock, so two hub processes starting at once cannot race.
package store

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/hubkey"
)

// migrationLockKey is the advisory lock held while migrations run. Any value
// works as long as every hub process uses the same one; the ASCII bytes spell
// "crucible".
const migrationLockKey int64 = 0x6372756369626c65

// connectTimeout bounds establishing one database connection when the
// database URL does not set connect_timeout itself.
const connectTimeout = 10 * time.Second

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Postgres is the hub event store backed by a pgx connection pool.
type Postgres struct {
	pool     *pgxpool.Pool
	log      io.Writer
	eventKey atomic.Pointer[hubkey.PayloadKey]
}

// SetEventKey configures the key used to encrypt and decrypt event content.
// Without it the store refuses to insert or replay events: it never stores
// event content in plain text.
func (p *Postgres) SetEventKey(key *hubkey.PayloadKey) {
	p.eventKey.Store(key)
}

func (p *Postgres) eventContentKey() (*hubkey.PayloadKey, error) {
	key := p.eventKey.Load()
	if key == nil {
		return nil, ErrEventKeyMissing
	}
	return key, nil
}

// Open connects to the database, verifies it answers and applies any pending
// migrations. The database URL is never included in a returned error: it holds
// a password, and callers print these errors.
func Open(ctx context.Context, databaseURL string, log io.Writer) (*Postgres, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, redactError(err, databaseURL)
	}
	return openPool(ctx, cfg, log, databaseURL)
}

// openPool is Open for an already parsed configuration. Tests use it to point
// a pool at their own schema through RuntimeParams["search_path"].
func openPool(ctx context.Context, cfg *pgxpool.Config, log io.Writer, databaseURL string) (*Postgres, error) {
	if cfg.ConnConfig.ConnectTimeout <= 0 {
		cfg.ConnConfig.ConnectTimeout = connectTimeout
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, redactError(fmt.Errorf("store: create connection pool: %w", err), databaseURL)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, redactError(fmt.Errorf("store: database unavailable: %w", err), databaseURL)
	}
	p := &Postgres{pool: pool, log: log}
	if err := p.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return p, nil
}

// Close closes the connection pool.
func (p *Postgres) Close() { p.pool.Close() }

// logf writes one diagnostic line to the store's log, when one is configured.
// Callers pass counts or fixed labels only, never event content.
func (p *Postgres) logf(format string, args ...any) {
	if p.log != nil {
		_, _ = fmt.Fprintf(p.log, "store: "+format+"\n", args...)
	}
}

// Ping reports whether the database answers. It is used by GET /healthz.
func (p *Postgres) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }

// StoredEvent is one event as the hub stored it, together with the hub-assigned
// seq that orders the live stream. Seq is unique and assigned in insert order,
// so it is the cursor a client resumes from.
type StoredEvent struct {
	Seq   int64
	Event event.Event
}

// InsertEvents stores the whole batch in one transaction and returns the rows
// that were actually inserted, in insertion (seq) order. An event ID that is
// already stored is ignored, not treated as an error: ON CONFLICT DO NOTHING
// skips it, and it is not returned, which makes the client's at-least-once
// resends safe and keeps duplicates out of the live stream. On any failure the
// transaction is rolled back and nothing from the batch is stored.
//
// pairedMachineID is the authenticated machine that sent the batch; every
// inserted row records it. A zero value means no paired machine (for example a
// batch stored before pairing existed), which is stored as SQL NULL.
func (p *Postgres) InsertEvents(ctx context.Context, batch []event.Event, pairedMachineID int64) ([]StoredEvent, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	key, err := p.eventContentKey()
	if err != nil {
		return nil, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("store: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	stored := make([]StoredEvent, 0, len(batch))
	for _, ev := range batch {
		// The full event JSON is sealed into content; data, raw and target stay
		// NULL for new rows. Encoding happens inside the transaction so a
		// failure rolls back every earlier row.
		raw, err := ev.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("store: encode event %s: %w", ev.ID, err)
		}
		content, err := key.SealEventContent(ev.ID, raw)
		if err != nil {
			return nil, fmt.Errorf("store: encrypt event %s: %w", ev.ID, err)
		}
		// A gap event may be sessionless (JSON null). Store that as SQL NULL so
		// the distinction survives in queries.
		var session *string
		if ev.Session != "" {
			session = &ev.Session
		}
		var parent *string
		if ev.ParentSession != nil {
			parent = ev.ParentSession
		}
		var paired any
		if pairedMachineID != 0 {
			paired = pairedMachineID
		}
		var seq int64
		err = tx.QueryRow(ctx, insertEventSQL,
			ev.ID,
			ev.TS.Time,
			ev.Machine,
			session,
			parent,
			ev.Harness,
			string(ev.Kind),
			ev.Source,
			paired,
			content,
		).Scan(&seq)
		if errors.Is(err, pgx.ErrNoRows) {
			// ON CONFLICT DO NOTHING skipped an event whose ID is already
			// stored, so there is no row to return for it.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("store: insert event %s: %w", ev.ID, err)
		}
		stored = append(stored, StoredEvent{Seq: seq, Event: ev})
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("store: commit batch: %w", err)
	}
	return stored, nil
}

// insertEventSQL inserts one event and returns its hub-assigned seq. ON
// CONFLICT DO NOTHING makes a duplicate ID (from a resend, or twice within one
// batch) a no-op that returns no row.
const insertEventSQL = `INSERT INTO events
	(id, ts, machine, session, parent_session, harness, kind, source, paired_machine_id, content)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	ON CONFLICT (id) DO NOTHING
	RETURNING seq`

// ReplayEvents returns the stored events with seq greater than after, oldest
// first, at most limit rows. A non-empty session or machine restricts the
// result to events whose value matches exactly. The event is decoded from its
// sealed content; the row ID is authenticated as additional data and checked
// against the decoded event's ID, so a replayed frame and a live frame carry
// the same event object. Rows whose content is NULL are skipped (with only a
// count logged), so one unconverted or bad row cannot stop the stream; other
// content that cannot be opened is still an error for the request. Error
// messages name only the seq, never event content. The caller pages by passing
// the last returned seq as after.
func (p *Postgres) ReplayEvents(ctx context.Context, after int64, session, machine string, limit int) ([]StoredEvent, error) {
	if limit <= 0 {
		return nil, nil
	}
	key, err := p.eventContentKey()
	if err != nil {
		return nil, err
	}

	var stored []StoredEvent
	cursor := after
	var skipped int64
	for len(stored) < limit {
		remaining := limit - len(stored)
		query := `SELECT seq, id, content FROM events WHERE seq > $1`
		args := []any{cursor}
		if session != "" {
			args = append(args, session)
			query += fmt.Sprintf(" AND session = $%d", len(args))
		}
		if machine != "" {
			args = append(args, machine)
			query += fmt.Sprintf(" AND machine = $%d", len(args))
		}
		args = append(args, remaining)
		query += fmt.Sprintf(" ORDER BY seq LIMIT $%d", len(args))

		rows, err := p.pool.Query(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("store: query replay: %w", err)
		}
		scanned := 0
		var scanErr error
		for rows.Next() {
			var (
				seq     int64
				id      string
				content []byte
			)
			if err := rows.Scan(&seq, &id, &content); err != nil {
				scanErr = fmt.Errorf("store: scan replay row: %w", err)
				break
			}
			scanned++
			cursor = seq
			if content == nil {
				skipped++
				continue
			}
			plain, err := key.OpenEventContent(id, content)
			if err != nil {
				scanErr = fmt.Errorf("store: open event content for seq %d: %w", seq, err)
				break
			}
			var ev event.Event
			if err := json.Unmarshal(plain, &ev); err != nil {
				scanErr = fmt.Errorf("store: event content for seq %d could not be decoded", seq)
				break
			}
			if ev.ID != id {
				scanErr = fmt.Errorf("store: event content for seq %d does not match its row", seq)
				break
			}
			stored = append(stored, StoredEvent{Seq: seq, Event: ev})
		}
		if scanErr == nil {
			if err := rows.Err(); err != nil {
				scanErr = fmt.Errorf("store: read replay rows: %w", err)
			}
		}
		rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		if scanned == 0 {
			break
		}
	}
	if skipped > 0 {
		p.logf("event replay skipped %d rows with content IS NULL", skipped)
	}
	return stored, nil
}

// migrate applies every embedded migration that schema_migrations does not
// record yet. A session-level advisory lock serializes concurrent hub
// processes; each migration and its version record commit in one transaction,
// so an interrupted run leaves the schema at a consistent version.
func (p *Postgres) migrate(ctx context.Context) error {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("store: acquire migration connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		return fmt.Errorf("store: acquire migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationLockKey)
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    integer PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return fmt.Errorf("store: list migrations: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		version, err := migrationVersion(entry.Name())
		if err != nil {
			return err
		}

		var applied bool
		if err := conn.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version,
		).Scan(&applied); err != nil {
			return fmt.Errorf("store: check migration %d: %w", version, err)
		}
		if applied {
			continue
		}

		sqlBytes, err := migrationFiles.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return fmt.Errorf("store: read migration %d: %w", version, err)
		}
		if err := p.applyMigration(ctx, conn, version, sqlBytes); err != nil {
			return err
		}
		if p.log != nil {
			_, _ = fmt.Fprintf(p.log, "store: applied migration %d\n", version)
		}
	}
	return nil
}

// applyMigration runs one migration and records its version in a single
// transaction. The rollback is deferred so a failed commit cannot leave the
// pooled connection in an open or aborted transaction.
func (p *Postgres) applyMigration(ctx context.Context, conn *pgxpool.Conn, version int, sqlBytes []byte) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin migration %d: %w", version, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("store: apply migration %d: %w", version, err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO schema_migrations (version) VALUES ($1)`, version,
	); err != nil {
		return fmt.Errorf("store: record migration %d: %w", version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit migration %d: %w", version, err)
	}
	return nil
}

// migrationVersion parses the leading number of a migration file name, for
// example "0001_events.sql" -> 1.
func migrationVersion(name string) (int, error) {
	prefix, _, found := strings.Cut(name, "_")
	if !found {
		return 0, fmt.Errorf("store: migration %q has no version prefix", name)
	}
	version, err := strconv.Atoi(prefix)
	if err != nil || version <= 0 {
		return 0, fmt.Errorf("store: migration %q has an invalid version prefix", name)
	}
	return version, nil
}

// redactError removes the database URL and its password from an error message.
// Database drivers can echo the connection string in parse and dial errors, and
// the URL holds a password that must never reach a log line.
func redactError(err error, databaseURL string) error {
	msg := err.Error()
	if databaseURL != "" {
		msg = strings.ReplaceAll(msg, databaseURL, "[database URL]")
		if u, parseErr := url.Parse(databaseURL); parseErr == nil && u.User != nil {
			if password, ok := u.User.Password(); ok && password != "" {
				msg = strings.ReplaceAll(msg, password, "[password]")
			}
		}
	}
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}
