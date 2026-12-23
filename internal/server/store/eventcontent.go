package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/hubkey"
)

const (
	// eventBackfillBatchSize is how many plaintext rows one backfill
	// transaction converts.
	eventBackfillBatchSize = 500
	// eventPurgeBatchSize is the most rows one purge DELETE removes, so a large
	// backlog does not hold a long lock.
	eventPurgeBatchSize = 10000
)

// ErrEventKeyMissing means the store has no event content key configured. The
// store never stores event content without encryption.
var ErrEventKeyMissing = errors.New("store: event encryption key is not configured")

// eventPurgeBatchHook, when set by a test, observes the rows deleted by each
// purge statement.
var eventPurgeBatchHook func(int64)

type plaintextEvent struct {
	seq int64
	id  string
	raw []byte
}

// BackfillEventContent converts rows stored before event content encryption.
// In batches of 500, in seq order, it reads rows where content IS NULL,
// decodes raw, applies the same secret redaction and pseudonyms as ingest,
// seals the event JSON with the event ID as additional data, and clears data,
// raw and target in the same transaction. It is idempotent and safe to run
// again after an interruption: already converted rows are skipped and each
// committed batch is independent. A row whose raw bytes are not a decodable
// event is skipped: if the bytes are at least valid JSON they are sealed as
// they are, otherwise the row is dropped. Counts only are logged. It returns
// the number of rows sealed and never includes event content in an error.
func (p *Postgres) BackfillEventContent(ctx context.Context, key *hubkey.PayloadKey) (int64, error) {
	if key == nil {
		return 0, ErrEventKeyMissing
	}
	var total, after, skipped, dropped int64
	for {
		converted, skippedBatch, droppedBatch, last, more, err := p.backfillEventContentBatchCounts(ctx, key, after, eventBackfillBatchSize)
		if err != nil {
			return total, err
		}
		total += converted
		skipped += skippedBatch
		dropped += droppedBatch
		if !more {
			if skipped > 0 || dropped > 0 {
				p.logf("event content backfill: skipped %d undecodable rows, dropped %d unreadable rows", skipped, dropped)
			}
			return total, nil
		}
		after = last
	}
}

// backfillEventContentBatch converts one batch of at most batchSize plaintext
// rows with seq greater than afterSeq. It returns the number converted, the
// last selected seq and whether another batch may remain.
func (p *Postgres) backfillEventContentBatch(
	ctx context.Context,
	key *hubkey.PayloadKey,
	afterSeq int64,
	batchSize int,
) (converted, lastSeq int64, more bool, err error) {
	converted, skipped, dropped, lastSeq, more, err := p.backfillEventContentBatchCounts(ctx, key, afterSeq, batchSize)
	if skipped > 0 || dropped > 0 {
		p.logf("event content backfill: skipped %d undecodable rows, dropped %d unreadable rows", skipped, dropped)
	}
	return converted, lastSeq, more, err
}

// backfillEventContentBatchCounts is backfillEventContentBatch with the
// skip/drop counts returned to the caller for its aggregate log line.
func (p *Postgres) backfillEventContentBatchCounts(
	ctx context.Context,
	key *hubkey.PayloadKey,
	afterSeq int64,
	batchSize int,
) (converted, skipped, dropped, lastSeq int64, more bool, err error) {
	if batchSize <= 0 {
		batchSize = eventBackfillBatchSize
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, 0, 0, afterSeq, false, fmt.Errorf("store: begin event backfill: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	rows, err := tx.Query(ctx, `SELECT seq, id, raw FROM events
		WHERE content IS NULL AND seq > $1
		ORDER BY seq
		LIMIT $2`, afterSeq, batchSize)
	if err != nil {
		return 0, 0, 0, afterSeq, false, fmt.Errorf("store: select plaintext events: %w", err)
	}
	var pending []plaintextEvent
	for rows.Next() {
		var row plaintextEvent
		if err := rows.Scan(&row.seq, &row.id, &row.raw); err != nil {
			rows.Close()
			return 0, 0, 0, afterSeq, false, fmt.Errorf("store: scan plaintext event: %w", err)
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, 0, 0, afterSeq, false, fmt.Errorf("store: read plaintext events: %w", err)
	}
	rows.Close()

	if len(pending) == 0 {
		return 0, 0, 0, afterSeq, false, nil
	}

	for _, row := range pending {
		var plain []byte
		var ev event.Event
		if err := json.Unmarshal(row.raw, &ev); err != nil {
			if !json.Valid(row.raw) {
				// The row has no usable JSON at all (for example old raw is
				// NULL). Drop it so replay does not keep meeting a plaintext
				// row it cannot convert.
				if _, delErr := tx.Exec(ctx,
					`DELETE FROM events WHERE seq = $1 AND content IS NULL`, row.seq); delErr != nil {
					return converted, skipped, dropped, afterSeq, false, fmt.Errorf("store: drop unreadable event seq %d: %w", row.seq, delErr)
				}
				dropped++
				continue
			}
			// Valid JSON that is not an event object: seal the raw bytes as
			// they are instead of failing the whole backfill.
			skipped++
			plain = row.raw
		} else {
			hubkey.SanitizeEvent(&ev, key)
			plain, err = ev.MarshalJSON()
			if err != nil {
				if json.Valid(row.raw) {
					skipped++
					plain = row.raw
				} else {
					if _, delErr := tx.Exec(ctx,
						`DELETE FROM events WHERE seq = $1 AND content IS NULL`, row.seq); delErr != nil {
						return converted, skipped, dropped, afterSeq, false, fmt.Errorf("store: drop unreadable event seq %d: %w", row.seq, delErr)
					}
					dropped++
					continue
				}
			}
		}
		content, err := key.SealEventContent(row.id, plain)
		if err != nil {
			return converted, skipped, dropped, afterSeq, false, fmt.Errorf("store: plaintext event seq %d could not be sealed: %w", row.seq, err)
		}
		tag, err := tx.Exec(ctx, `UPDATE events
			SET content = $1, data = NULL, raw = NULL, target = NULL
			WHERE seq = $2 AND content IS NULL`, content, row.seq)
		if err != nil {
			return converted, skipped, dropped, afterSeq, false, fmt.Errorf("store: convert event seq %d: %w", row.seq, err)
		}
		converted += tag.RowsAffected()
	}

	if err := tx.Commit(ctx); err != nil {
		return converted, skipped, dropped, afterSeq, false, fmt.Errorf("store: commit event backfill: %w", err)
	}
	return converted, skipped, dropped, pending[len(pending)-1].seq, len(pending) == batchSize, nil
}

// PurgeEvents deletes events whose hub receive time (received_at, not the
// client's ts) is before cutoff. It deletes in batches of 10,000 rows, one
// statement per batch, until none remain, and returns the total removed. It
// never returns event content.
func (p *Postgres) PurgeEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		tag, err := p.pool.Exec(ctx, `DELETE FROM events WHERE seq IN (
			SELECT seq FROM events
			WHERE received_at < $1
			ORDER BY received_at
			LIMIT $2
		)`, cutoff, eventPurgeBatchSize)
		if err != nil {
			return total, fmt.Errorf("store: purge events: %w", err)
		}
		n := tag.RowsAffected()
		total += n
		if eventPurgeBatchHook != nil {
			eventPurgeBatchHook(n)
		}
		if n == 0 {
			return total, nil
		}
	}
}
