package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	sqlite "modernc.org/sqlite" // pure-Go SQLite driver, no cgo
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/avislash/crucible/internal/event"
)

const (
	// DefaultMaxBytes is the default total outbox size cap.
	DefaultMaxBytes int64 = 1 << 30
	// DefaultMaxAge is the default age cap.
	DefaultMaxAge = 7 * 24 * time.Hour
	// DefaultBusyTimeout bounds waiting for a SQLite lock.
	DefaultBusyTimeout = 5 * time.Second
	// DefaultTrimInterval is how often the age cap is checked.
	DefaultTrimInterval = time.Minute
	// DefaultForwardBatch is the largest batch the forwarder asks for.
	DefaultForwardBatch = 100

	// schemaVersion is the schema version this package writes.
	schemaVersion = 3
	// sizeTrimPercent is how far below the size cap trimming aims, so a full
	// outbox is not trimmed on every batch.
	sizeTrimPercent = 90
	// tsLayout is the fixed-width UTC timestamp used for age comparisons.
	tsLayout = "2006-01-02T15:04:05.000Z"
	// rowOverhead is the per-row storage estimate added to size_bytes. A
	// measurement of 6,992 tiny events in a 4 MiB outbox showed about 204 bytes
	// per row for the SQLite record plus the events_ts index (1,523,712 file
	// bytes / 6,992 rows, less 14 bytes of data); 256 leaves a safety margin.
	rowOverhead int64 = 256
	// failureLogInterval rate-limits persistent write-failure logs.
	failureLogInterval = 10 * time.Second
)

// Config configures an Outbox. Zero values use the defaults.
type Config struct {
	// Path is the database file. Empty means DefaultPath.
	Path string
	// MaxBytes is the size cap. Zero means DefaultMaxBytes.
	MaxBytes int64
	// MaxAge is the age cap. Zero means DefaultMaxAge.
	MaxAge time.Duration
	// Now is the clock used for age caps. Nil means time.Now.
	Now func() time.Time
	// Log receives one line per failure. Nil discards them.
	Log io.Writer
	// BusyTimeout bounds waiting for a lock. Zero means DefaultBusyTimeout.
	BusyTimeout time.Duration
}

// Outbox is the client-side SQLite event store. It implements the service's
// Sink: Store writes one batch in one transaction.
type Outbox struct {
	db       *sql.DB
	path     string
	maxBytes int64
	maxAge   time.Duration
	now      func() time.Time
	log      io.Writer

	// notify wakes the forwarder after a successful write.
	notify chan struct{}

	// storeMu serializes every write (Store, Ack, Trim, Reject) so the
	// in-memory storedBytes total and the database agree.
	storeMu     sync.Mutex
	storedBytes int64
	// pendingGap accumulates events lost to write failures; it is stored with
	// the next successful batch or trim.
	pendingGap     pendingGap
	lastFailureLog time.Time
	lastGapIDLog   time.Time

	badRowsMu     sync.Mutex
	loggedBadRows map[int64]struct{}

	// inflight is the sequence range the forwarder is currently sending. Trims
	// stop before it so they do not count events the hub may already have.
	inflightMu   sync.Mutex
	inflightFrom int64
	inflightTo   int64

	closeOnce sync.Once

	// failStep is a test hook called at each failure-prone step in Store. It is
	// nil in production; tests use it to exercise every mergePreparedLocked
	// path.
	failStep func(step string) error
	// onPrune is a test hook called after stale reject attempts are pruned,
	// with the number of entries remaining. Nil in production.
	onPrune func(remaining int)
	// onCorruptReject is a test hook called after the forwarder replaces a
	// corrupt row with a gap, before it fetches the next batch. Nil in
	// production.
	onCorruptReject func()
}

// Record is one stored event and its delivery sequence. Err is set when the
// row could not be decoded; the forwarder replaces such a row with a gap.
type Record struct {
	Seq   int64
	Event event.Event
	Err   error
}

// pendingGap is a merged record of events lost to write failures. count holds
// the ordinary events lost to a write failure (the "write" reason); reasons
// holds the losses reported by gap events that themselves failed to write, by
// their original reason, so folding a gap standing for N losses does not turn
// it into one unreasoned loss.
type pendingGap struct {
	count   int
	from    time.Time
	to      time.Time
	session string
	machine string
	harness string
	source  string
	reasons map[string]int
}

func (g *pendingGap) empty() bool {
	return g.count == 0 && len(g.reasons) == 0
}

func (g *pendingGap) add(e event.Event) {
	if e.Kind == event.KindGap {
		g.addGap(e)
		return
	}
	ts := e.TS.Time
	g.mergeRangeAndMeta(e, ts, ts)
	g.count++
}

// addGap merges a gap event that failed to write. The gap itself is a report,
// not another loss, so its dropped count goes into reasons under its original
// reason rather than incrementing count.
func (g *pendingGap) addGap(e event.Event) {
	from := dataTimestamp(e.Data, "from", e.TS.Time)
	to := dataTimestamp(e.Data, "to", e.TS.Time)
	// Merge metadata while empty still means "no losses yet"; the reasons map
	// is populated below.
	g.mergeRangeAndMeta(e, from, to)

	if g.reasons == nil {
		g.reasons = make(map[string]int)
	}
	reason, _ := e.Data["reason"].(string)
	if reason == "" {
		reason = "unknown"
	}
	dropped := intFromData(e.Data["dropped"])
	if dropped <= 0 {
		dropped = 1
	}
	g.reasons[reason] += dropped
	if folded, ok := e.Data["reasons"].(map[string]any); ok {
		for key, value := range folded {
			g.reasons[key] += intFromData(value)
		}
	}
}

func (g *pendingGap) mergeRangeAndMeta(e event.Event, from, to time.Time) {
	if g.empty() {
		g.session = e.Session
		g.machine = e.Machine
		g.harness = e.Harness
		g.source = e.Source
		g.from = from
		g.to = to
		return
	}
	if g.session != e.Session {
		g.session = ""
	}
	if from.Before(g.from) {
		g.from = from
	}
	if to.After(g.to) {
		g.to = to
	}
}

// droppedRow is the information a trim needs about one event it removes.
type droppedRow struct {
	seq       int64
	id        string
	ts        time.Time
	session   string
	machine   string
	harness   string
	source    string
	sizeBytes int64
}

// gapFold is the merge of gap rows a trim passes. sameCount is the dropped
// count of the trim's own reason; other holds the counts of every other reason,
// including reasons already folded into those gaps.
type gapFold struct {
	seqs      []int64
	ids       []string
	sameCount int
	other     map[string]int
	from      time.Time
	to        time.Time
	sizeBytes int64
	session   string
	machine   string
	harness   string
	source    string
	first     bool
}

// gapSize is the stored size of one gap row, used to account for gaps that a
// size trim will fold.
type gapSize struct {
	seq  int64
	size int64
}

// preparedEvent is one event encoded before the write transaction opens.
type preparedEvent struct {
	event      event.Event
	data       []byte // inline JSON or compressed payload
	compressed bool
	span       string
	sizeBytes  int64
}

// DefaultPath returns the outbox path: $XDG_STATE_HOME/crucible/outbox.db on
// Linux (default ~/.local/state/crucible/outbox.db) and
// ~/Library/Application Support/crucible/outbox.db on macOS.
func DefaultPath() (string, error) {
	switch runtime.GOOS {
	case "linux":
		if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
			return filepath.Join(dir, "crucible", "outbox.db"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("outbox: find home folder: %w", err)
		}
		return filepath.Join(home, ".local", "state", "crucible", "outbox.db"), nil
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("outbox: find home folder: %w", err)
		}
		return filepath.Join(home, "Library", "Application Support", "crucible", "outbox.db"), nil
	default:
		return "", fmt.Errorf("outbox: unsupported platform %s", runtime.GOOS)
	}
}

// Open opens (creating if needed) the outbox and migrates its schema.
func Open(cfg Config) (*Outbox, error) {
	path := cfg.Path
	if path == "" {
		var err error
		path, err = DefaultPath()
		if err != nil {
			return nil, err
		}
	}
	if err := prepareFile(path); err != nil {
		return nil, err
	}

	busy := cfg.BusyTimeout
	if busy <= 0 {
		busy = DefaultBusyTimeout
	}
	db, err := sql.Open("sqlite", dsnFor(path, false, busy))
	if err != nil {
		return nil, fmt.Errorf("outbox: open %s: %w", path, err)
	}
	// One writer connection: the service is the only writer and batches are
	// committed serially, which keeps delivery order and avoids lock churn.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	o := &Outbox{
		db:            db,
		path:          path,
		maxBytes:      cfg.MaxBytes,
		maxAge:        cfg.MaxAge,
		now:           cfg.Now,
		log:           cfg.Log,
		notify:        make(chan struct{}, 1),
		loggedBadRows: make(map[int64]struct{}),
	}
	if o.maxBytes <= 0 {
		o.maxBytes = DefaultMaxBytes
	}
	if o.maxAge <= 0 {
		o.maxAge = DefaultMaxAge
	}
	if o.now == nil {
		o.now = time.Now
	}
	if o.log == nil {
		o.log = io.Discard
	}

	if err := o.init(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}

	var total int64
	if err := db.QueryRowContext(context.Background(), `SELECT COALESCE(SUM(size_bytes), 0) FROM events`).Scan(&total); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("outbox: read stored size: %w", err)
	}
	o.storedBytes = total

	// The age cap is checked once at open; after this it runs on the timer.
	o.storeMu.Lock()
	if err := o.enforceAgeLocked(context.Background()); err != nil {
		o.logf("age trim at open: %v", err)
	}
	if err := o.enforceSizeLocked(context.Background()); err != nil {
		o.logf("size trim at open: %v", err)
	}
	o.storeMu.Unlock()

	o.warnIfFolderIsWide()
	return o, nil
}

// OpenReadOnly opens an existing outbox without creating the database or
// changing any mode. SQLite may create the -wal/-shm sidecars it needs to read
// a WAL database; the database file itself is never created or modified.
func OpenReadOnly(path string) (*Outbox, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsnFor(path, true, DefaultBusyTimeout))
	if err != nil {
		return nil, fmt.Errorf("outbox: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	var version int
	if err := db.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&version); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("outbox: read schema version of %s: %w", path, err)
	}
	if version < 1 || version > schemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("outbox: %s has unsupported schema version %d", path, version)
	}
	return &Outbox{
		db:            db,
		path:          path,
		now:           time.Now,
		log:           io.Discard,
		notify:        make(chan struct{}, 1),
		loggedBadRows: make(map[int64]struct{}),
	}, nil
}

// Close closes the database. It is safe to call more than once.
func (o *Outbox) Close() error {
	var err error
	o.closeOnce.Do(func() {
		err = o.db.Close()
	})
	return err
}

// Path returns the database file path.
func (o *Outbox) Path() string { return o.path }

// prepareFile creates the folder (0700) and database file (0600) if needed.
// It never widens permissions.
func prepareFile(path string) error {
	dir := filepath.Dir(path)
	if err := prepareDir(dir); err != nil {
		return err
	}
	// #nosec G304 -- path is the configured outbox location, not user input.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("outbox: create %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("outbox: close %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("outbox: set mode on %s: %w", path, err)
	}
	return nil
}

func prepareDir(dir string) error {
	fi, err := os.Stat(dir)
	if err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("outbox: %s is not a directory", dir)
		}
		// An existing folder is left as it is. Widening is forbidden, and
		// tightening a folder the outbox did not create could change a shared
		// directory (for example when a caller configures a path directly).
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("outbox: inspect %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("outbox: create folder %s: %w", dir, err)
	}
	// #nosec G302 -- this is a folder, and 0700 (owner-only) is its private mode.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("outbox: set mode on folder %s: %w", dir, err)
	}
	return nil
}

func (o *Outbox) warnIfFolderIsWide() {
	dir := filepath.Dir(o.path)
	fi, err := os.Stat(dir)
	if err != nil {
		return
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		o.logf("state folder %s has mode %04o; want 0700", dir, perm)
	}
}

// dsnFor builds a file: URI. The driver passes it to SQLite with
// SQLITE_OPEN_URI, so mode=ro is honoured, and applies the _pragma values
// itself. A busy timeout is always set.
func dsnFor(path string, readOnly bool, busy time.Duration) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := url.Values{}
	if readOnly {
		q.Set("mode", "ro")
	}
	ms := busy.Milliseconds()
	if ms <= 0 {
		ms = DefaultBusyTimeout.Milliseconds()
	}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", ms))
	if !readOnly {
		// auto_vacuum must be set before journal_mode(WAL) writes the database
		// header. On a new database this order makes the file incremental from
		// the start; on an existing database SQLite ignores it until VACUUM.
		q.Add("_pragma", "auto_vacuum(INCREMENTAL)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Add("_pragma", "foreign_keys(ON)")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (o *Outbox) init(ctx context.Context) error {
	var journalMode string
	if err := o.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return fmt.Errorf("outbox: read journal mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("outbox: journal mode is %q, want wal", journalMode)
	}
	if _, err := o.db.ExecContext(ctx, "PRAGMA synchronous = NORMAL"); err != nil {
		return fmt.Errorf("outbox: set synchronous: %w", err)
	}
	if _, err := o.db.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("outbox: enable foreign keys: %w", err)
	}
	if err := o.migrate(ctx); err != nil {
		return err
	}
	// Keep the WAL from growing without bound between checkpoints. The timer
	// also runs wal_checkpoint(TRUNCATE).
	walLimit := o.maxBytes / 4
	if walLimit < 1<<20 {
		walLimit = 1 << 20
	}
	if walLimit > 64<<20 {
		walLimit = 64 << 20
	}
	if _, err := o.db.ExecContext(ctx, fmt.Sprintf("PRAGMA journal_size_limit = %d", walLimit)); err != nil {
		return fmt.Errorf("outbox: set journal_size_limit: %w", err)
	}
	return o.ensureSidecarModes()
}

func (o *Outbox) migrate(ctx context.Context) error {
	var version int
	if err := o.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("outbox: read schema version: %w", err)
	}
	if version == 0 {
		// For a new database this must be set before the tables are created.
		if _, err := o.db.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
			return fmt.Errorf("outbox: set auto_vacuum: %w", err)
		}
	}
	switch version {
	case schemaVersion:
		return nil
	case 0, 1, 2:
		tx, err := o.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("outbox: begin migration: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		if version == 0 {
			for _, stmt := range schemaV1 {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("outbox: migrate: %w", err)
				}
			}
		}
		// Version 2 counts per-row storage overhead in size_bytes.
		if version < 2 {
			if _, err := tx.ExecContext(ctx, `UPDATE events SET size_bytes = size_bytes + ?`, rowOverhead); err != nil {
				return fmt.Errorf("outbox: migrate size accounting: %w", err)
			}
		}
		// Version 3 indexes only the gap rows, so findGaps never scans the
		// event table.
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS events_gaps ON events(seq) WHERE kind = 'gap'`); err != nil {
			return fmt.Errorf("outbox: migrate gap index: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return fmt.Errorf("outbox: record schema version: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("outbox: commit migration: %w", err)
		}
		if version > 0 {
			// Changing auto_vacuum on an existing database takes effect only
			// after a full VACUUM. This runs at open, before the service starts,
			// never on the timer.
			var autoVacuum int
			if err := o.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
				return fmt.Errorf("outbox: read auto_vacuum: %w", err)
			}
			if autoVacuum != 2 {
				if _, err := o.db.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
					return fmt.Errorf("outbox: enable incremental vacuum: %w", err)
				}
				if _, err := o.db.ExecContext(ctx, "VACUUM"); err != nil {
					// A concurrent reader can block the one-time VACUUM that
					// enables incremental vacuum on an existing database. The
					// outbox still works; it just cannot shrink free pages on
					// this run.
					o.logf("apply incremental vacuum: %v", err)
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("outbox: unsupported schema version %d", version)
	}
}

var schemaV1 = []string{
	`CREATE TABLE events (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL UNIQUE,
		ts TEXT NOT NULL,
		machine TEXT NOT NULL,
		session TEXT,
		parent_session TEXT,
		harness TEXT NOT NULL,
		kind TEXT NOT NULL,
		source TEXT NOT NULL,
		target TEXT NOT NULL,
		span TEXT,
		data BLOB,
		compressed INTEGER NOT NULL DEFAULT 0,
		size_bytes INTEGER NOT NULL
	)`,
	`CREATE INDEX events_ts ON events(ts)`,
	`CREATE TABLE payloads (
		event_seq INTEGER PRIMARY KEY REFERENCES events(seq) ON DELETE CASCADE,
		encoding TEXT NOT NULL,
		data BLOB NOT NULL
	)`,
}

// ensureSidecarModes keeps the WAL and shared-memory files at 0600. SQLite
// derives their mode from the database file, which prepareFile already set, but
// a file left by an older run may be wider.
func (o *Outbox) ensureSidecarModes() error {
	for _, suffix := range []string{"-wal", "-shm"} {
		path := o.path + suffix
		fi, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("outbox: inspect %s: %w", path, err)
		}
		if fi.Mode().Perm() == 0o600 {
			continue
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return fmt.Errorf("outbox: set mode on %s: %w", path, err)
		}
	}
	return nil
}

// injectFailure calls the test-only failStep hook, if one is set.
func (o *Outbox) injectFailure(step string) error {
	if o.failStep == nil {
		return nil
	}
	return o.failStep(step)
}

// Store implements the service's Sink. It writes the whole batch in one
// transaction, in batch order, after encoding and truncating each event
// outside the transaction. A row that cannot be encoded or inserted is skipped
// and folded into a gap that is stored with the next successful batch. A
// database-level failure drops the batch the same way and is logged at most
// once every 10 seconds; Store never returns a failure to the service.
func (o *Outbox) Store(ctx context.Context, batch []event.Event) error {
	if len(batch) == 0 {
		return nil
	}

	o.storeMu.Lock()
	defer o.storeMu.Unlock()

	prepared := make([]preparedEvent, 0, len(batch))
	var skipped []event.Event
	for _, e := range batch {
		p, err := prepareEvent(e)
		if err != nil {
			o.logf("skipping event %s: %v", e.ID, err)
			skipped = append(skipped, e)
			continue
		}
		prepared = append(prepared, p)
	}
	o.mergePendingLocked(skipped)

	gapEvent, hasGap := o.pendingGapEventLocked()
	if !hasGap && len(prepared) == 0 {
		return nil
	}

	var tx *sql.Tx
	var err error
	if err = o.injectFailure("begin"); err == nil {
		tx, err = o.db.BeginTx(ctx, nil)
	}
	if err != nil {
		o.mergePreparedLocked(prepared)
		o.failStoreLocked(err)
		return nil
	}
	defer func() { _ = tx.Rollback() }()

	var inserted int64
	if hasGap {
		p, err := prepareEvent(gapEvent)
		if err == nil {
			err = o.injectFailure("prepare-gap")
		}
		if err != nil {
			o.mergePreparedLocked(prepared)
			o.failStoreLocked(err)
			return nil
		}
		err = o.injectFailure("insert-gap")
		if err == nil {
			_, err = o.insertPrepared(ctx, tx, p, nil)
		}
		if err != nil {
			o.mergePreparedLocked(prepared)
			o.failStoreLocked(err)
			return nil
		}
		inserted += p.sizeBytes
	}

	var nextGap pendingGap
	var injectErr error
	if len(prepared) > 0 {
		injectErr = o.injectFailure("insert-prepared")
	}
	for _, p := range prepared {
		if injectErr != nil {
			err = injectErr
			injectErr = nil
		} else {
			_, err = o.insertPrepared(ctx, tx, p, nil)
		}
		if err != nil {
			if isConstraintError(err) {
				o.logf("skipping event %s: %v", p.event.ID, err)
				nextGap.add(p.event)
				continue
			}
			// A database-level failure loses every prepared row.
			_ = tx.Rollback()
			o.mergePreparedLocked(prepared)
			o.failStoreLocked(err)
			return nil
		}
		inserted += p.sizeBytes
	}

	err = o.injectFailure("commit")
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		o.mergePreparedLocked(prepared)
		o.failStoreLocked(err)
		return nil
	}

	// The gap inserted above covered the old pending gap.
	o.pendingGap = pendingGap{}
	if !nextGap.empty() {
		o.pendingGap = nextGap
	}
	o.storedBytes += inserted
	o.signal()

	if err := o.enforceSizeLocked(ctx); err != nil {
		o.logf("size trim: %v", err)
	}
	return nil
}

func prepareEvent(e event.Event) (preparedEvent, error) {
	dataJSON, _, _, err := prepareData(e.Data)
	if err != nil {
		return preparedEvent{}, fmt.Errorf("outbox: encode event %s data: %w", e.ID, err)
	}

	p := preparedEvent{event: e}
	stored := dataJSON
	if len(dataJSON) > compressThreshold {
		stored, err = gzipCompress(dataJSON)
		if err != nil {
			return preparedEvent{}, fmt.Errorf("outbox: compress event %s data: %w", e.ID, err)
		}
		p.compressed = true
	}
	p.data = stored
	p.sizeBytes = int64(len(stored)) + rowOverhead

	if e.Span != nil {
		spanJSON, err := marshalNoEscape(e.Span)
		if err != nil {
			return preparedEvent{}, fmt.Errorf("outbox: encode event %s span: %w", e.ID, err)
		}
		p.span = string(spanJSON)
	}
	return p, nil
}

// insertPrepared inserts one prepared event. When explicitSeq is non-nil the
// row is placed at that sequence (used to put a gap at a trim boundary).
func (o *Outbox) insertPrepared(ctx context.Context, tx *sql.Tx, p preparedEvent, explicitSeq *int64) (int64, error) {
	e := p.event
	var session any
	if e.Session != "" {
		session = e.Session
	}
	var parent any
	if e.ParentSession != nil {
		parent = *e.ParentSession
	}
	var span any
	if p.span != "" {
		span = p.span
	}
	var inline any
	if !p.compressed {
		inline = p.data
	}

	var (
		res sql.Result
		err error
	)
	args := []any{
		e.ID,
		e.TS.UTC().Format(tsLayout),
		e.Machine,
		session,
		parent,
		e.Harness,
		string(e.Kind),
		e.Source,
		e.Target,
		span,
		inline,
		boolInt(p.compressed),
		p.sizeBytes,
	}
	if explicitSeq == nil {
		res, err = tx.ExecContext(ctx, insertEventSQL, args...)
	} else {
		args = append([]any{*explicitSeq}, args...)
		res, err = tx.ExecContext(ctx, insertEventAtSQL, args...)
	}
	if err != nil {
		return 0, fmt.Errorf("outbox: insert event %s: %w", e.ID, err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("outbox: event %s sequence: %w", e.ID, err)
	}
	if p.compressed {
		if _, err := tx.ExecContext(ctx, `INSERT INTO payloads (event_seq, encoding, data) VALUES (?, 'gzip', ?)`, seq, p.data); err != nil {
			return 0, fmt.Errorf("outbox: insert payload for event %s: %w", e.ID, err)
		}
	}
	return seq, nil
}

const insertEventSQL = `INSERT INTO events
	(id, ts, machine, session, parent_session, harness, kind, source, target, span, data, compressed, size_bytes)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const insertEventAtSQL = `INSERT INTO events
	(seq, id, ts, machine, session, parent_session, harness, kind, source, target, span, data, compressed, size_bytes)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isConstraintError(err error) bool {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return sqliteErr.Code()&0xff == sqlite3.SQLITE_CONSTRAINT
	}
	return false
}

func (o *Outbox) mergePendingLocked(events []event.Event) {
	for _, e := range events {
		if e.TS.IsZero() {
			e.TS = event.NewTimestamp(o.now())
		}
		o.pendingGap.add(e)
	}
}

func (o *Outbox) mergePreparedLocked(prepared []preparedEvent) {
	for _, p := range prepared {
		o.pendingGap.add(p.event)
	}
}

func (o *Outbox) pendingGapEventLocked() (event.Event, bool) {
	if o.pendingGap.empty() {
		return event.Event{}, false
	}
	g := o.pendingGap
	// Losses whose own reason was "write" fold into the primary count.
	dropped := g.count + g.reasons["write"]
	data := map[string]any{
		"dropped": dropped,
		"from":    event.NewTimestamp(g.from),
		"to":      event.NewTimestamp(g.to),
		"reason":  "write",
	}
	if len(g.reasons) > 0 {
		reasons := make(map[string]any, len(g.reasons))
		for key, n := range g.reasons {
			if key == "write" {
				continue
			}
			reasons[key] = n
		}
		if len(reasons) > 0 {
			data["reasons"] = reasons
		}
	}
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(o.now()),
		Machine: fallback(g.machine),
		Session: g.session,
		Harness: fallback(g.harness),
		Kind:    event.KindGap,
		Source:  fallback(g.source),
		Data:    data,
	}, true
}

func (o *Outbox) failStoreLocked(err error) {
	now := o.now()
	if now.Sub(o.lastFailureLog) < failureLogInterval {
		return
	}
	o.lastFailureLog = now
	o.logf("dropping events after a write failure: %v", err)
}

// Trim enforces the age and size caps, then checks the real file size. It runs
// on the timer, never in the hook path.
func (o *Outbox) Trim(ctx context.Context) error {
	o.storeMu.Lock()
	defer o.storeMu.Unlock()

	if err := o.flushPendingGapLocked(ctx); err != nil {
		o.failStoreLocked(err)
	}
	if err := o.enforceAgeLocked(ctx); err != nil {
		return err
	}
	if err := o.enforceSizeLocked(ctx); err != nil {
		return err
	}
	return o.enforceFileSizeLocked(ctx)
}

// RunAgeTimer trims the outbox on a timer until ctx is cancelled.
func (o *Outbox) RunAgeTimer(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultTrimInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := o.Trim(ctx); err != nil {
				o.logf("trim: %v", err)
			}
		}
	}
}

func (o *Outbox) flushPendingGapLocked(ctx context.Context) error {
	if o.pendingGap.empty() {
		return nil
	}
	gapEvent, ok := o.pendingGapEventLocked()
	if !ok {
		return nil
	}
	p, err := prepareEvent(gapEvent)
	if err != nil {
		return err
	}
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := o.insertPrepared(ctx, tx, p, nil); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	o.pendingGap = pendingGap{}
	o.storedBytes += p.sizeBytes
	o.signal()
	return nil
}

func (o *Outbox) enforceSizeLocked(ctx context.Context) error {
	if o.storedBytes <= o.maxBytes {
		return nil
	}
	target := o.maxBytes * sizeTrimPercent / 100
	return o.trimSizeLocked(ctx, target)
}

// trimSizeLocked drops the oldest non-gap events until the stored bytes are at
// most target. It folds every gap row it passes (the trim's own reason into
// dropped, other reasons into reasons) into one new gap at the last dropped
// sequence. The size cap is authoritative: rows in an in-flight forwarder
// batch are trimmed too when the cap cannot otherwise be met, and the gap
// counts them (an accepted overcount, since the hub may already have them).
func (o *Outbox) trimSizeLocked(ctx context.Context, target int64) error {
	if o.storedBytes <= target {
		return nil
	}

	gapSizes, err := o.gapSizes(ctx)
	if err != nil {
		return err
	}
	rows, err := o.db.QueryContext(ctx, `SELECT seq, id, ts, session, machine, harness, source, size_bytes FROM events WHERE kind != 'gap' ORDER BY seq ASC`)
	if err != nil {
		return fmt.Errorf("outbox: list oldest events: %w", err)
	}
	remaining := o.storedBytes
	gapIdx := 0
	var dropped []droppedRow
	for rows.Next() {
		var row droppedRow
		var ts, machine, harness, source, id string
		var session sql.NullString
		if err := rows.Scan(&row.seq, &id, &ts, &session, &machine, &harness, &source, &row.sizeBytes); err != nil {
			_ = rows.Close()
			return fmt.Errorf("outbox: scan oldest event: %w", err)
		}
		// Gaps at or before this row will be folded into the new gap, so their
		// sizes count toward reaching the target.
		for gapIdx < len(gapSizes) && gapSizes[gapIdx].seq <= row.seq {
			remaining -= gapSizes[gapIdx].size
			gapIdx++
		}
		if remaining <= target {
			break
		}
		row.id = id
		row.ts, err = time.Parse(tsLayout, ts)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("outbox: parse event timestamp: %w", err)
		}
		row.session = session.String
		row.machine = machine
		row.harness = harness
		row.source = source
		dropped = append(dropped, row)
		remaining -= row.sizeBytes
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("outbox: read oldest events: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("outbox: close oldest events: %w", err)
	}
	if len(dropped) == 0 {
		return nil
	}

	boundary := dropped[len(dropped)-1].seq
	fold, err := o.foldGaps(ctx, "size", `seq <= ?`, boundary)
	if err != nil {
		return err
	}
	gapEvent := buildTrimGap("size", dropped, fold, o.now())

	excludedIDs := trimExcludedIDs(dropped, fold)
	excludedSeqs := trimExcludedSeqs(dropped, fold)
	gapID, err := o.gapIDForBoundary(ctx, boundary, excludedIDs, excludedSeqs)
	if err != nil {
		return err
	}
	gapEvent.ID = gapID

	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outbox: begin size trim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM payloads WHERE event_seq IN (SELECT seq FROM events WHERE seq <= ? AND kind != 'gap')`, boundary); err != nil {
		return fmt.Errorf("outbox: delete payloads: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE seq <= ? AND kind != 'gap'`, boundary); err != nil {
		return fmt.Errorf("outbox: delete events: %w", err)
	}
	if err := deleteFoldGaps(ctx, tx, fold); err != nil {
		return err
	}
	gapPrepared, err := prepareEvent(gapEvent)
	if err != nil {
		return fmt.Errorf("outbox: encode size gap: %w", err)
	}
	if _, err := o.insertPrepared(ctx, tx, gapPrepared, &boundary); err != nil {
		return fmt.Errorf("outbox: record size gap: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("outbox: commit size trim: %w", err)
	}

	var removed int64
	for _, row := range dropped {
		removed += row.sizeBytes
	}
	removed += fold.sizeBytes
	o.storedBytes += gapPrepared.sizeBytes - removed
	o.signal()
	return nil
}

// ageBoundarySQL finds the last old sequence through the ts index. INDEXED BY
// keeps the planner from scanning the event table to satisfy ORDER BY seq.
const ageBoundarySQL = `SELECT MAX(seq) FROM events INDEXED BY events_ts WHERE ts < ?`

// ageBoundary returns the greatest sequence whose timestamp is older than the
// cutoff, stopping before an in-flight forwarder batch. It uses the ts index
// instead of scanning the event table.
func (o *Outbox) ageBoundary(ctx context.Context, cutoff string, inflightFrom int64) (int64, bool, error) {
	q := ageBoundarySQL
	args := []any{cutoff}
	if inflightFrom > 0 {
		q += ` AND seq < ?`
		args = append(args, inflightFrom)
	}
	var boundary sql.NullInt64
	if err := o.db.QueryRowContext(ctx, q, args...).Scan(&boundary); err != nil {
		return 0, false, fmt.Errorf("outbox: find age boundary: %w", err)
	}
	if !boundary.Valid {
		return 0, false, nil
	}
	return boundary.Int64, true, nil
}

// enforceAgeLocked drops every non-gap event older than the age cap up to the
// last old sequence, folds every gap row at or before that boundary by seq
// (whatever its timestamp) into one new age gap, and stops before an in-flight
// forwarder batch. Folding by seq keeps age gaps from accumulating: the
// previous tick's age gap has a recent timestamp but a sequence at or before
// the new boundary.
func (o *Outbox) enforceAgeLocked(ctx context.Context) error {
	cutoff := o.now().Add(-o.maxAge).UTC().Format(tsLayout)
	inflightFrom, _ := o.inflightRange()

	boundary, ok, err := o.ageBoundary(ctx, cutoff, inflightFrom)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	rows, err := o.db.QueryContext(ctx, `SELECT seq, id, ts, session, machine, harness, source, size_bytes FROM events WHERE seq <= ? AND ts < ? AND kind != 'gap' ORDER BY seq ASC`, boundary, cutoff)
	if err != nil {
		return fmt.Errorf("outbox: list old events: %w", err)
	}
	var dropped []droppedRow
	for rows.Next() {
		var row droppedRow
		var ts, machine, harness, source, id string
		var session sql.NullString
		if err := rows.Scan(&row.seq, &id, &ts, &session, &machine, &harness, &source, &row.sizeBytes); err != nil {
			_ = rows.Close()
			return fmt.Errorf("outbox: scan old event: %w", err)
		}
		row.id = id
		row.ts, err = time.Parse(tsLayout, ts)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("outbox: parse old event timestamp: %w", err)
		}
		row.session = session.String
		row.machine = machine
		row.harness = harness
		row.source = source
		dropped = append(dropped, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("outbox: read old events: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("outbox: close old events: %w", err)
	}

	foldWhere := `seq <= ?`
	foldArgs := []any{boundary}
	if inflightFrom > 0 {
		foldWhere += ` AND seq < ?`
		foldArgs = append(foldArgs, inflightFrom)
	}
	fold, err := o.foldGaps(ctx, "age", foldWhere, foldArgs...)
	if err != nil {
		return err
	}
	// Fold age gaps beyond the boundary too. A clock anomaly can leave one at a
	// higher sequence while lower sequences age out, so a plain seq <= boundary
	// fold would leave two age gaps until a later boundary reached it.
	if err := o.foldAgeGapsBeyond(ctx, boundary, inflightFrom, fold); err != nil {
		return err
	}
	if len(dropped) == 0 && len(fold.seqs) == 0 {
		return nil
	}

	gapEvent := buildTrimGap("age", dropped, fold, o.now())

	excludedIDs := trimExcludedIDs(dropped, fold)
	excludedSeqs := trimExcludedSeqs(dropped, fold)
	gapID, err := o.gapIDForBoundary(ctx, boundary, excludedIDs, excludedSeqs)
	if err != nil {
		return err
	}
	gapEvent.ID = gapID

	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outbox: begin age trim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM payloads WHERE event_seq IN (SELECT seq FROM events WHERE seq <= ? AND ts < ? AND kind != 'gap')`, boundary, cutoff); err != nil {
		return fmt.Errorf("outbox: delete old payloads: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE seq <= ? AND ts < ? AND kind != 'gap'`, boundary, cutoff); err != nil {
		return fmt.Errorf("outbox: delete old events: %w", err)
	}
	if err := deleteFoldGaps(ctx, tx, fold); err != nil {
		return err
	}
	gapPrepared, err := prepareEvent(gapEvent)
	if err != nil {
		return fmt.Errorf("outbox: encode age gap: %w", err)
	}
	if _, err := o.insertPrepared(ctx, tx, gapPrepared, &boundary); err != nil {
		return fmt.Errorf("outbox: record age gap: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("outbox: commit age trim: %w", err)
	}

	var removed int64
	for _, row := range dropped {
		removed += row.sizeBytes
	}
	removed += fold.sizeBytes
	o.storedBytes += gapPrepared.sizeBytes - removed
	o.signal()
	return nil
}

func deleteFoldGaps(ctx context.Context, tx *sql.Tx, fold *gapFold) error {
	for _, seq := range fold.seqs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM payloads WHERE event_seq = ?`, seq); err != nil {
			return fmt.Errorf("outbox: delete folded gap payload: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE seq = ?`, seq); err != nil {
			return fmt.Errorf("outbox: delete folded gap: %w", err)
		}
	}
	return nil
}

func trimExcludedIDs(dropped []droppedRow, fold *gapFold) map[string]struct{} {
	excluded := make(map[string]struct{}, len(dropped)+len(fold.ids))
	for _, row := range dropped {
		if row.id != "" {
			excluded[row.id] = struct{}{}
		}
	}
	for _, id := range fold.ids {
		if id != "" {
			excluded[id] = struct{}{}
		}
	}
	return excluded
}

func trimExcludedSeqs(dropped []droppedRow, fold *gapFold) map[int64]struct{} {
	excluded := make(map[int64]struct{}, len(dropped)+len(fold.seqs))
	for _, row := range dropped {
		excluded[row.seq] = struct{}{}
	}
	for _, seq := range fold.seqs {
		excluded[seq] = struct{}{}
	}
	return excluded
}

func (o *Outbox) neighborIDBefore(ctx context.Context, boundary int64, excluded map[int64]struct{}) (string, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT seq, id FROM events WHERE seq < ? ORDER BY seq DESC`, boundary)
	if err != nil {
		return "", fmt.Errorf("outbox: find previous event: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var seq int64
		var id string
		if err := rows.Scan(&seq, &id); err != nil {
			return "", fmt.Errorf("outbox: scan previous event: %w", err)
		}
		if _, skip := excluded[seq]; !skip {
			return id, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("outbox: read previous event: %w", err)
	}
	return "", nil
}

func (o *Outbox) neighborIDAfter(ctx context.Context, boundary int64, excluded map[int64]struct{}) (string, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT seq, id FROM events WHERE seq > ? ORDER BY seq ASC`, boundary)
	if err != nil {
		return "", fmt.Errorf("outbox: find next event: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var seq int64
		var id string
		if err := rows.Scan(&seq, &id); err != nil {
			return "", fmt.Errorf("outbox: scan next event: %w", err)
		}
		if _, skip := excluded[seq]; !skip {
			return id, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("outbox: read next event: %w", err)
	}
	return "", nil
}

// gapIDForBoundary chooses an ID strictly between the surviving rows around
// boundary when one exists. If the interval is full (or a neighbour ID is
// invalid), it returns a fresh ID instead: sequence order is authoritative,
// and an ID that sorts out of order is accepted. The out-of-order case is
// logged at most once every 10 seconds.
func (o *Outbox) gapIDForBoundary(ctx context.Context, boundary int64, excludedIDs map[string]struct{}, excludedSeqs map[int64]struct{}) (string, error) {
	prevID, err := o.neighborIDBefore(ctx, boundary, excludedSeqs)
	if err != nil {
		return "", err
	}
	nextID, err := o.neighborIDAfter(ctx, boundary, excludedSeqs)
	if err != nil {
		return "", err
	}
	id, err := event.NewIDBetween(prevID, nextID, excludedIDs)
	if err == nil {
		return id, nil
	}
	o.logGapIDOrder(prevID, nextID, err)
	return event.NewID(), nil
}

func (o *Outbox) logGapIDOrder(prevID, nextID string, cause error) {
	now := o.now()
	if now.Sub(o.lastGapIDLog) < failureLogInterval {
		return
	}
	o.lastGapIDLog = now
	o.logf("gap id out of order between %q and %q: %v; delivery order is authoritative", prevID, nextID, cause)
}

func (o *Outbox) gapSizes(ctx context.Context) ([]gapSize, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT seq, size_bytes FROM events WHERE kind = 'gap' ORDER BY seq ASC`)
	if err != nil {
		return nil, fmt.Errorf("outbox: list gap sizes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []gapSize
	for rows.Next() {
		var g gapSize
		if err := rows.Scan(&g.seq, &g.size); err != nil {
			return nil, fmt.Errorf("outbox: scan gap size: %w", err)
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: read gap sizes: %w", err)
	}
	return out, nil
}

// foldGaps reads the gap rows matching where and merges their counts and
// ranges. The trim's own reason goes into sameCount; every other reason,
// including reasons already folded into those gaps, goes into other.
func (o *Outbox) foldGaps(ctx context.Context, reason, where string, args ...any) (*gapFold, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT `+gapColumns+` FROM events e LEFT JOIN payloads p ON p.event_seq = e.seq WHERE e.kind = 'gap' AND `+where+` ORDER BY e.seq ASC`, args...) // #nosec G202 -- where is an internal predicate, not user input
	if err != nil {
		return nil, fmt.Errorf("outbox: list gaps: %w", err)
	}
	defer func() { _ = rows.Close() }()

	fold := &gapFold{other: make(map[string]int)}
	for rows.Next() {
		seq, ev, sizeBytes, err := scanEvent(rows)
		if err != nil {
			o.logBadRow(seq, err)
			continue
		}
		fold.add(seq, ev, sizeBytes, reason)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: read gaps: %w", err)
	}
	return fold, nil
}

// add merges one gap row into the fold. Losses carrying the trim's own reason
// go into sameCount; every other reason, including reasons already folded into
// the gap, goes into other.
func (f *gapFold) add(seq int64, ev event.Event, sizeBytes int64, reason string) {
	gapReason, _ := ev.Data["reason"].(string)
	if gapReason == "" {
		gapReason = "unknown"
	}
	count := intFromData(ev.Data["dropped"])
	if gapReason == reason {
		f.sameCount += count
	} else {
		f.other[gapReason] += count
	}
	if folded, ok := ev.Data["reasons"].(map[string]any); ok {
		for key, value := range folded {
			n := intFromData(value)
			if key == reason {
				f.sameCount += n
			} else {
				f.other[key] += n
			}
		}
	}
	from := dataTimestamp(ev.Data, "from", ev.TS.Time)
	to := dataTimestamp(ev.Data, "to", ev.TS.Time)
	if !f.first {
		f.first = true
		f.session = ev.Session
		f.machine = ev.Machine
		f.harness = ev.Harness
		f.source = ev.Source
		f.from = from
		f.to = to
	} else {
		if from.Before(f.from) {
			f.from = from
		}
		if to.After(f.to) {
			f.to = to
		}
	}
	f.seqs = append(f.seqs, seq)
	f.ids = append(f.ids, ev.ID)
	f.sizeBytes += sizeBytes
}

// foldAgeGapsBeyond merges age gaps that sit after the trim boundary into fold.
// A clock anomaly (a hook time far in the past) can place an age gap at a high
// sequence while lower sequences age out later, leaving the boundary below the
// gap. Without this fold, a second age gap would sit beside the new one until a
// future boundary reached it. In-flight rows are left alone.
func (o *Outbox) foldAgeGapsBeyond(ctx context.Context, boundary, inflightFrom int64, fold *gapFold) error {
	q := `SELECT ` + gapColumns + ` FROM events e LEFT JOIN payloads p ON p.event_seq = e.seq WHERE e.kind = 'gap' AND e.seq > ?`
	args := []any{boundary}
	if inflightFrom > 0 {
		q += ` AND e.seq < ?`
		args = append(args, inflightFrom)
	}
	q += ` ORDER BY e.seq ASC`
	rows, err := o.db.QueryContext(ctx, q, args...) // #nosec G202 -- q is built from internal predicates, not user input
	if err != nil {
		return fmt.Errorf("outbox: list later gaps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		seq, ev, sizeBytes, err := scanEvent(rows)
		if err != nil {
			o.logBadRow(seq, err)
			continue
		}
		if reason, _ := ev.Data["reason"].(string); reason != "age" {
			continue
		}
		fold.add(seq, ev, sizeBytes, "age")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("outbox: read later gaps: %w", err)
	}
	return nil
}

func intFromData(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}

func dataTimestamp(data map[string]any, key string, fallback time.Time) time.Time {
	switch v := data[key].(type) {
	case event.Timestamp:
		return v.Time
	case time.Time:
		return v
	case string:
		parsed, err := time.Parse(tsLayout, v)
		if err != nil {
			return fallback
		}
		return parsed
	default:
		return fallback
	}
}

// fallback keeps a gap event valid when the event it describes had an empty
// machine, harness, or source (for example a manually corrupted row).
func fallback(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func buildTrimGap(reason string, dropped []droppedRow, fold *gapFold, now time.Time) event.Event {
	count := len(dropped) + fold.sameCount
	var from, to time.Time
	var session, machine, harness, source string
	if len(dropped) > 0 {
		from = dropped[0].ts
		to = dropped[len(dropped)-1].ts
		session = dropped[0].session
		machine = dropped[0].machine
		harness = dropped[0].harness
		source = dropped[0].source
	} else {
		from = fold.from
		to = fold.to
		session = fold.session
		machine = fold.machine
		harness = fold.harness
		source = fold.source
	}
	if !fold.from.IsZero() && fold.from.Before(from) {
		from = fold.from
	}
	if fold.to.After(to) {
		to = fold.to
	}
	data := map[string]any{
		"dropped": count,
		"from":    event.NewTimestamp(from),
		"to":      event.NewTimestamp(to),
		"reason":  reason,
	}
	if len(fold.other) > 0 {
		reasons := make(map[string]any, len(fold.other))
		for key, n := range fold.other {
			reasons[key] = n
		}
		data["reasons"] = reasons
	}
	return event.Event{
		V:       event.Version,
		ID:      "", // set by the caller after choosing an ID between neighbours
		TS:      event.NewTimestamp(now),
		Machine: fallback(machine),
		Session: session,
		Harness: fallback(harness),
		Kind:    event.KindGap,
		Source:  fallback(source),
		Data:    data,
	}
}

// fileSize is the database page count times page size plus the WAL.
func (o *Outbox) fileSize(ctx context.Context) (int64, error) {
	var pageCount, pageSize int64
	if err := o.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return 0, fmt.Errorf("outbox: page count: %w", err)
	}
	if err := o.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("outbox: page size: %w", err)
	}
	total := pageCount * pageSize
	if fi, err := os.Stat(o.path + "-wal"); err == nil {
		total += fi.Size()
	}
	return total, nil
}

// usedFileSize is the database pages that are actually in use plus the WAL.
// Free pages in the file are excluded, as the review requires.
func (o *Outbox) usedFileSize(ctx context.Context) (int64, error) {
	var pageCount, freePages, pageSize int64
	if err := o.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return 0, fmt.Errorf("outbox: page count: %w", err)
	}
	if err := o.db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freePages); err != nil {
		return 0, fmt.Errorf("outbox: freelist count: %w", err)
	}
	if err := o.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("outbox: page size: %w", err)
	}
	used := (pageCount - freePages) * pageSize
	if fi, err := os.Stat(o.path + "-wal"); err == nil {
		used += fi.Size()
	}
	return used, nil
}

// enforceFileSizeLocked runs on the timer. It trims to the usual 90% target if
// the used size is over the cap, checkpoints (journal_size_limit keeps the WAL
// small), and frees free pages in bounded incremental-vacuum steps. It never
// runs a full VACUUM while the service is running.
func (o *Outbox) enforceFileSizeLocked(ctx context.Context) error {
	used, err := o.usedFileSize(ctx)
	if err != nil {
		return err
	}
	if used > o.maxBytes {
		target := o.maxBytes * sizeTrimPercent / 100
		if err := o.trimSizeLocked(ctx, target); err != nil {
			return err
		}
	}
	if err := o.checkpoint(ctx); err != nil {
		return err
	}
	if err := o.incrementalVacuum(ctx); err != nil {
		return err
	}
	size, err := o.fileSize(ctx)
	if err != nil {
		return err
	}
	if size > o.maxBytes*3/2 {
		o.logf("file size %d is still above 1.5x the cap %d", size, o.maxBytes)
	}
	return nil
}

// incrementalVacuum frees free pages in small steps so the file shrinks
// without holding the store lock for a full VACUUM. It is capped per tick.
func (o *Outbox) incrementalVacuum(ctx context.Context) error {
	var pageSize int64
	if err := o.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return fmt.Errorf("outbox: page size: %w", err)
	}
	if pageSize <= 0 {
		pageSize = 4096
	}
	const pagesPerStep = 1024
	maxSteps := int64(64<<20) / (pageSize * pagesPerStep)
	if maxSteps < 1 {
		maxSteps = 1
	}
	for i := int64(0); i < maxSteps; i++ {
		size, err := o.fileSize(ctx)
		if err != nil {
			return err
		}
		if size <= o.maxBytes*3/2 {
			return nil
		}
		var freePages int64
		if err := o.db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freePages); err != nil {
			return fmt.Errorf("outbox: freelist count: %w", err)
		}
		if freePages <= 0 {
			return nil
		}
		n := int64(pagesPerStep)
		if n > freePages {
			n = freePages
		}
		if _, err := o.db.ExecContext(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", n)); err != nil {
			return fmt.Errorf("outbox: incremental vacuum: %w", err)
		}
	}
	return nil
}

func (o *Outbox) checkpoint(ctx context.Context) error {
	var busy, logFrames, checkpointed int
	if err := o.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("outbox: checkpoint: %w", err)
	}
	return nil
}

const selectEventColumns = `SELECT e.seq, e.id, e.ts, e.machine, e.session, e.parent_session, e.harness, e.kind, e.source, e.target, e.span, e.data, e.compressed, p.data, e.size_bytes`

const selectEventFrom = ` FROM events e LEFT JOIN payloads p ON p.event_seq = e.seq `

const gapColumns = `e.seq, e.id, e.ts, e.machine, e.session, e.parent_session, e.harness, e.kind, e.source, e.target, e.span, e.data, e.compressed, p.data, e.size_bytes`

// Recent returns the last n events in delivery order, oldest first. Rows that
// cannot be decoded are skipped and logged once.
func (o *Outbox) Recent(n int) ([]event.Event, error) {
	if n <= 0 {
		return nil, nil
	}
	rows, err := o.db.QueryContext(context.Background(), selectEventColumns+selectEventFrom+`ORDER BY e.seq DESC LIMIT ?`, n)
	if err != nil {
		return nil, fmt.Errorf("outbox: read recent events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	events := make([]event.Event, 0, n)
	for rows.Next() {
		seq, ev, _, err := scanEvent(rows)
		if err != nil {
			o.logBadRow(seq, err)
			continue
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: read recent events: %w", err)
	}
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events, nil
}

// Next returns up to limit events after the given sequence, in delivery order.
// A row that cannot be decoded is returned with Err set so the forwarder can
// replace it with a gap.
func (o *Outbox) Next(after int64, limit int) ([]Record, error) {
	if limit <= 0 {
		limit = DefaultForwardBatch
	}
	rows, err := o.db.QueryContext(context.Background(), selectEventColumns+selectEventFrom+`WHERE e.seq > ? ORDER BY e.seq ASC LIMIT ?`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: read next events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	records := make([]Record, 0, limit)
	for rows.Next() {
		seq, ev, _, err := scanEvent(rows)
		if err != nil {
			o.logBadRow(seq, err)
		}
		records = append(records, Record{Seq: seq, Event: ev, Err: err})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: read next events: %w", err)
	}
	return records, nil
}

// wireRecord is one event and its encoded JSON, ready to be placed in a hub
// request body.
type wireRecord struct {
	Record
	Encoded []byte
}

// NextBatch is Next for the forwarder: it stops reading and expanding once the
// encoded request body would exceed maxBody (always returning at least one
// event), so a large payload does not make the forwarder expand the whole
// batch. Each event is encoded once here; the forwarder reuses those bytes for
// the request body. Event.Data is cleared after encoding because the forwarder
// only needs the metadata.
func (o *Outbox) NextBatch(after int64, limit int, maxBody int64) ([]wireRecord, error) {
	if limit <= 0 {
		limit = DefaultForwardBatch
	}
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	rows, err := o.db.QueryContext(context.Background(), selectEventColumns+selectEventFrom+`WHERE e.seq > ? ORDER BY e.seq ASC LIMIT ?`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: read next events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]wireRecord, 0, limit)
	size := int64(len(`{"events":[]}`))
	for rows.Next() {
		seq, ev, _, err := scanEvent(rows)
		if err != nil {
			o.logBadRow(seq, err)
			out = append(out, wireRecord{Record: Record{Seq: seq, Event: ev, Err: err}})
			break
		}
		encoded, err := marshalNoEscape(ev)
		if err != nil {
			out = append(out, wireRecord{Record: Record{Seq: seq, Event: ev, Err: err}})
			break
		}
		add := int64(len(encoded))
		if len(out) > 0 {
			add++ // comma
		}
		if len(out) > 0 && size+add > maxBody {
			break
		}
		size += add
		ev.Data = nil
		out = append(out, wireRecord{Record: Record{Seq: seq, Event: ev}, Encoded: encoded})
		if len(out) == 1 && size > maxBody {
			break // minimum one event
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: read next events: %w", err)
	}
	return out, nil
}

// Ack deletes every event through the given sequence, and its payloads.
func (o *Outbox) Ack(through int64) error {
	o.storeMu.Lock()
	defer o.storeMu.Unlock()

	tx, err := o.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("outbox: begin ack: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var deleted int64
	if err := tx.QueryRowContext(context.Background(), `SELECT COALESCE(SUM(size_bytes), 0) FROM events WHERE seq <= ?`, through).Scan(&deleted); err != nil {
		return fmt.Errorf("outbox: size of acked events: %w", err)
	}
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM payloads WHERE event_seq <= ?`, through); err != nil {
		return fmt.Errorf("outbox: delete acked payloads: %w", err)
	}
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM events WHERE seq <= ?`, through); err != nil {
		return fmt.Errorf("outbox: delete acked events: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("outbox: commit ack: %w", err)
	}
	o.storedBytes -= deleted
	return nil
}

// Reject replaces one stored event with a gap, keeping the event's sequence so
// delivery order is unchanged. A gap row is simply deleted.
func (o *Outbox) Reject(ctx context.Context, seq int64, ev event.Event, reason string) error {
	o.storeMu.Lock()
	defer o.storeMu.Unlock()

	var oldSize int64
	var oldID string
	err := o.db.QueryRowContext(ctx, `SELECT id, size_bytes FROM events WHERE seq = ?`, seq).Scan(&oldID, &oldSize)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("outbox: read rejected event: %w", err)
	}
	if ev.ID != oldID {
		// The row at seq is no longer the event the caller read: a trim may have
		// replaced it with a gap at the same sequence. Leave it alone so the
		// replacement keeps its own reason and count.
		return nil
	}

	var gapID string
	if ev.Kind != event.KindGap {
		excludedIDs := map[string]struct{}{oldID: {}}
		if ev.ID != "" {
			excludedIDs[ev.ID] = struct{}{}
		}
		excludedSeqs := map[int64]struct{}{seq: {}}
		gapID, err = o.gapIDForBoundary(ctx, seq, excludedIDs, excludedSeqs)
		if err != nil {
			return err
		}
	}

	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outbox: begin reject: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM payloads WHERE event_seq = ?`, seq); err != nil {
		return fmt.Errorf("outbox: delete rejected payload: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE seq = ?`, seq); err != nil {
		return fmt.Errorf("outbox: delete rejected event: %w", err)
	}

	var added int64
	if ev.Kind != event.KindGap {
		ts := ev.TS
		if ts.IsZero() {
			ts = event.NewTimestamp(o.now())
		}
		gap := event.Event{
			V:       event.Version,
			ID:      gapID,
			TS:      event.NewTimestamp(o.now()),
			Machine: fallback(ev.Machine),
			Session: ev.Session,
			Harness: fallback(ev.Harness),
			Kind:    event.KindGap,
			Source:  fallback(ev.Source),
			Data: map[string]any{
				"dropped": 1,
				"from":    ts,
				"to":      ts,
				"reason":  reason,
			},
		}
		p, err := prepareEvent(gap)
		if err != nil {
			return fmt.Errorf("outbox: encode rejected gap: %w", err)
		}
		if _, err := o.insertPrepared(ctx, tx, p, &seq); err != nil {
			return fmt.Errorf("outbox: record rejected gap: %w", err)
		}
		added = p.sizeBytes
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("outbox: commit reject: %w", err)
	}
	o.storedBytes += added - oldSize
	o.signal()
	return nil
}

// Count returns the number of stored events.
func (o *Outbox) Count() (int64, error) {
	var n int64
	if err := o.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM events`).Scan(&n); err != nil {
		return 0, fmt.Errorf("outbox: count events: %w", err)
	}
	return n, nil
}

type scanner interface {
	Scan(dest ...any) error
}

// scanEvent reads one event row. It is tolerant of NULL or malformed columns
// and returns a partially filled event with an error, so callers can skip or
// reject the row instead of failing the whole query.
func scanEvent(row scanner) (int64, event.Event, int64, error) {
	var (
		seq        int64
		id         sql.NullString
		ts         sql.NullString
		machine    sql.NullString
		session    sql.NullString
		parent     sql.NullString
		harness    sql.NullString
		kind       sql.NullString
		source     sql.NullString
		target     sql.NullString
		span       sql.NullString
		inline     []byte
		compressed sql.NullInt64
		payload    []byte
		sizeBytes  sql.NullInt64
	)
	if err := row.Scan(&seq, &id, &ts, &machine, &session, &parent, &harness, &kind, &source, &target, &span, &inline, &compressed, &payload, &sizeBytes); err != nil {
		return seq, event.Event{}, 0, fmt.Errorf("outbox: scan event: %w", err)
	}

	ev := event.Event{V: event.Version}
	if id.Valid {
		ev.ID = id.String
	}
	if ts.Valid {
		parsed, err := time.Parse(tsLayout, ts.String)
		if err != nil {
			return seq, ev, sizeBytes.Int64, fmt.Errorf("outbox: parse timestamp for event %s: %w", id.String, err)
		}
		ev.TS = event.NewTimestamp(parsed)
	} else {
		return seq, ev, sizeBytes.Int64, fmt.Errorf("outbox: event %d has no timestamp", seq)
	}
	ev.Machine = machine.String
	ev.Session = session.String
	if parent.Valid {
		p := parent.String
		ev.ParentSession = &p
	}
	ev.Harness = harness.String
	ev.Kind = event.Kind(kind.String)
	ev.Source = source.String
	ev.Target = target.String
	if span.Valid {
		var sp event.Span
		if err := json.Unmarshal([]byte(span.String), &sp); err != nil {
			return seq, ev, sizeBytes.Int64, fmt.Errorf("outbox: decode span for event %s: %w", id.String, err)
		}
		ev.Span = &sp
	}

	var err error
	dataJSON := inline
	if compressed.Valid && compressed.Int64 != 0 {
		dataJSON, err = gzipDecompress(payload)
		if err != nil {
			return seq, ev, sizeBytes.Int64, fmt.Errorf("outbox: decode payload for event %s: %w", id.String, err)
		}
	}
	if dataJSON == nil {
		return seq, ev, sizeBytes.Int64, fmt.Errorf("outbox: event %s has no data", id.String)
	}
	var data map[string]any
	if err := json.Unmarshal(dataJSON, &data); err != nil {
		return seq, ev, sizeBytes.Int64, fmt.Errorf("outbox: decode data for event %s: %w", id.String, err)
	}
	if data == nil {
		return seq, ev, sizeBytes.Int64, fmt.Errorf("outbox: event %s has no data object", id.String)
	}
	ev.Data = data
	if err := ev.Validate(); err != nil {
		return seq, ev, sizeBytes.Int64, fmt.Errorf("outbox: invalid event %s: %w", id.String, err)
	}
	return seq, ev, sizeBytes.Int64, nil
}

func (o *Outbox) logBadRow(seq int64, err error) {
	o.badRowsMu.Lock()
	defer o.badRowsMu.Unlock()
	if _, ok := o.loggedBadRows[seq]; ok {
		return
	}
	o.loggedBadRows[seq] = struct{}{}
	o.logf("skipping unreadable event %d: %v", seq, err)
}

func (o *Outbox) setInflight(from, to int64) {
	o.inflightMu.Lock()
	o.inflightFrom = from
	o.inflightTo = to
	o.inflightMu.Unlock()
}

func (o *Outbox) clearInflight() {
	o.setInflight(0, 0)
}

func (o *Outbox) inflightRange() (int64, int64) {
	o.inflightMu.Lock()
	defer o.inflightMu.Unlock()
	return o.inflightFrom, o.inflightTo
}

func (o *Outbox) signal() {
	select {
	case o.notify <- struct{}{}:
	default:
	}
}

func (o *Outbox) logf(format string, args ...any) {
	if o.log == nil {
		return
	}
	_, _ = fmt.Fprintf(o.log, "outbox: "+format+"\n", args...)
}
