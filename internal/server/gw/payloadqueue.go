package gw

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

const (
	// DefaultPayloadQueueSize bounds the number of calls waiting to be stored.
	// Past it, a call's payload is dropped; forwarding is never affected.
	DefaultPayloadQueueSize = 256

	// droppedCallQueueSize bounds the separate queue that records the calls
	// whose payload was dropped because the main queue was full. It is small
	// because each entry is only a call row's metadata, not a payload.
	droppedCallQueueSize = 64

	// payloadStoreTimeout bounds one call's block and row insert. It runs in the
	// background, so a database that hangs cannot hold a forwarded request open.
	payloadStoreTimeout = 10 * time.Second
)

// PayloadSink receives one call's raw request and response bodies after
// forwarding finishes. Record must never block the forwarding path.
type PayloadSink interface {
	Record(CallPayload)
}

// CallPayload is what the recorder hands to the payload store. RequestBody and
// ResponseBody are raw; the store redacts and pseudonymizes them before hashing
// or encrypting. The bodies are never logged.
type CallPayload struct {
	RequestID        string
	Session          string
	ClaudeSessionID  string
	Class            string
	CreatedAt        time.Time
	RequestBody      []byte
	ResponseBody     []byte
	Incomplete       bool
	IncompleteReason string

	// logged is set by the recorder when it already wrote the one incomplete
	// log line for this call, so the queue does not write a second line. It is
	// unexported because it is internal bookkeeping, not part of the payload.
	logged bool
}

// PayloadWriter stores encrypted blocks and call rows. *store.Postgres
// implements it.
type PayloadWriter interface {
	InsertPayloadBlocks(ctx context.Context, blocks []store.PayloadBlock) error
	InsertModelCall(ctx context.Context, call store.ModelCall) error
}

// incompleteWriter records a call row that has no blocks. *store.Postgres
// implements it. A writer that does not implement it still gets the row
// through InsertModelCall, with the incomplete flag set and no block
// references.
type incompleteWriter interface {
	InsertIncompleteModelCall(ctx context.Context, call store.ModelCall) error
}

// PayloadQueueConfig configures a PayloadQueue.
type PayloadQueueConfig struct {
	// Writer stores the blocks and call rows. Required.
	Writer PayloadWriter
	// Key encrypts blocks and derives pseudonyms. Required.
	Key *PayloadKey
	// Log receives failure lines without payload text. Nil discards them.
	Log io.Writer
	// QueueSize bounds the number of pending calls. Zero means
	// DefaultPayloadQueueSize.
	QueueSize int
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// PayloadQueue redacts, splits, encrypts and stores call payloads in the
// background. Record never waits for the database: it builds the job on the
// calling goroutine and then does a non-blocking send. When the queue is full,
// the call's payload is dropped and the count is reported, but the call itself
// is still recorded as an incomplete row through a second, separately bounded
// queue. Forwarding and the metadata events are unaffected either way.
type PayloadQueue struct {
	writer         PayloadWriter
	key            *PayloadKey
	log            io.Writer
	now            func() time.Time
	ch             chan payloadJob
	incompleteCh   chan store.ModelCall
	done           chan struct{}
	incompleteDone chan struct{}
	mu             sync.Mutex
	closed         bool
	dropped        atomic.Int64
	dropNoted      atomic.Bool
}

type payloadJob struct {
	call   store.ModelCall
	blocks []store.PayloadBlock
	logged bool
}

// NewPayloadQueue starts the background worker.
func NewPayloadQueue(cfg PayloadQueueConfig) *PayloadQueue {
	size := cfg.QueueSize
	if size <= 0 {
		size = DefaultPayloadQueueSize
	}
	logOut := cfg.Log
	if logOut == nil {
		logOut = io.Discard
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	q := &PayloadQueue{
		writer:         cfg.Writer,
		key:            cfg.Key,
		log:            logOut,
		now:            now,
		ch:             make(chan payloadJob, size),
		incompleteCh:   make(chan store.ModelCall, droppedCallQueueSize),
		done:           make(chan struct{}),
		incompleteDone: make(chan struct{}),
	}
	go q.run()
	go q.runIncomplete()
	return q
}

// Record schedules one call for storage. It never blocks: if the queue is full
// the payload is dropped and counted, and the call is queued for an incomplete
// row on a separate non-blocking path.
func (q *PayloadQueue) Record(call CallPayload) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.mu.Unlock()

	job := q.build(call)
	if job == nil {
		return
	}

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	select {
	case q.ch <- *job:
		q.mu.Unlock()
		return
	default:
	}
	q.dropped.Add(1)
	if q.dropNoted.CompareAndSwap(false, true) {
		q.logf("payload queue full; dropping payload storage for some calls")
	}
	if !job.logged {
		q.logIncomplete(call.RequestID, reasonQueueFull)
	}
	// The call happened even though its payload was dropped. Queue a row with
	// no blocks on the separate bounded queue. This send is non-blocking too,
	// so even a full incomplete queue cannot hold forwarding up.
	select {
	case q.incompleteCh <- incompleteCallFrom(job):
	default:
	}
	q.mu.Unlock()
}

// Close stops accepting jobs and waits for both queues to finish. It is safe
// to call once; a second call returns immediately.
func (q *PayloadQueue) Close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	close(q.ch)
	close(q.incompleteCh)
	q.mu.Unlock()
	<-q.done
	<-q.incompleteDone
}

// Dropped reports how many calls were dropped because the queue was full.
func (q *PayloadQueue) Dropped() int64 { return q.dropped.Load() }

func (q *PayloadQueue) run() {
	defer close(q.done)
	for job := range q.ch {
		q.storeJob(job)
	}
}

// runIncomplete drains the separate queue that records calls whose payload was
// dropped. It never shares a worker with the payload queue, so a stuck payload
// insert cannot delay these rows.
func (q *PayloadQueue) runIncomplete() {
	defer close(q.incompleteDone)
	for call := range q.incompleteCh {
		ctx, cancel := context.WithTimeout(context.Background(), payloadStoreTimeout)
		err := q.insertIncomplete(ctx, call)
		cancel()
		if err != nil {
			q.logf("incomplete call storage failed: %v", err)
		}
	}
}

// incompleteCallFrom builds the row for a call whose payload was dropped. It
// keeps the identifying fields and drops every block reference; the store's
// InsertIncompleteModelCall adds the placeholder skeleton and the incomplete
// flag.
func incompleteCallFrom(job *payloadJob) store.ModelCall {
	return store.ModelCall{
		RequestID:        job.call.RequestID,
		Session:          job.call.Session,
		ClaudeSessionID:  job.call.ClaudeSessionID,
		CreatedAt:        job.call.CreatedAt,
		Class:            job.call.Class,
		RequestBlocks:    [][]byte{},
		Incomplete:       true,
		IncompleteReason: reasonPtr(reasonQueueFull),
	}
}

// incompleteCallSkeletonHash mirrors the store's placeholder skeleton hash, so
// a writer without InsertIncompleteModelCall still receives a valid non-null
// request_skeleton.
var incompleteCallSkeletonHash = func() []byte {
	sum := sha256.Sum256([]byte(`{"incomplete":true}`))
	return append([]byte(nil), sum[:]...)
}()

// insertIncomplete stores one call row with no blocks. The real store's
// InsertIncompleteModelCall is preferred; a writer without it still gets the
// row through InsertModelCall with the incomplete flag set.
func (q *PayloadQueue) insertIncomplete(ctx context.Context, call store.ModelCall) error {
	if writer, ok := q.writer.(incompleteWriter); ok {
		return writer.InsertIncompleteModelCall(ctx, call)
	}
	call.RequestSkeleton = incompleteCallSkeletonHash
	call.ResponseBlock = nil
	call.RequestBlocks = [][]byte{}
	call.Incomplete = true
	return q.writer.InsertModelCall(ctx, call)
}

// storeJob writes the blocks and then the call row. If block storage fails,
// the call is still written with incomplete set: it references the missing
// blocks but records that the call happened.
func (q *PayloadQueue) storeJob(job payloadJob) {
	ctx, cancel := context.WithTimeout(context.Background(), payloadStoreTimeout)
	defer cancel()

	logged := job.logged
	if err := q.writer.InsertPayloadBlocks(ctx, job.blocks); err != nil {
		job.call.Incomplete = true
		job.call.IncompleteReason = reasonPtr(reasonStoreError)
		if !logged {
			q.logIncomplete(job.call.RequestID, reasonStoreError)
			logged = true
		}
	}
	if err := q.writer.InsertModelCall(ctx, job.call); err != nil {
		if !logged {
			q.logIncomplete(job.call.RequestID, reasonStoreError)
			logged = true
		}
	}
	if !logged && job.call.Incomplete && job.call.IncompleteReason != nil {
		q.logIncomplete(job.call.RequestID, *job.call.IncompleteReason)
	}
}

// build redacts, splits, hashes and encrypts one call. It runs on the
// recorder's goroutine and never touches the database.
func (q *PayloadQueue) build(call CallPayload) *payloadJob {
	if q.key == nil {
		return nil
	}
	createdAt := call.CreatedAt
	if createdAt.IsZero() {
		createdAt = q.now()
	}
	reason := call.IncompleteReason
	incomplete := call.Incomplete || reason != ""

	skeleton, skeletonHash, content, ordered, requestIncomplete := SplitRequest(call.RequestBody, q.key)
	if requestIncomplete {
		incomplete = true
		if reason == "" {
			reason = reasonRequestIncomplete
		}
	}

	blocks := make([]store.PayloadBlock, 0, len(content)+2)

	nonce, ciphertext, err := q.key.Encrypt(skeleton, skeletonHash)
	if err != nil {
		incomplete = true
		if reason == "" {
			reason = reasonStoreError
		}
	} else {
		blocks = append(blocks, store.PayloadBlock{
			Hash:       skeletonHash,
			Nonce:      nonce,
			Ciphertext: ciphertext,
			PlainSize:  len(skeleton),
		})
	}

	for _, block := range content {
		nonce, ciphertext, err := q.key.Encrypt(block.Plain, block.Hash)
		if err != nil {
			incomplete = true
			if reason == "" {
				reason = reasonStoreError
			}
			continue
		}
		blocks = append(blocks, store.PayloadBlock{
			Hash:       block.Hash,
			Nonce:      nonce,
			Ciphertext: ciphertext,
			PlainSize:  len(block.Plain),
		})
	}

	var responseHash []byte
	if len(call.ResponseBody) > 0 {
		plain, hash, ok := BuildResponseBlock(call.ResponseBody, q.key)
		if !ok {
			incomplete = true
			if reason == "" {
				reason = reasonNonMessageReply
			}
		} else if nonce, ciphertext, err := q.key.Encrypt(plain, hash); err != nil {
			incomplete = true
			if reason == "" {
				reason = reasonStoreError
			}
		} else {
			responseHash = hash
			blocks = append(blocks, store.PayloadBlock{
				Hash:       hash,
				Nonce:      nonce,
				Ciphertext: ciphertext,
				PlainSize:  len(plain),
			})
		}
	} else {
		// A complete call always has a response block. No response body means
		// the reply was an error, aborted, or not a message; keep the reason
		// the recorder supplied, or mark a non-message reply if none did.
		incomplete = true
		if reason == "" {
			reason = reasonNonMessageReply
		}
	}

	requestBlocks := ordered
	if requestBlocks == nil {
		// request_blocks is NOT NULL; an empty Go slice encodes as an empty
		// array, while nil can encode as NULL.
		requestBlocks = [][]byte{}
	}

	var incompleteReason *string
	if incomplete {
		if reason == "" {
			reason = reasonRequestIncomplete
		}
		incompleteReason = reasonPtr(reason)
	}
	return &payloadJob{
		call: store.ModelCall{
			RequestID:        call.RequestID,
			Session:          nilIfEmpty(call.Session),
			ClaudeSessionID:  nilIfEmpty(call.ClaudeSessionID),
			CreatedAt:        createdAt,
			Class:            call.Class,
			RequestSkeleton:  skeletonHash,
			ResponseBlock:    responseHash,
			RequestBlocks:    requestBlocks,
			Incomplete:       incomplete,
			IncompleteReason: incompleteReason,
		},
		blocks: blocks,
		logged: call.logged,
	}
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func reasonPtr(reason string) *string {
	if reason == "" {
		return nil
	}
	return &reason
}

// logIncomplete writes the one fixed line for an incomplete call: request ID
// and reason code only, never content or headers.
func (q *PayloadQueue) logIncomplete(requestID, reason string) {
	q.logf("incomplete call request_id=%s reason=%s", requestID, reason)
}

func (q *PayloadQueue) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(q.log, "gw: "+format+"\n", args...)
}
