package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"testing"
	"time"
)

func testHash(b byte) []byte {
	return bytes.Repeat([]byte{b}, 32)
}

func testBlock(hash []byte, plainSize int) PayloadBlock {
	return PayloadBlock{
		Hash:       hash,
		Nonce:      bytes.Repeat([]byte{0x5a}, 12),
		Ciphertext: bytes.Repeat([]byte{0xa5}, plainSize+16),
		PlainSize:  plainSize,
	}
}

func TestPayloadBlockStoredOnce(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	hash := testHash(1)
	block := testBlock(hash, 100)
	if err := db.store.InsertPayloadBlocks(ctx, []PayloadBlock{block}); err != nil {
		t.Fatalf("InsertPayloadBlocks: %v", err)
	}
	// A second call re-sends the same system block; it must not create a row.
	if err := db.store.InsertPayloadBlocks(ctx, []PayloadBlock{testBlock(hash, 100)}); err != nil {
		t.Fatalf("InsertPayloadBlocks again: %v", err)
	}

	var count int
	if err := db.store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM payload_blocks`).Scan(&count); err != nil {
		t.Fatalf("count payload blocks: %v", err)
	}
	if count != 1 {
		t.Fatalf("payload_blocks count = %d, want 1", count)
	}

	loaded, err := db.store.LoadPayloadBlock(ctx, hash)
	if err != nil {
		t.Fatalf("LoadPayloadBlock: %v", err)
	}
	if !bytes.Equal(loaded.Hash, block.Hash) || !bytes.Equal(loaded.Nonce, block.Nonce) ||
		!bytes.Equal(loaded.Ciphertext, block.Ciphertext) || loaded.PlainSize != block.PlainSize {
		t.Fatalf("loaded block = %+v, want %+v", loaded, block)
	}
}

func TestModelCallRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	session := "cc_0123456789abcdef"
	claudeSession := "0123456789abcdef"
	createdAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	reason := "upstream_error"
	call := ModelCall{
		RequestID:        "req_0123456789abcdef",
		Session:          &session,
		ClaudeSessionID:  &claudeSession,
		CreatedAt:        createdAt,
		Class:            "turn",
		RequestSkeleton:  testHash(1),
		ResponseBlock:    testHash(2),
		RequestBlocks:    [][]byte{testHash(3), testHash(4)},
		Incomplete:       true,
		IncompleteReason: &reason,
	}
	if err := db.store.InsertModelCall(ctx, call); err != nil {
		t.Fatalf("InsertModelCall: %v", err)
	}

	loaded, err := db.store.LoadModelCall(ctx, call.RequestID)
	if err != nil {
		t.Fatalf("LoadModelCall: %v", err)
	}
	if loaded.RequestID != call.RequestID || loaded.Class != call.Class || loaded.Incomplete != call.Incomplete {
		t.Fatalf("loaded call = %+v, want %+v", loaded, call)
	}
	if loaded.Session == nil || *loaded.Session != session {
		t.Errorf("Session = %v, want %q", loaded.Session, session)
	}
	if loaded.ClaudeSessionID == nil || *loaded.ClaudeSessionID != claudeSession {
		t.Errorf("ClaudeSessionID = %v, want %q", loaded.ClaudeSessionID, claudeSession)
	}
	if !loaded.CreatedAt.Equal(createdAt) {
		t.Errorf("CreatedAt = %v, want %v", loaded.CreatedAt, createdAt)
	}
	if !bytes.Equal(loaded.RequestSkeleton, call.RequestSkeleton) ||
		!bytes.Equal(loaded.ResponseBlock, call.ResponseBlock) {
		t.Errorf("hashes did not round-trip")
	}
	if loaded.IncompleteReason == nil || *loaded.IncompleteReason != reason {
		t.Errorf("IncompleteReason = %v, want %q", loaded.IncompleteReason, reason)
	}
	if !reflect.DeepEqual(loaded.RequestBlocks, call.RequestBlocks) {
		t.Errorf("RequestBlocks = %v, want %v", loaded.RequestBlocks, call.RequestBlocks)
	}
}

func TestModelCallNotFound(t *testing.T) {
	db := newTestDB(t)
	_, err := db.store.LoadModelCall(context.Background(), "req_missing")
	if !errors.Is(err, ErrModelCallNotFound) {
		t.Fatalf("LoadModelCall error = %v, want ErrModelCallNotFound", err)
	}
	_, err = db.store.LoadPayloadBlock(context.Background(), testHash(9))
	if !errors.Is(err, ErrPayloadBlockNotFound) {
		t.Fatalf("LoadPayloadBlock error = %v, want ErrPayloadBlockNotFound", err)
	}
}

func TestPurgeRemovesOldCallsAndOnlyUnreferencedBlocks(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	shared := testHash(1)
	oldSkeleton := testHash(2)
	oldResponse := testHash(3)
	oldOnly := testHash(4)
	newSkeleton := testHash(5)
	newResponse := testHash(6)
	newOnly := testHash(7)
	orphan := testHash(8)

	if err := db.store.InsertPayloadBlocks(ctx, []PayloadBlock{
		testBlock(shared, 10),
		testBlock(oldSkeleton, 20),
		testBlock(oldResponse, 30),
		testBlock(oldOnly, 40),
		testBlock(newSkeleton, 50),
		testBlock(newResponse, 60),
		testBlock(newOnly, 70),
		testBlock(orphan, 80),
	}); err != nil {
		t.Fatalf("InsertPayloadBlocks: %v", err)
	}

	oldCall := ModelCall{
		RequestID:       "req_old",
		CreatedAt:       now.Add(-40 * 24 * time.Hour),
		Class:           "turn",
		RequestSkeleton: oldSkeleton,
		ResponseBlock:   oldResponse,
		RequestBlocks:   [][]byte{shared, oldOnly},
	}
	newCall := ModelCall{
		RequestID:       "req_new",
		CreatedAt:       now.Add(-24 * time.Hour),
		Class:           "turn",
		RequestSkeleton: newSkeleton,
		ResponseBlock:   newResponse,
		RequestBlocks:   [][]byte{shared, newOnly},
	}
	for _, call := range []ModelCall{oldCall, newCall} {
		if err := db.store.InsertModelCall(ctx, call); err != nil {
			t.Fatalf("InsertModelCall %s: %v", call.RequestID, err)
		}
	}
	// The purge keeps a block for an hour after its last use, so the blocks
	// that become unreferenced when the old call is deleted must already be
	// past that grace period. The shared block stays referenced by the new call.
	ageBlocks(t, db.store, [][]byte{oldSkeleton, oldResponse, oldOnly, orphan})

	calls, blocks, err := db.store.PurgePayloads(ctx, now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("PurgePayloads: %v", err)
	}
	if calls != 1 {
		t.Errorf("purged calls = %d, want 1", calls)
	}
	if blocks != 4 {
		t.Errorf("purged blocks = %d, want 4", blocks)
	}

	if _, err := db.store.LoadModelCall(ctx, oldCall.RequestID); !errors.Is(err, ErrModelCallNotFound) {
		t.Errorf("old call still present: %v", err)
	}
	if _, err := db.store.LoadModelCall(ctx, newCall.RequestID); err != nil {
		t.Errorf("new call was removed: %v", err)
	}
	for _, hash := range [][]byte{oldSkeleton, oldResponse, oldOnly, orphan} {
		if _, err := db.store.LoadPayloadBlock(ctx, hash); !errors.Is(err, ErrPayloadBlockNotFound) {
			t.Errorf("unreferenced block %x still present: %v", hash, err)
		}
	}
	for _, hash := range [][]byte{shared, newSkeleton, newResponse, newOnly} {
		if _, err := db.store.LoadPayloadBlock(ctx, hash); err != nil {
			t.Errorf("referenced block %x was removed: %v", hash, err)
		}
	}
}

// ageBlocks moves the blocks' last_used_at more than the purge grace period
// into the past.
func ageBlocks(t *testing.T, p *Postgres, hashes [][]byte) {
	t.Helper()
	for _, hash := range hashes {
		if _, err := p.pool.Exec(context.Background(),
			`UPDATE payload_blocks SET last_used_at = now() - interval '2 hours' WHERE hash = $1`,
			hash); err != nil {
			t.Fatalf("age block %x: %v", hash, err)
		}
	}
}

// TestPurgeKeepsBlocksCommittedBeforeTheirCall covers the gateway's commit
// order: blocks are stored first and the model_calls row second, so a purge can
// run while the new blocks are still unreferenced. They must survive that run.
func TestPurgeKeepsBlocksCommittedBeforeTheirCall(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	skeleton := testHash(0x21)
	content := testHash(0x22)
	response := testHash(0x23)
	if err := db.store.InsertPayloadBlocks(ctx, []PayloadBlock{
		testBlock(skeleton, 100),
		testBlock(content, 200),
		testBlock(response, 300),
	}); err != nil {
		t.Fatalf("InsertPayloadBlocks: %v", err)
	}

	// The purge runs before the call row exists. The blocks are unreferenced
	// but freshly used, so they must survive.
	calls, blocks, err := db.store.PurgePayloads(ctx, time.Now())
	if err != nil {
		t.Fatalf("PurgePayloads: %v", err)
	}
	if calls != 0 || blocks != 0 {
		t.Fatalf("purge removed %d calls and %d fresh blocks, want none", calls, blocks)
	}
	for _, hash := range [][]byte{skeleton, content, response} {
		if _, err := db.store.LoadPayloadBlock(ctx, hash); err != nil {
			t.Errorf("fresh block %x was removed: %v", hash, err)
		}
	}

	// The call row is inserted next and references the blocks.
	call := ModelCall{
		RequestID:       "req_between",
		CreatedAt:       time.Now(),
		Class:           "turn",
		RequestSkeleton: skeleton,
		ResponseBlock:   response,
		RequestBlocks:   [][]byte{content},
	}
	if err := db.store.InsertModelCall(ctx, call); err != nil {
		t.Fatalf("InsertModelCall: %v", err)
	}

	// A later purge past retention removes the call but leaves the still-fresh
	// blocks for the next hourly run.
	calls, blocks, err = db.store.PurgePayloads(ctx, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("PurgePayloads after call insert: %v", err)
	}
	if calls != 1 {
		t.Errorf("purged calls = %d, want 1", calls)
	}
	if blocks != 0 {
		t.Errorf("purged blocks = %d, want 0 within the grace period", blocks)
	}
	for _, hash := range [][]byte{skeleton, content, response} {
		if _, err := db.store.LoadPayloadBlock(ctx, hash); err != nil {
			t.Errorf("fresh block %x was removed: %v", hash, err)
		}
	}
}

// TestPurgeDeletesUnreferencedBlocksPastGrace checks both halves of the grace
// rule: a fresh orphan survives, an orphan unused for more than an hour is
// removed.
func TestPurgeDeletesUnreferencedBlocksPastGrace(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	orphan := testHash(0x31)
	if err := db.store.InsertPayloadBlocks(ctx, []PayloadBlock{testBlock(orphan, 100)}); err != nil {
		t.Fatalf("InsertPayloadBlocks: %v", err)
	}

	calls, blocks, err := db.store.PurgePayloads(ctx, time.Now())
	if err != nil {
		t.Fatalf("PurgePayloads fresh: %v", err)
	}
	if calls != 0 || blocks != 0 {
		t.Fatalf("purge removed %d calls and %d fresh blocks, want none", calls, blocks)
	}
	if _, err := db.store.LoadPayloadBlock(ctx, orphan); err != nil {
		t.Errorf("fresh orphan was removed: %v", err)
	}

	ageBlocks(t, db.store, [][]byte{orphan})
	calls, blocks, err = db.store.PurgePayloads(ctx, time.Now())
	if err != nil {
		t.Fatalf("PurgePayloads aged: %v", err)
	}
	if calls != 0 || blocks != 1 {
		t.Errorf("purge removed %d calls and %d aged blocks, want 0 and 1", calls, blocks)
	}
	if _, err := db.store.LoadPayloadBlock(ctx, orphan); !errors.Is(err, ErrPayloadBlockNotFound) {
		t.Errorf("aged orphan still present: %v", err)
	}
}

func TestInsertIncompleteModelCallStoresNoBlocks(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	session := "cc_0123456789abcdef"
	createdAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	reason := "queue_full"
	call := ModelCall{
		RequestID: "req_dropped",
		Session:   &session,
		CreatedAt: createdAt,
		Class:     "turn",
		// A dropped payload has no stored blocks; these must be ignored.
		ResponseBlock:    testHash(0x42),
		RequestBlocks:    [][]byte{testHash(0x43)},
		IncompleteReason: &reason,
	}
	if err := db.store.InsertIncompleteModelCall(ctx, call); err != nil {
		t.Fatalf("InsertIncompleteModelCall: %v", err)
	}

	loaded, err := db.store.LoadModelCall(ctx, call.RequestID)
	if err != nil {
		t.Fatalf("LoadModelCall: %v", err)
	}
	if !loaded.Incomplete {
		t.Error("call is not marked incomplete")
	}
	if loaded.IncompleteReason == nil || *loaded.IncompleteReason != reason {
		t.Errorf("IncompleteReason = %v, want %q", loaded.IncompleteReason, reason)
	}
	if loaded.ResponseBlock != nil {
		t.Errorf("response block = %x, want none", loaded.ResponseBlock)
	}
	if len(loaded.RequestBlocks) != 0 {
		t.Errorf("request blocks = %v, want none", loaded.RequestBlocks)
	}
	wantSkeleton := sha256.Sum256([]byte(`{"incomplete":true}`))
	if !bytes.Equal(loaded.RequestSkeleton, wantSkeleton[:]) {
		t.Errorf("request skeleton = %x, want the incomplete placeholder", loaded.RequestSkeleton)
	}
	if loaded.Session == nil || *loaded.Session != session {
		t.Errorf("session = %v, want %q", loaded.Session, session)
	}
	if !loaded.CreatedAt.Equal(createdAt) {
		t.Errorf("created at = %v, want %v", loaded.CreatedAt, createdAt)
	}

	var blockCount int
	if err := db.store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM payload_blocks`).Scan(&blockCount); err != nil {
		t.Fatalf("count payload blocks: %v", err)
	}
	if blockCount != 0 {
		t.Errorf("payload_blocks count = %d, want 0", blockCount)
	}

	// A resend of the same request id is ignored.
	if err := db.store.InsertIncompleteModelCall(ctx, ModelCall{
		RequestID: call.RequestID,
		Class:     "other",
	}); err != nil {
		t.Fatalf("InsertIncompleteModelCall duplicate: %v", err)
	}
	again, err := db.store.LoadModelCall(ctx, call.RequestID)
	if err != nil {
		t.Fatalf("LoadModelCall after duplicate: %v", err)
	}
	if again.Class != "turn" {
		t.Errorf("class = %q after a duplicate insert, want %q", again.Class, "turn")
	}
}
