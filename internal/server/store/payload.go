package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	// ErrModelCallNotFound means no model call has the requested id.
	ErrModelCallNotFound = errors.New("store: model call not found")
	// ErrPayloadBlockNotFound means no payload block has the requested hash.
	ErrPayloadBlockNotFound = errors.New("store: payload block not found")
)

// PayloadBlock is one encrypted, content-addressed payload block. Hash is the
// SHA-256 of the redacted plaintext and is also the AES-GCM additional data.
type PayloadBlock struct {
	Hash       []byte
	Nonce      []byte
	Ciphertext []byte
	PlainSize  int
}

// ModelCall is one stored model call: its skeleton block hash, the ordered
// hashes of its content blocks, and its response block hash. Session and
// ClaudeSessionID are nil when unknown.
type ModelCall struct {
	RequestID       string
	Session         *string
	ClaudeSessionID *string
	CreatedAt       time.Time
	Class           string
	RequestSkeleton []byte
	ResponseBlock   []byte
	RequestBlocks   [][]byte
	Incomplete      bool
	// IncompleteReason is the short reason code for an incomplete call, or
	// nil when the call is complete.
	IncompleteReason *string
}

// InsertPayloadBlocks stores the blocks in one transaction. A hash that is
// already stored is left alone except that its last_used_at is refreshed, so a
// shared system prompt or tool definition is stored exactly once.
func (p *Postgres) InsertPayloadBlocks(ctx context.Context, blocks []PayloadBlock) error {
	if len(blocks) == 0 {
		return nil
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin payload block transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	for _, block := range blocks {
		if _, err := tx.Exec(ctx, insertPayloadBlockSQL,
			block.Hash, block.Nonce, block.Ciphertext, block.PlainSize,
		); err != nil {
			return fmt.Errorf("store: insert payload block: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit payload blocks: %w", err)
	}
	return nil
}

const insertPayloadBlockSQL = `INSERT INTO payload_blocks
	(hash, nonce, ciphertext, plain_size)
	VALUES ($1, $2, $3, $4)
	ON CONFLICT (hash) DO UPDATE SET last_used_at = now()`

// InsertModelCall stores one call record. An already stored request_id is
// ignored.
func (p *Postgres) InsertModelCall(ctx context.Context, call ModelCall) error {
	requestBlocks := call.RequestBlocks
	if requestBlocks == nil {
		// request_blocks is NOT NULL; nil can encode as SQL NULL, while an empty
		// slice encodes as an empty array.
		requestBlocks = [][]byte{}
	}
	_, err := p.pool.Exec(ctx, insertModelCallSQL,
		call.RequestID,
		call.Session,
		call.ClaudeSessionID,
		call.CreatedAt,
		call.Class,
		call.RequestSkeleton,
		call.ResponseBlock,
		requestBlocks,
		call.Incomplete,
		call.IncompleteReason,
	)
	if err != nil {
		return fmt.Errorf("store: insert model call: %w", err)
	}
	return nil
}

const insertModelCallSQL = `INSERT INTO model_calls
	(request_id, session, claude_session_id, created_at, class,
	 request_skeleton, response_block, request_blocks, incomplete, incomplete_reason)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	ON CONFLICT (request_id) DO NOTHING`

// incompleteCallSkeleton is the placeholder stored as request_skeleton when a
// call's payload was dropped before any block was written. It is the same
// marker the gateway uses for a body it could not parse.
var incompleteCallSkeleton = []byte(`{"incomplete":true}`)

// incompleteCallSkeletonHash is the SHA-256 of incompleteCallSkeleton, computed
// once. It is a valid 32-byte hash with no corresponding payload block, which
// is why a call carrying it is always marked incomplete.
var incompleteCallSkeletonHash = func() []byte {
	sum := sha256.Sum256(incompleteCallSkeleton)
	return append([]byte(nil), sum[:]...)
}()

// InsertIncompleteModelCall stores a call whose payload was dropped before any
// block could be written, for example because the gateway's payload queue was
// full. The row is always marked incomplete, has no response block and
// references no request blocks, so it records that the call happened without
// pointing at blocks that were never stored. When call.RequestSkeleton is
// empty, a fixed placeholder skeleton hash is used because the column is NOT
// NULL. An already stored request_id is ignored.
func (p *Postgres) InsertIncompleteModelCall(ctx context.Context, call ModelCall) error {
	if len(call.RequestSkeleton) == 0 {
		call.RequestSkeleton = incompleteCallSkeletonHash
	}
	call.ResponseBlock = nil
	call.RequestBlocks = [][]byte{}
	call.Incomplete = true
	return p.InsertModelCall(ctx, call)
}

// LoadModelCall returns one stored call.
func (p *Postgres) LoadModelCall(ctx context.Context, requestID string) (ModelCall, error) {
	var (
		call             ModelCall
		session          *string
		claudeSessionID  *string
		responseBlock    []byte
		incompleteReason *string
	)
	err := p.pool.QueryRow(ctx, loadModelCallSQL, requestID).Scan(
		&call.RequestID,
		&session,
		&claudeSessionID,
		&call.CreatedAt,
		&call.Class,
		&call.RequestSkeleton,
		&responseBlock,
		&call.RequestBlocks,
		&call.Incomplete,
		&incompleteReason,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ModelCall{}, ErrModelCallNotFound
	}
	if err != nil {
		return ModelCall{}, fmt.Errorf("store: load model call: %w", err)
	}
	call.Session = session
	call.ClaudeSessionID = claudeSessionID
	call.ResponseBlock = responseBlock
	call.IncompleteReason = incompleteReason
	return call, nil
}

const loadModelCallSQL = `SELECT
	request_id, session, claude_session_id, created_at, class,
	request_skeleton, response_block, request_blocks, incomplete, incomplete_reason
	FROM model_calls WHERE request_id = $1`

// LoadPayloadBlock returns one stored block by hash.
func (p *Postgres) LoadPayloadBlock(ctx context.Context, hash []byte) (PayloadBlock, error) {
	var block PayloadBlock
	err := p.pool.QueryRow(ctx, loadPayloadBlockSQL, hash).Scan(
		&block.Hash, &block.Nonce, &block.Ciphertext, &block.PlainSize,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PayloadBlock{}, ErrPayloadBlockNotFound
	}
	if err != nil {
		return PayloadBlock{}, fmt.Errorf("store: load payload block: %w", err)
	}
	return block, nil
}

const loadPayloadBlockSQL = `SELECT hash, nonce, ciphertext, plain_size
	FROM payload_blocks WHERE hash = $1`

// PurgePayloads deletes model calls created before cutoff, then deletes every
// payload block no remaining call references. It returns how many calls and
// blocks were removed; it never returns payload content.
func (p *Postgres) PurgePayloads(ctx context.Context, cutoff time.Time) (calls, blocks int64, err error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("store: begin purge transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	tag, err := tx.Exec(ctx, `DELETE FROM model_calls WHERE created_at < $1`, cutoff)
	if err != nil {
		return 0, 0, fmt.Errorf("store: purge model calls: %w", err)
	}
	calls = tag.RowsAffected()

	tag, err = tx.Exec(ctx, deleteOrphanPayloadBlocksSQL)
	if err != nil {
		return 0, 0, fmt.Errorf("store: purge payload blocks: %w", err)
	}
	blocks = tag.RowsAffected()

	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("store: commit purge: %w", err)
	}
	return calls, blocks, nil
}

// deleteOrphanPayloadBlocksSQL removes blocks that no call references as its
// skeleton, response or one of its ordered request blocks, but only after they
// have gone unused for an hour. The gateway commits blocks before it inserts
// the model_calls row, so a block committed moments ago may not be referenced
// yet; deleting it immediately would leave the call pointing at a missing
// block. The two NOT EXISTS clauses let PostgreSQL use the per-column indexes
// (including the GIN index on request_blocks) instead of scanning every call
// for every block.
const deleteOrphanPayloadBlocksSQL = `DELETE FROM payload_blocks pb
	WHERE pb.last_used_at < now() - interval '1 hour'
	  AND NOT EXISTS (
		SELECT 1 FROM model_calls mc
		WHERE mc.request_skeleton = pb.hash
		   OR mc.response_block = pb.hash
	  )
	  AND NOT EXISTS (
		SELECT 1 FROM model_calls mc
		WHERE mc.request_blocks @> ARRAY[pb.hash]
	  )`
