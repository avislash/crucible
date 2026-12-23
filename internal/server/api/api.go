package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/hubkey"
	"github.com/avislash/crucible/internal/server/store"
)

const (
	// DefaultMaxBodyBytes is the largest request body accepted. A body over it
	// is refused with 413; the client then sends a single oversized event
	// alone, which is the one case the forwarder lets through above its own
	// 8 MiB cap.
	DefaultMaxBodyBytes int64 = 8 << 20
	// DefaultMaxStreams is the most WebSocket streams served at once. A request
	// over it is refused with HTTP 503 before the connection is upgraded.
	DefaultMaxStreams = 64
	// DefaultPurgeRetention is how long model-call payloads and events are
	// kept. It matches architecture.md section 3.3 ("about 30 days").
	DefaultPurgeRetention = 30 * 24 * time.Hour
	// DefaultPurgeInterval is how often the API runs the payload purge.
	DefaultPurgeInterval = time.Hour
	// healthTimeout bounds the database check behind GET /healthz.
	healthTimeout = 2 * time.Second
)

// Server timeouts. They are applied by NewHTTPServer so the CLI and tests share
// the same settings.
const (
	ReadHeaderTimeout = 10 * time.Second
	ReadTimeout       = 30 * time.Second
	WriteTimeout      = 30 * time.Second
	IdleTimeout       = 120 * time.Second
)

// Store is the part of the hub store the HTTP API needs. Postgres implements
// it; tests use an in-memory fake.
type Store interface {
	// InsertEvents stores the batch durably and atomically and returns only
	// the rows that were actually inserted, in seq order. An event ID that is
	// already stored is ignored and not returned. It returns nil error only
	// after the transaction commits. Every inserted row records the paired
	// machine that sent it; a zero pairedMachineID stores SQL NULL.
	InsertEvents(ctx context.Context, batch []event.Event, pairedMachineID int64) ([]store.StoredEvent, error)
	// ReplayEvents returns stored events with seq greater than after, oldest
	// first, at most limit rows, optionally filtered by session and machine.
	ReplayEvents(ctx context.Context, after int64, session, machine string, limit int) ([]store.StoredEvent, error)
	// Ping reports whether the database answers.
	Ping(ctx context.Context) error
	// PurgePayloads deletes model calls older than cutoff and then every payload
	// block no remaining call references, returning the counts removed.
	PurgePayloads(ctx context.Context, cutoff time.Time) (calls, blocks int64, err error)
	// PurgeEvents deletes events whose received_at is before cutoff, in
	// batches, returning how many rows were removed.
	PurgeEvents(ctx context.Context, cutoff time.Time) (int64, error)

	// CreatePairRequest stores a pending pairing request, cleaning up expired
	// ones first. It returns store.ErrTooManyPending at the pending limit.
	CreatePairRequest(ctx context.Context, req store.NewPairRequest) error
	// PollPairRequest reports a request's status. When the request is approved
	// and uncollected it creates the paired machine, stores only the token
	// hash, marks the request collected, and returns the token exactly once.
	PollPairRequest(ctx context.Context, id string, secretHash []byte, now time.Time) (store.PollResult, error)
	// MachineByTokenHash returns the machine whose token hash matches.
	MachineByTokenHash(ctx context.Context, tokenHash []byte) (store.Machine, error)
	// TouchMachine records a machine's last-seen time, at most once a minute.
	TouchMachine(ctx context.Context, id int64, now time.Time) error

	// UserByUsername returns the hub account with the given name, or
	// store.ErrUserNotFound.
	UserByUsername(ctx context.Context, username string) (store.User, error)
	// CreateSession stores a session row; only the token hash is stored.
	CreateSession(ctx context.Context, tokenHash []byte, userID int64, createdAt, expiresAt time.Time) error
	// SessionUser returns the user owning an unexpired session, or
	// store.ErrSessionNotFound.
	SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (store.User, error)
	// DeleteSession removes one session by token hash.
	DeleteSession(ctx context.Context, tokenHash []byte) error
	// PurgeExpiredSessions removes sessions expired at or before now.
	PurgeExpiredSessions(ctx context.Context, now time.Time) (int64, error)

	// ListPendingPairRequests returns requests waiting for approval, oldest
	// first.
	ListPendingPairRequests(ctx context.Context, now time.Time) ([]store.PairRequest, error)
	// ApprovePairRequest approves a pending request, applying the same name
	// checks as the hub CLI.
	ApprovePairRequest(ctx context.Context, code, approvedName string, now time.Time) (store.PairRequest, error)
	// DenyPairRequest denies a pending request.
	DenyPairRequest(ctx context.Context, code string, now time.Time) (store.PairRequest, error)
	// ListMachines returns every paired machine, ordered by name.
	ListMachines(ctx context.Context) ([]store.Machine, error)
	// RevokeMachine revokes the named machine's token.
	RevokeMachine(ctx context.Context, name string, now time.Time) error
}

// machineLookupStore is the optional store capability for looking a machine up
// by name directly. Postgres implements it by querying the live machine row
// first (WHERE name = $1 AND revoked_at IS NULL) and falling back to a revoked
// row. Stores without it fall back to scanning ListMachines with the same
// preference, so a revoked row never wins over a live machine of the same name.
type machineLookupStore interface {
	MachineByName(ctx context.Context, name string) (store.Machine, error)
}

// machineByName returns the live machine with the given name. When no live
// machine has the name, it returns a revoked machine row with that name (so
// callers keep answering "revoked"/"not allowed"); ErrMachineNotFound means no
// machine has the name.
func (s *Server) machineByName(ctx context.Context, name string) (store.Machine, error) {
	if lookup, ok := s.store.(machineLookupStore); ok {
		return lookup.MachineByName(ctx, name)
	}
	machines, err := s.store.ListMachines(ctx)
	if err != nil {
		return store.Machine{}, err
	}
	var live, revoked *store.Machine
	for i := range machines {
		if machines[i].Name != name {
			continue
		}
		if machines[i].RevokedAt == nil {
			if live == nil || machines[i].ID > live.ID {
				live = &machines[i]
			}
			continue
		}
		if revoked == nil || machines[i].ID > revoked.ID {
			revoked = &machines[i]
		}
	}
	if live != nil {
		return *live, nil
	}
	if revoked != nil {
		return *revoked, nil
	}
	return store.Machine{}, store.ErrMachineNotFound
}

// Config configures a Server. Zero values use the defaults.
type Config struct {
	// Store is the event store. Required.
	Store Store
	// Key is the hub encryption key used to redact/pseudonymize events before
	// storage. Nil means no usable key: event ingest and replay answer 503 and
	// the store never receives an unencrypted event.
	Key *hubkey.PayloadKey
	// Log receives failure lines. Nil discards them.
	Log io.Writer
	// MaxBodyBytes is the request body cap. Zero means DefaultMaxBodyBytes.
	MaxBodyBytes int64
	// MaxStreams is the concurrent live-stream cap. Zero means
	// DefaultMaxStreams.
	MaxStreams int
	// PurgeRetention is how old a model call or event (by received_at) must be
	// before the hourly purge removes it. Zero means DefaultPurgeRetention.
	PurgeRetention time.Duration
	// PurgeInterval is how often the purge runs. Zero means DefaultPurgeInterval.
	PurgeInterval time.Duration
	// Now returns the current time. Nil means time.Now. Tests inject a clock
	// to check expiry and token-cache revocation without sleeping.
	Now func() time.Time
	// AllowedHosts lists extra Host header values the API accepts in addition
	// to localhost, 127.0.0.1 and [::1] (on any port). Any other Host is
	// refused with 421 before routing, which stops DNS rebinding from getting
	// past the stream's Origin check. The CLI's repeatable --allowed-host flag
	// fills this. Values may include a port; the port is ignored.
	AllowedHosts []string
}

// Server is the crucible-api HTTP handler.
type Server struct {
	store   Store
	key     *hubkey.PayloadKey
	log     io.Writer
	maxBody int64

	// allowedHosts holds the normalized extra Host values accepted besides
	// the loopback names. A Host not in it gets 421.
	allowedHosts map[string]struct{}

	// ingestMu serializes insert-then-publish so the broker sees batches in
	// seq order even when several requests commit at once. Publishing itself
	// never waits for a subscriber, so a slow stream cannot hold up ingest.
	ingestMu sync.Mutex
	broker   *broker

	streams    atomic.Int64
	maxStreams int64

	purgeRetention time.Duration
	purgeInterval  time.Duration

	now func() time.Time

	// attempts counts failed logins in memory. The hub runs one API process,
	// so a process-local count is the whole lockout state; a restart clears
	// it, which is acceptable for M4.
	attempts *loginAttempts
	// verifyPassword is store.VerifyPassword. Tests replace it to observe the
	// unknown-user path, which must still run a hash.
	verifyPassword func(password, encoded string) (bool, error)
	// verifySem bounds concurrent password verifications across the process.
	verifySem chan struct{}

	// relay holds the live terminal relay links. It stores no terminal output.
	relay *relayHub
	// clientStatusLimiter rate-limits accepted client status reports to one
	// per clientStatusMinInterval per machine token.
	clientStatusLimiter *clientStatusLimiter
}

// New returns the API handler.
func New(cfg Config) *Server {
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	maxStreams := int64(cfg.MaxStreams)
	if maxStreams <= 0 {
		maxStreams = DefaultMaxStreams
	}
	logOut := cfg.Log
	if logOut == nil {
		logOut = io.Discard
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	purgeRetention := cfg.PurgeRetention
	if purgeRetention <= 0 {
		purgeRetention = DefaultPurgeRetention
	}
	purgeInterval := cfg.PurgeInterval
	if purgeInterval <= 0 {
		purgeInterval = DefaultPurgeInterval
	}
	allowedHosts := make(map[string]struct{}, len(cfg.AllowedHosts))
	for _, host := range cfg.AllowedHosts {
		if normalized := normalizeHost(host); normalized != "" {
			allowedHosts[normalized] = struct{}{}
		}
	}
	// Precompute the dummy hash used by the unknown-user login path, so that
	// path is not slower than a wrong-password attempt on its first use.
	_ = unknownUserHash()
	s := &Server{
		store:          cfg.Store,
		key:            cfg.Key,
		log:            logOut,
		maxBody:        maxBody,
		allowedHosts:   allowedHosts,
		broker:         newBroker(),
		maxStreams:     maxStreams,
		purgeRetention: purgeRetention,
		purgeInterval:  purgeInterval,
		now:            now,
		attempts:       newLoginAttempts(),
		verifyPassword: store.VerifyPassword,
		verifySem:      make(chan struct{}, loginMaxConcurrentVerifications),
	}
	s.relay = newRelayHub(s)
	s.clientStatusLimiter = newClientStatusLimiter()
	return s
}

// ServeHTTP routes the endpoints. The contract is explicit about wrong paths
// (404) and wrong methods (405), so routing is done here rather than by
// pattern matching in a ServeMux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Check Host before routing. Without it, a page on a hostname rebound to
	// the hub's loopback address would send an Origin matching r.Host and pass
	// the stream's cross-origin rule.
	if !s.hostAllowed(r) {
		writeError(w, http.StatusMisdirectedRequest, "misdirected request")
		return
	}
	switch r.URL.Path {
	case "/v1/events":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		s.handleEvents(w, r)
	case "/v1/client/status":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		s.handleClientStatus(w, r)
	case "/v1/stream":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		s.handleStream(w, r)
	case "/v1/relay":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		s.handleRelay(w, r)
	case "/v1/terminals":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		s.handleTerminals(w, r)
	case "/healthz":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		s.handleHealth(w, r)
	case "/v1/pair":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		s.handlePairCreate(w, r)
	case "/v1/auth/login":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		s.handleLogin(w, r)
	case "/v1/auth/logout":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		s.handleLogout(w, r)
	case "/v1/auth/me":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		s.handleMe(w, r)
	case "/v1/admin/pair-requests":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		s.handleAdminPairRequests(w, r)
	case "/v1/admin/machines":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		s.handleAdminMachines(w, r)
	default:
		if strings.HasPrefix(r.URL.Path, "/v1/pair/") {
			if !allowMethod(w, r, http.MethodGet) {
				return
			}
			id := strings.TrimPrefix(r.URL.Path, "/v1/pair/")
			if id == "" || strings.Contains(id, "/") {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			s.handlePairPoll(w, r, id)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/admin/pair-requests/") {
			code, action, ok := splitAdminPath(strings.TrimPrefix(r.URL.Path, "/v1/admin/pair-requests/"))
			if !ok || (action != "approve" && action != "deny") {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			if !allowMethod(w, r, http.MethodPost) {
				return
			}
			if action == "approve" {
				s.handleAdminApprove(w, r, code)
			} else {
				s.handleAdminDeny(w, r, code)
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/terminal/") {
			if !allowMethod(w, r, http.MethodGet) {
				return
			}
			s.handleTerminal(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/admin/machines/") {
			rest := strings.TrimPrefix(r.URL.Path, "/v1/admin/machines/")
			if rest != "" && !strings.Contains(rest, "/") && r.Method == http.MethodDelete {
				s.handleAdminRemove(w, r, rest)
				return
			}
			name, action, ok := splitAdminPath(rest)
			if !ok || (action != "revoke" && action != "terminal") {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			if !allowMethod(w, r, http.MethodPost) {
				return
			}
			if action == "revoke" {
				s.handleAdminRevoke(w, r, name)
			} else {
				s.handleAdminTerminal(w, r, name)
			}
			return
		}
		writeError(w, http.StatusNotFound, "not found")
	}
}

// hostAllowed reports whether the request's Host is one the API serves. The
// loopback names are accepted on any port; every other Host must be listed in
// Config.AllowedHosts. A trailing dot and the brackets around an IPv6 literal
// are normalized away before the comparison.
func (s *Server) hostAllowed(r *http.Request) bool {
	host := normalizeHost(r.Host)
	if host == "" {
		return false
	}
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	_, ok := s.allowedHosts[host]
	return ok
}

// normalizeHost reduces a Host header to a lower-case bare host name. It drops
// the port, the brackets around an IPv6 literal and a trailing dot.
func normalizeHost(hostport string) string {
	host := strings.TrimSpace(hostport)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	return strings.ToLower(host)
}

// allowMethod answers 405 with an Allow header unless the request uses method.
func allowMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

// splitAdminPath splits "<name>/<action>" from an admin sub-path. It rejects a
// missing part, an empty name and any extra segment.
func splitAdminPath(rest string) (name, action string, ok bool) {
	name, action, found := strings.Cut(rest, "/")
	if !found || name == "" || action == "" || strings.Contains(action, "/") {
		return "", "", false
	}
	return name, action, true
}

// eventsRequest is the client's batch body: {"events":[<event>, ...]}.
type eventsRequest struct {
	Events []event.Event `json:"events"`
}

// ackResponse names the last event in the batch. The client deletes every
// stored event through that ID.
type ackResponse struct {
	Acked string `json:"acked"`
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	auth, err := s.authenticateEvents(r)
	if err != nil {
		if errors.Is(err, errAuthUnavailable) {
			// A database problem is not a bad token: say so and let the client
			// back off and retry with its events intact.
			s.logf("auth failed: database unavailable")
			writeError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		// The client keeps its events and retries with backoff, which is right
		// for both revocation and a misconfigured token.
		s.logf("auth failed")
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	// No key means no plain text: refuse the batch with a fixed 503 so the
	// client keeps it and retries instead of losing events.
	if s.key == nil {
		s.logf("event ingest refused: encryption key unavailable")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	// Read one byte past the cap so an oversized body is detected without
	// buffering it all.
	body, err := io.ReadAll(io.LimitReader(r.Body, s.maxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if int64(len(body)) > s.maxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}

	var batch eventsRequest
	if err := json.Unmarshal(body, &batch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if len(batch.Events) == 0 {
		writeError(w, http.StatusBadRequest, "empty batch")
		return
	}
	mismatches := 0
	for i := range batch.Events {
		ev := &batch.Events[i]
		if err := ev.Validate(); err != nil {
			// The validation detail can quote event fields, so it is not logged
			// or returned.
			writeError(w, http.StatusUnprocessableEntity, "invalid event")
			return
		}
		// A work machine's own token is the trusted identity: an event naming
		// a different machine is counted and then attributed to the
		// authenticated machine, so a token cannot write another machine's
		// name into the feed. An internal machine (the gateway) relays events
		// it already attributed to the authenticated caller of the gateway,
		// so its events keep their own machine field. Event content is never
		// logged.
		if !auth.Internal {
			if ev.Machine != auth.Machine {
				mismatches++
			}
			ev.Machine = auth.Machine
		}
	}

	// Defence in depth before anything is stored or broadcast: redact secrets
	// again and pseudonymize every string value and map key in Data and the
	// Target. The same modified event is inserted, replayed and broadcast, so a
	// live frame and a replayed frame carry byte-identical event JSON.
	for i := range batch.Events {
		hubkey.SanitizeEvent(&batch.Events[i], s.key)
	}

	// The ack is written only after the store commits the whole batch. A store
	// failure means nothing was stored; the client retries and deletes nothing.
	//
	// Insert and publish are serialized so the broker publishes in seq order:
	// concurrent transactions can otherwise commit out of seq order, and a
	// client that resumes from its last seq would miss a late lower seq.
	// Publishing never blocks on a subscriber, so a slow stream cannot hold
	// this lock.
	s.ingestMu.Lock()
	stored, err := s.store.InsertEvents(r.Context(), batch.Events, auth.ID)
	if err == nil {
		s.broker.publish(stored)
	}
	s.ingestMu.Unlock()
	if err != nil {
		s.logf("store insert failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	// last_seen is auxiliary: a failure there does not fail the batch.
	if err := s.store.TouchMachine(r.Context(), auth.ID, s.now()); err != nil {
		s.logf("update last seen failed: %v", err)
	}
	if mismatches > 0 {
		s.logf("ingest: %d event(s) had a machine field differing from the paired machine", mismatches)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(ackResponse{Acked: batch.Events[len(batch.Events)-1].ID})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.logf("health check failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}

// writeError writes one short fixed string. Request content is never echoed
// because it can hold private data.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message)
}

func (s *Server) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.log, "api: "+format+"\n", args...)
}

// NewHTTPServer returns an http.Server for the API with the standard timeouts
// and a logger that writes to errOut. errOut must not receive request content;
// net/http's error log carries only connection-level errors.
func NewHTTPServer(addr string, handler http.Handler, errOut io.Writer) *http.Server {
	if errOut == nil {
		errOut = io.Discard
	}
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: ReadHeaderTimeout,
		ReadTimeout:       ReadTimeout,
		WriteTimeout:      WriteTimeout,
		IdleTimeout:       IdleTimeout,
		ErrorLog:          log.New(errOut, "crucible server api: ", 0),
	}
}
