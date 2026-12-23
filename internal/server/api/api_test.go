package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/hubkey"
	"github.com/avislash/crucible/internal/server/store"
)

// testAPIKey is generated at run time; no key bytes live in the source.
var testAPIKey = func() *hubkey.PayloadKey {
	raw := make([]byte, hubkey.PayloadKeySize)
	if _, err := rand.Read(raw); err != nil {
		panic("generate test API key: " + err.Error())
	}
	key, err := hubkey.NewPayloadKey(raw)
	if err != nil {
		panic("NewPayloadKey: " + err.Error())
	}
	return key
}()

const testSession = "cs_0123456789abcdef"

// The fake store starts with one valid machine so tests that post events can
// authenticate. Events carry machine "laptop", matching that machine, so a
// normal batch has no machine mismatch. The token is generated at run time, not
// stored as a fixture.
var testMachineToken = newTestMachineToken()

const (
	testMachineName = "default-machine"
	testMachineHost = "laptop"
)

func newTestMachineToken() string {
	token, _, err := store.NewMachineToken()
	if err != nil {
		panic("generate test machine token: " + err.Error())
	}
	return token
}

// fakePairRequest is one pairing request held by fakeStore.
type fakePairRequest struct {
	req          store.NewPairRequest
	approvedAt   *time.Time
	deniedAt     *time.Time
	collectedAt  *time.Time
	approvedName *string
}

// fakeStore is an in-memory Store. It deduplicates by event ID like the real
// Postgres store, assigns seq numbers in first-store order, and records that
// order for the replay query.
type fakeStore struct {
	mu          sync.Mutex
	events      map[string]event.Event
	seqs        map[string]int64
	pairedIDs   map[string]int64
	order       []string
	nextSeq     int64
	insertCalls int
	insertErr   error
	replayErr   error
	pingErr     error

	purgeCalls        int64
	purgeBlocks       int64
	purgeErr          error
	purgeCutoffs      []time.Time
	purgeEventCalls   int64
	purgeEventErr     error
	purgeEventCutoffs []time.Time

	pairRequests  map[string]*fakePairRequest
	machines      []*store.Machine
	machineTokens map[string]*store.Machine
	nextMachineID int64
	pollToken     string
	touchCalls    []time.Time
	authErr       error

	users            map[string]*store.User
	sessions         map[string]fakeSession
	nextUserID       int64
	sessionPurgeHits int
}

// fakeSession is one session row in the fake store.
type fakeSession struct {
	userID    int64
	createdAt time.Time
	expiresAt time.Time
}

// Test login and session fixtures. They are generated at run time, never
// hard-coded tokens or real credentials.
const (
	testAdminUser     = "admin"
	testAdminPassword = "test-password-123" //nolint:gosec // test fixture, not a real credential.
)

var (
	// testSessionToken is a random token seeded as a valid session in every
	// fake store, so stream tests can authenticate without logging in each
	// time.
	testSessionToken = func() string {
		token, _, err := store.NewSessionToken()
		if err != nil {
			panic("generate test session token: " + err.Error())
		}
		return token
	}()
	// testAdminPasswordHash is computed once for all fake stores.
	testAdminPasswordHash = sync.OnceValue(func() string {
		hash, err := store.HashPassword(testAdminPassword)
		if err != nil {
			panic("hash test admin password: " + err.Error())
		}
		return hash
	})
)

func newFakeStore() *fakeStore {
	f := &fakeStore{
		events:        make(map[string]event.Event),
		seqs:          make(map[string]int64),
		pairedIDs:     make(map[string]int64),
		pairRequests:  make(map[string]*fakePairRequest),
		machineTokens: make(map[string]*store.Machine),
		users:         make(map[string]*store.User),
		sessions:      make(map[string]fakeSession),
	}
	f.pollToken = newTestMachineToken()
	f.addMachineLocked(testMachineName, testMachineHost, testMachineToken, false)

	now := time.Now()
	f.nextUserID++
	admin := &store.User{ID: f.nextUserID, Username: testAdminUser, PasswordHash: testAdminPasswordHash()}
	f.users[testAdminUser] = admin
	f.sessions[string(store.HashSessionToken(testSessionToken))] = fakeSession{
		userID:    admin.ID,
		createdAt: now,
		expiresAt: now.Add(24 * time.Hour),
	}
	return f
}

func (f *fakeStore) InsertEvents(_ context.Context, batch []event.Event, pairedMachineID int64) ([]store.StoredEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.insertCalls++
	if f.insertErr != nil {
		return nil, f.insertErr
	}
	var stored []store.StoredEvent
	for _, ev := range batch {
		if _, ok := f.events[ev.ID]; ok {
			continue
		}
		f.nextSeq++
		f.events[ev.ID] = ev
		f.seqs[ev.ID] = f.nextSeq
		f.pairedIDs[ev.ID] = pairedMachineID
		f.order = append(f.order, ev.ID)
		stored = append(stored, store.StoredEvent{Seq: f.nextSeq, Event: ev})
	}
	return stored, nil
}

func (f *fakeStore) ReplayEvents(_ context.Context, after int64, session, machine string, limit int) ([]store.StoredEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.replayErr != nil {
		return nil, f.replayErr
	}
	if limit <= 0 {
		return nil, nil
	}
	var stored []store.StoredEvent
	for _, id := range f.order {
		ev := f.events[id]
		seq := f.seqs[id]
		if seq <= after {
			continue
		}
		if session != "" && ev.Session != session {
			continue
		}
		if machine != "" && ev.Machine != machine {
			continue
		}
		stored = append(stored, store.StoredEvent{Seq: seq, Event: ev})
		if len(stored) == limit {
			break
		}
	}
	return stored, nil
}

func (f *fakeStore) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pingErr
}

func (f *fakeStore) PurgePayloads(_ context.Context, cutoff time.Time) (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.purgeCutoffs = append(f.purgeCutoffs, cutoff)
	if f.purgeErr != nil {
		return 0, 0, f.purgeErr
	}
	return f.purgeCalls, f.purgeBlocks, nil
}

func (f *fakeStore) PurgeEvents(_ context.Context, cutoff time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.purgeEventCutoffs = append(f.purgeEventCutoffs, cutoff)
	if f.purgeEventErr != nil {
		return 0, f.purgeEventErr
	}
	return f.purgeEventCalls, nil
}

func (f *fakeStore) setInsertErr(err error) {
	f.mu.Lock()
	f.insertErr = err
	f.mu.Unlock()
}

func (f *fakeStore) setPingErr(err error) {
	f.mu.Lock()
	f.pingErr = err
	f.mu.Unlock()
}

func (f *fakeStore) setReplayErr(err error) {
	f.mu.Lock()
	f.replayErr = err
	f.mu.Unlock()
}

func (f *fakeStore) setAuthErr(err error) {
	f.mu.Lock()
	f.authErr = err
	f.mu.Unlock()
}

func (f *fakeStore) seqOf(id string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seqs[id]
}

func (f *fakeStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

func (f *fakeStore) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.order...)
}

func (f *fakeStore) insertCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.insertCalls
}

func (f *fakeStore) pairedIDOf(id string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pairedIDs[id]
}

func (f *fakeStore) machineID(name string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.machineNamedLocked(name); m != nil {
		return m.ID
	}
	return 0
}

func (f *fakeStore) lastSeenOf(name string) *time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.machineNamedLocked(name); m != nil {
		return m.LastSeenAt
	}
	return nil
}

// liveMachineLocked returns the live machine with the given name, or nil.
// The caller holds f.mu.
func (f *fakeStore) liveMachineLocked(name string) *store.Machine {
	for _, m := range f.machines {
		if m.Name == name && m.RevokedAt == nil {
			return m
		}
	}
	return nil
}

// machineNamedLocked returns the live machine with the given name, or when no
// live machine has it, the newest revoked machine with that name. The caller
// holds f.mu.
func (f *fakeStore) machineNamedLocked(name string) *store.Machine {
	if live := f.liveMachineLocked(name); live != nil {
		return live
	}
	var revoked *store.Machine
	for _, m := range f.machines {
		if m.Name != name || m.RevokedAt == nil {
			continue
		}
		if revoked == nil || m.ID > revoked.ID {
			revoked = m
		}
	}
	return revoked
}

// addMachineLocked registers a valid machine. The caller holds f.mu or is
// still constructing the fake store.
func (f *fakeStore) addMachineLocked(name, machine, token string, revoked bool) *store.Machine {
	f.nextMachineID++
	m := &store.Machine{
		ID:       f.nextMachineID,
		Name:     name,
		Machine:  machine,
		PairedAt: time.Now(),
	}
	if revoked {
		now := time.Now()
		m.RevokedAt = &now
	}
	f.machines = append(f.machines, m)
	f.machineTokens[string(store.HashToken(token))] = m
	return m
}

// addMachine registers an additional valid machine with the given token.
func (f *fakeStore) addMachine(name, machine, token string, revoked bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addMachineLocked(name, machine, token, revoked)
}

// revokeMachine revokes the live machine with the given name as the hub-side
// CLI would.
func (f *fakeStore) revokeMachine(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.liveMachineLocked(name); m != nil {
		now := time.Now()
		m.RevokedAt = &now
	}
}

func (f *fakeStore) createPairRequestLocked(req store.NewPairRequest, now time.Time) error {
	for id, pr := range f.pairRequests {
		if !now.Before(pr.req.ExpiresAt) {
			delete(f.pairRequests, id)
		}
	}
	pending := 0
	for _, pr := range f.pairRequests {
		if pr.approvedAt == nil && pr.deniedAt == nil && pr.collectedAt == nil &&
			now.Before(pr.req.ExpiresAt) {
			pending++
		}
	}
	if pending >= store.MaxPendingPairRequests {
		return store.ErrTooManyPending
	}
	f.pairRequests[req.ID] = &fakePairRequest{req: req}
	return nil
}

func (f *fakeStore) CreatePairRequest(_ context.Context, req store.NewPairRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createPairRequestLocked(req, req.CreatedAt)
}

func (f *fakeStore) PollPairRequest(_ context.Context, id string, secretHash []byte, now time.Time) (store.PollResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.pairRequests[id]
	if !ok {
		return store.PollResult{}, store.ErrPairRequestNotFound
	}
	if subtle.ConstantTimeCompare(pr.req.SecretHash, secretHash) != 1 {
		return store.PollResult{}, store.ErrPairRequestNotFound
	}
	if !now.Before(pr.req.ExpiresAt) || pr.collectedAt != nil {
		return store.PollResult{}, store.ErrPairRequestNotFound
	}
	if pr.deniedAt != nil {
		return store.PollResult{Status: store.PairDenied}, nil
	}
	if pr.approvedAt == nil {
		return store.PollResult{Status: store.PairPending}, nil
	}

	name := pr.req.Name
	if pr.approvedName != nil {
		name = *pr.approvedName
	}
	if f.liveMachineLocked(name) != nil {
		return store.PollResult{}, store.ErrMachineNameTaken
	}
	token := f.pollToken
	f.addMachineLocked(name, pr.req.Machine, token, false)
	pr.collectedAt = &now
	return store.PollResult{Status: store.PairApproved, Token: token, Name: name}, nil
}

func (f *fakeStore) MachineByTokenHash(_ context.Context, tokenHash []byte) (store.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.authErr != nil {
		return store.Machine{}, f.authErr
	}
	m, ok := f.machineTokens[string(tokenHash)]
	if !ok {
		return store.Machine{}, store.ErrMachineNotFound
	}
	if m.RevokedAt != nil {
		return store.Machine{}, store.ErrMachineRevoked
	}
	return *m, nil
}

func (f *fakeStore) TouchMachine(_ context.Context, id int64, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touchCalls = append(f.touchCalls, now)
	for _, m := range f.machines {
		if m.ID != id {
			continue
		}
		if m.LastSeenAt == nil || now.Sub(*m.LastSeenAt) > time.Minute {
			seen := now
			m.LastSeenAt = &seen
		}
		break
	}
	return nil
}

func (f *fakeStore) UpsertClientStatus(_ context.Context, machineID int64, status json.RawMessage, receivedAt time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.machines {
		if m.ID != machineID {
			continue
		}
		changed := true
		if m.ClientStatus != nil {
			changed = !bytes.Equal(m.ClientStatus.Status, status)
		}
		copied := append(json.RawMessage(nil), status...)
		m.ClientStatus = &store.ClientStatus{Status: copied, ReceivedAt: receivedAt}
		return changed, nil
	}
	return false, store.ErrMachineNotFound
}

func (f *fakeStore) UserByUsername(_ context.Context, username string) (store.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.authErr != nil {
		return store.User{}, f.authErr
	}
	user, ok := f.users[username]
	if !ok {
		return store.User{}, store.ErrUserNotFound
	}
	return *user, nil
}

func (f *fakeStore) CreateSession(_ context.Context, tokenHash []byte, userID int64, createdAt, expiresAt time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[string(tokenHash)] = fakeSession{userID: userID, createdAt: createdAt, expiresAt: expiresAt}
	return nil
}

func (f *fakeStore) SessionUser(_ context.Context, tokenHash []byte, now time.Time) (store.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.authErr != nil {
		return store.User{}, f.authErr
	}
	session, ok := f.sessions[string(tokenHash)]
	if !ok || !now.Before(session.expiresAt) {
		return store.User{}, store.ErrSessionNotFound
	}
	for _, user := range f.users {
		if user.ID == session.userID {
			return *user, nil
		}
	}
	return store.User{}, store.ErrSessionNotFound
}

func (f *fakeStore) DeleteSession(_ context.Context, tokenHash []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sessions, string(tokenHash))
	return nil
}

func (f *fakeStore) PurgeExpiredSessions(_ context.Context, now time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessionPurgeHits++
	var removed int64
	for key, session := range f.sessions {
		if !now.Before(session.expiresAt) {
			delete(f.sessions, key)
			removed++
		}
	}
	return removed, nil
}

// pairRequestOf converts a fake row to the store's exported shape.
func (pr *fakePairRequest) pairRequestOf() store.PairRequest {
	return store.PairRequest{
		ID:           pr.req.ID,
		Code:         pr.req.Code,
		Name:         pr.req.Name,
		Machine:      pr.req.Machine,
		CreatedAt:    pr.req.CreatedAt,
		ExpiresAt:    pr.req.ExpiresAt,
		ApprovedAt:   pr.approvedAt,
		DeniedAt:     pr.deniedAt,
		CollectedAt:  pr.collectedAt,
		ApprovedName: pr.approvedName,
	}
}

func (f *fakeStore) ListPendingPairRequests(_ context.Context, now time.Time) ([]store.PairRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var pending []store.PairRequest
	for _, pr := range f.pairRequests {
		if pr.approvedAt != nil || pr.deniedAt != nil || pr.collectedAt != nil || !now.Before(pr.req.ExpiresAt) {
			continue
		}
		pending = append(pending, pr.pairRequestOf())
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt.Before(pending[j].CreatedAt) })
	return pending, nil
}

func (f *fakeStore) ApprovePairRequest(_ context.Context, code, approvedName string, now time.Time) (store.PairRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	normalized, ok := store.NormalizePairCode(code)
	if !ok {
		return store.PairRequest{}, store.ErrPairCodeUnknown
	}
	var pr *fakePairRequest
	for _, candidate := range f.pairRequests {
		if candidate.req.Code == normalized {
			pr = candidate
			break
		}
	}
	if pr == nil {
		return store.PairRequest{}, store.ErrPairCodeUnknown
	}
	if !now.Before(pr.req.ExpiresAt) {
		return store.PairRequest{}, store.ErrPairCodeExpired
	}
	if pr.collectedAt != nil || pr.approvedAt != nil {
		return store.PairRequest{}, store.ErrPairCodeUsed
	}
	if pr.deniedAt != nil {
		return store.PairRequest{}, store.ErrPairCodeDenied
	}

	name := pr.req.Name
	if approvedName != "" {
		name = approvedName
	}
	if f.liveMachineLocked(name) != nil {
		return store.PairRequest{}, &store.NameInUseError{Name: name, Active: true}
	}
	for id, other := range f.pairRequests {
		if id == pr.req.ID || other.approvedAt == nil || other.deniedAt != nil || other.collectedAt != nil {
			continue
		}
		otherName := other.req.Name
		if other.approvedName != nil {
			otherName = *other.approvedName
		}
		if otherName == name && now.Before(other.req.ExpiresAt) {
			return store.PairRequest{}, &store.NameInUseError{Name: name, Active: false}
		}
	}

	pr.approvedAt = &now
	if approvedName != "" {
		pr.approvedName = &approvedName
	}
	return pr.pairRequestOf(), nil
}

func (f *fakeStore) DenyPairRequest(_ context.Context, code string, now time.Time) (store.PairRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	normalized, ok := store.NormalizePairCode(code)
	if !ok {
		return store.PairRequest{}, store.ErrPairCodeUnknown
	}
	var pr *fakePairRequest
	for _, candidate := range f.pairRequests {
		if candidate.req.Code == normalized {
			pr = candidate
			break
		}
	}
	if pr == nil {
		return store.PairRequest{}, store.ErrPairCodeUnknown
	}
	if !now.Before(pr.req.ExpiresAt) {
		return store.PairRequest{}, store.ErrPairCodeExpired
	}
	if pr.collectedAt != nil || pr.approvedAt != nil {
		return store.PairRequest{}, store.ErrPairCodeUsed
	}
	if pr.deniedAt != nil {
		return store.PairRequest{}, store.ErrPairCodeDenied
	}
	pr.deniedAt = &now
	return pr.pairRequestOf(), nil
}

func (f *fakeStore) ListMachines(_ context.Context) ([]store.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	machines := make([]store.Machine, 0, len(f.machines))
	for _, m := range f.machines {
		machines = append(machines, *m)
	}
	sort.Slice(machines, func(i, j int) bool {
		if machines[i].Name == machines[j].Name {
			return machines[i].ID < machines[j].ID
		}
		return machines[i].Name < machines[j].Name
	})
	return machines, nil
}

func (f *fakeStore) MachineByName(_ context.Context, name string) (store.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.machineNamedLocked(name)
	if m == nil {
		return store.Machine{}, store.ErrMachineNotFound
	}
	return *m, nil
}

func (f *fakeStore) RevokeMachine(_ context.Context, name string, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.liveMachineLocked(name); m != nil {
		revoked := now
		m.RevokedAt = &revoked
		return nil
	}
	if f.machineNamedLocked(name) == nil {
		return store.ErrMachineNotFound
	}
	return nil
}

func (f *fakeStore) RemoveMachine(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, m := range f.machines {
		if m.ID != id {
			continue
		}
		if m.Internal {
			return store.ErrMachineInternal
		}
		if m.RevokedAt == nil {
			return store.ErrMachineNotRevoked
		}
		f.machines = append(f.machines[:i], f.machines[i+1:]...)
		for tokenHash, tm := range f.machineTokens {
			if tm == m {
				delete(f.machineTokens, tokenHash)
			}
		}
		return nil
	}
	return store.ErrMachineNotFound
}

// approvePair marks a request approved, as the hub-side CLI would.
func (f *fakeStore) approvePair(id string, now time.Time, approvedName string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.pairRequests[id]
	if !ok {
		return
	}
	pr.approvedAt = &now
	if approvedName != "" {
		pr.approvedName = &approvedName
	}
}

// denyPair marks a request denied, as the hub-side CLI would.
func (f *fakeStore) denyPair(id string, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pr, ok := f.pairRequests[id]; ok {
		pr.deniedAt = &now
	}
}

// fillPending adds n pending requests directly, for the pending-limit test.
func (f *fakeStore) fillPending(n int, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		id := "pending-" + string(rune('a'+i))
		f.pairRequests[id] = &fakePairRequest{req: store.NewPairRequest{
			ID:         id,
			Code:       "ABC-DEF",
			Name:       "pending",
			Machine:    "laptop",
			SecretHash: store.HashSecret("secret"),
			CreatedAt:  now,
			ExpiresAt:  now.Add(store.PairRequestTTL),
		}}
	}
}

// syncBuffer is a strings.Builder safe to read while the handler writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testEvent(ts time.Time, kind event.Kind, data map[string]any) event.Event {
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(ts),
		Machine: "laptop",
		Session: testSession,
		Harness: "claude-code",
		Kind:    kind,
		Source:  "claude",
		Target:  "shell",
		Data:    data,
	}
}

func marshalBatch(t *testing.T, events []event.Event) []byte {
	t.Helper()
	body, err := json.Marshal(struct {
		Events []event.Event `json:"events"`
	}{Events: events})
	if err != nil {
		t.Fatalf("encode batch: %v", err)
	}
	return body
}

func newTestServer(t *testing.T, store Store, logOut io.Writer) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(New(Config{Store: store, Key: testAPIKey, Log: logOut}))
	t.Cleanup(srv.Close)
	return srv
}

func postEvents(client *http.Client, baseURL string, body []byte, header http.Header) (int, string, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/events", bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	if header == nil {
		header = http.Header{}
	} else {
		header = header.Clone()
	}
	// Most tests are about ingest, not authentication: use the fake store's
	// valid machine unless the test supplies its own Authorization header.
	if header.Get("Authorization") == "" {
		header.Set("Authorization", "Bearer "+testMachineToken)
	}
	for key, values := range header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(data), nil
}

func doRequest(client *http.Client, method, url string) (int, string, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, url, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(data), nil
}

func TestIngestStoresBatchAndAcksLast(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)
	events := []event.Event{
		testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "one"}),
		testEvent(time.Now(), event.KindToolStart, map[string]any{"tool": "Bash"}),
		testEvent(time.Now(), event.KindToolEnd, map[string]any{"tool": "Bash"}),
	}

	status, body, err := postEvents(srv.Client(), srv.URL, marshalBatch(t, events),
		http.Header{"Content-Type": []string{"application/json"}})
	if err != nil {
		t.Fatalf("POST /v1/events: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", status, body)
	}
	var reply struct {
		Acked string `json:"acked"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode ack %q: %v", body, err)
	}
	if reply.Acked != events[len(events)-1].ID {
		t.Errorf("acked = %q, want the last event %q", reply.Acked, events[len(events)-1].ID)
	}
	if got := store.ids(); len(got) != len(events) {
		t.Fatalf("store has %d events, want %d", len(got), len(events))
	} else {
		for i, id := range got {
			if id != events[i].ID {
				t.Errorf("stored event %d = %q, want %q", i, id, events[i].ID)
			}
		}
	}
}

func TestIngestDuplicateResendIsAckedButNotStoredAgain(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)
	events := []event.Event{
		testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "one"}),
		testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "two"}),
	}
	body := marshalBatch(t, events)

	for attempt := 0; attempt < 2; attempt++ {
		status, reply, err := postEvents(srv.Client(), srv.URL, body,
			http.Header{"Content-Type": []string{"application/json"}})
		if err != nil {
			t.Fatalf("POST attempt %d: %v", attempt, err)
		}
		if status != http.StatusOK {
			t.Fatalf("attempt %d status = %d, want 200; body = %q", attempt, status, reply)
		}
		var ack struct {
			Acked string `json:"acked"`
		}
		if err := json.Unmarshal([]byte(reply), &ack); err != nil {
			t.Fatalf("decode ack: %v", err)
		}
		if ack.Acked != events[1].ID {
			t.Errorf("attempt %d acked = %q, want %q", attempt, ack.Acked, events[1].ID)
		}
	}
	if got := store.count(); got != len(events) {
		t.Errorf("store has %d events after a duplicate resend, want %d", got, len(events))
	}
}

func TestIngestDuplicateWithinBatchIsStoredOnce(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)
	ev := testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "one"})
	other := testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "two"})

	status, body, err := postEvents(srv.Client(), srv.URL, marshalBatch(t, []event.Event{ev, ev, other}), nil)
	if err != nil {
		t.Fatalf("POST /v1/events: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", status, body)
	}
	if got := store.count(); got != 2 {
		t.Errorf("store has %d events, want 2", got)
	}
	var ack struct {
		Acked string `json:"acked"`
	}
	if err := json.Unmarshal([]byte(body), &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if ack.Acked != other.ID {
		t.Errorf("acked = %q, want the last event %q", ack.Acked, other.ID)
	}
}

func TestIngestEmptyBatchIsRejected(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)

	status, body, err := postEvents(srv.Client(), srv.URL, []byte(`{"events":[]}`), nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %q", status, body)
	}
	if store.insertCount() != 0 {
		t.Errorf("store was called %d times for an empty batch", store.insertCount())
	}
}

func TestIngestMalformedJSONIsRejected(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)

	status, body, err := postEvents(srv.Client(), srv.URL, []byte(`{"events":[`), nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %q", status, body)
	}
	if store.insertCount() != 0 {
		t.Errorf("store was called %d times for malformed JSON", store.insertCount())
	}
}

func TestIngestInvalidEventStoresNothing(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)
	good := testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "good"})
	bad := testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "bad"})
	bad.V = event.Version + 1 // unsupported version

	status, body, err := postEvents(srv.Client(), srv.URL, marshalBatch(t, []event.Event{good, bad}), nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body = %q", status, body)
	}
	if got := store.count(); got != 0 {
		t.Errorf("store has %d events after a rejected batch, want 0", got)
	}
	if store.insertCount() != 0 {
		t.Errorf("store was called %d times for an invalid batch", store.insertCount())
	}
}

func TestIngestOversizedBodyIsRejected(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)

	// One byte over the cap: detection must not require parsing the body.
	body := bytes.Repeat([]byte("a"), int(DefaultMaxBodyBytes)+1)
	status, reply, err := postEvents(srv.Client(), srv.URL, body,
		http.Header{"Content-Type": []string{"application/json"}})
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body = %q", status, reply)
	}
	if store.insertCount() != 0 {
		t.Errorf("store was called %d times for an oversized body", store.insertCount())
	}
}

func TestIngestStoreErrorReturns503(t *testing.T) {
	store := newFakeStore()
	store.setInsertErr(errors.New("database went away"))
	srv := newTestServer(t, store, io.Discard)

	status, body, err := postEvents(srv.Client(), srv.URL,
		marshalBatch(t, []event.Event{testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "x"})}), nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body = %q", status, body)
	}
	if body != "unavailable" {
		t.Errorf("body = %q, want %q", body, "unavailable")
	}
	if got := store.count(); got != 0 {
		t.Errorf("store has %d events after a store failure, want 0", got)
	}
}

func TestRouting(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)
	client := srv.Client()

	cases := []struct {
		method string
		path   string
		status int
		allow  string
	}{
		{http.MethodGet, "/nope", http.StatusNotFound, ""},
		{http.MethodPost, "/v1/events/extra", http.StatusNotFound, ""},
		{http.MethodGet, "/v1/events", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodPut, "/v1/events", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodPost, "/v1/stream", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodPut, "/v1/stream", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodPost, "/healthz", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodDelete, "/healthz", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodGet, "/v1/pair", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodPut, "/v1/pair", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodPost, "/v1/pair/abc", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodGet, "/v1/pair/", http.StatusNotFound, ""},
		{http.MethodGet, "/v1/pair/abc", http.StatusNotFound, ""}, // no Pair credentials
		{http.MethodGet, "/v1/auth/login", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodGet, "/v1/auth/logout", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodPost, "/v1/auth/me", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodPost, "/v1/admin/pair-requests", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodPut, "/v1/admin/machines", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodGet, "/v1/admin/pair-requests/ABC-DEF/approve", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodGet, "/v1/admin/machines/laptop/revoke", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodGet, "/v1/admin/pair-requests/ABC-DEF/other", http.StatusNotFound, ""},
		{http.MethodPost, "/v1/admin/machines/laptop", http.StatusNotFound, ""},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), tc.method, srv.URL+tc.path, nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if resp.StatusCode != tc.status {
				t.Errorf("status = %d, want %d; body = %q", resp.StatusCode, tc.status, body)
			}
			if tc.allow != "" && resp.Header.Get("Allow") != tc.allow {
				t.Errorf("Allow = %q, want %q", resp.Header.Get("Allow"), tc.allow)
			}
			if len(body) > 64 {
				t.Errorf("error body is %d bytes; want a short fixed string", len(body))
			}
		})
	}
}

func TestHealthz(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)

	status, body, err := doRequest(srv.Client(), http.MethodGet, srv.URL+"/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	if status != http.StatusOK || body != "ok" {
		t.Fatalf("healthy healthz = %d %q, want 200 %q", status, body, "ok")
	}

	store.setPingErr(errors.New("database unavailable"))
	status, body, err = doRequest(srv.Client(), http.MethodGet, srv.URL+"/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	if status != http.StatusServiceUnavailable || body != "unavailable" {
		t.Fatalf("unhealthy healthz = %d %q, want 503 %q", status, body, "unavailable")
	}
}

func TestErrorBodiesAndLogsDoNotContainRequestContent(t *testing.T) {
	const marker = "PRIVATE-MARKER"
	logOut := &syncBuffer{}
	store := newFakeStore()
	srv := newTestServer(t, store, logOut)

	// A malformed body carrying the marker.
	status, body, err := postEvents(srv.Client(), srv.URL, []byte(`{"events":[{"secret":"`+marker+`"`), nil)
	if err != nil {
		t.Fatalf("POST malformed: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("malformed status = %d, want 400", status)
	}
	if strings.Contains(body, marker) {
		t.Errorf("error body echoed request content: %q", body)
	}

	// A well-formed batch with an invalid event carrying the marker.
	invalid := testEvent(time.Now(), event.KindPrompt, map[string]any{"secret": marker})
	invalid.V = 0
	status, body, err = postEvents(srv.Client(), srv.URL, marshalBatch(t, []event.Event{invalid}), nil)
	if err != nil {
		t.Fatalf("POST invalid: %v", err)
	}
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("invalid status = %d, want 422", status)
	}
	if strings.Contains(body, marker) {
		t.Errorf("error body echoed request content: %q", body)
	}

	// A store failure for a batch carrying the marker, plus another header
	// carrying it. The Authorization header holds the valid machine token.
	store.setInsertErr(errors.New("store failure"))
	status, body, err = postEvents(srv.Client(), srv.URL,
		marshalBatch(t, []event.Event{testEvent(time.Now(), event.KindPrompt, map[string]any{"secret": marker})}),
		http.Header{
			"Authorization": []string{"Bearer " + testMachineToken},
			"X-Private":     []string{marker},
		})
	if err != nil {
		t.Fatalf("POST store failure: %v", err)
	}
	if status != http.StatusServiceUnavailable {
		t.Fatalf("store-failure status = %d, want 503", status)
	}
	if strings.Contains(body, marker) {
		t.Errorf("error body echoed request content: %q", body)
	}

	logs := logOut.String()
	if strings.Contains(logs, marker) {
		t.Errorf("logs contain request content: %q", logs)
	}
	if !strings.Contains(logs, "store insert failed") {
		t.Errorf("logs do not record the store failure: %q", logs)
	}
}

// blockingStore holds InsertEvents until released, so the test can prove no ack
// is sent before the store commits.
type blockingStore struct {
	inner   *fakeStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingStore() *blockingStore {
	return &blockingStore{
		inner:   newFakeStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (b *blockingStore) InsertEvents(ctx context.Context, batch []event.Event, pairedMachineID int64) ([]store.StoredEvent, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.inner.InsertEvents(ctx, batch, pairedMachineID)
}

func (b *blockingStore) ReplayEvents(ctx context.Context, after int64, session, machine string, limit int) ([]store.StoredEvent, error) {
	return b.inner.ReplayEvents(ctx, after, session, machine, limit)
}

func (b *blockingStore) Ping(context.Context) error { return nil }

func (b *blockingStore) PurgePayloads(ctx context.Context, cutoff time.Time) (int64, int64, error) {
	return b.inner.PurgePayloads(ctx, cutoff)
}

func (b *blockingStore) PurgeEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	return b.inner.PurgeEvents(ctx, cutoff)
}

func (b *blockingStore) CreatePairRequest(ctx context.Context, req store.NewPairRequest) error {
	return b.inner.CreatePairRequest(ctx, req)
}

func (b *blockingStore) PollPairRequest(ctx context.Context, id string, secretHash []byte, now time.Time) (store.PollResult, error) {
	return b.inner.PollPairRequest(ctx, id, secretHash, now)
}

func (b *blockingStore) MachineByTokenHash(ctx context.Context, tokenHash []byte) (store.Machine, error) {
	return b.inner.MachineByTokenHash(ctx, tokenHash)
}

func (b *blockingStore) TouchMachine(ctx context.Context, id int64, now time.Time) error {
	return b.inner.TouchMachine(ctx, id, now)
}

func (b *blockingStore) UpsertClientStatus(ctx context.Context, machineID int64, status json.RawMessage, receivedAt time.Time) (bool, error) {
	return b.inner.UpsertClientStatus(ctx, machineID, status, receivedAt)
}

func (b *blockingStore) UserByUsername(ctx context.Context, username string) (store.User, error) {
	return b.inner.UserByUsername(ctx, username)
}

func (b *blockingStore) CreateSession(ctx context.Context, tokenHash []byte, userID int64, createdAt, expiresAt time.Time) error {
	return b.inner.CreateSession(ctx, tokenHash, userID, createdAt, expiresAt)
}

func (b *blockingStore) SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (store.User, error) {
	return b.inner.SessionUser(ctx, tokenHash, now)
}

func (b *blockingStore) DeleteSession(ctx context.Context, tokenHash []byte) error {
	return b.inner.DeleteSession(ctx, tokenHash)
}

func (b *blockingStore) PurgeExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	return b.inner.PurgeExpiredSessions(ctx, now)
}

func (b *blockingStore) ListPendingPairRequests(ctx context.Context, now time.Time) ([]store.PairRequest, error) {
	return b.inner.ListPendingPairRequests(ctx, now)
}

func (b *blockingStore) ApprovePairRequest(ctx context.Context, code, approvedName string, now time.Time) (store.PairRequest, error) {
	return b.inner.ApprovePairRequest(ctx, code, approvedName, now)
}

func (b *blockingStore) DenyPairRequest(ctx context.Context, code string, now time.Time) (store.PairRequest, error) {
	return b.inner.DenyPairRequest(ctx, code, now)
}

func (b *blockingStore) ListMachines(ctx context.Context) ([]store.Machine, error) {
	return b.inner.ListMachines(ctx)
}

func (b *blockingStore) RevokeMachine(ctx context.Context, name string, now time.Time) error {
	return b.inner.RevokeMachine(ctx, name, now)
}

func (b *blockingStore) RemoveMachine(ctx context.Context, id int64) error {
	return b.inner.RemoveMachine(ctx, id)
}

func TestAckIsSentOnlyAfterStoreCommits(t *testing.T) {
	store := newBlockingStore()
	srv := newTestServer(t, store, io.Discard)
	body := marshalBatch(t, []event.Event{testEvent(time.Now(), event.KindPrompt, map[string]any{"prompt": "x"})})

	type result struct {
		status int
		err    error
	}
	results := make(chan result, 1)
	go func() {
		status, _, err := postEvents(srv.Client(), srv.URL, body, nil)
		results <- result{status: status, err: err}
	}()

	select {
	case <-store.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("store InsertEvents was never called")
	}
	select {
	case got := <-results:
		t.Fatalf("response %d arrived before the store committed (err %v)", got.status, got.err)
	case <-time.After(50 * time.Millisecond):
	}

	close(store.release)
	select {
	case got := <-results:
		if got.err != nil {
			t.Fatalf("POST: %v", got.err)
		}
		if got.status != http.StatusOK {
			t.Errorf("status = %d, want 200", got.status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no response after the store committed")
	}
}

func TestNewHTTPServerSetsTimeouts(t *testing.T) {
	srv := NewHTTPServer("127.0.0.1:0", New(Config{Store: newFakeStore()}), io.Discard)
	for name, got := range map[string]time.Duration{
		"ReadHeaderTimeout": srv.ReadHeaderTimeout,
		"ReadTimeout":       srv.ReadTimeout,
		"WriteTimeout":      srv.WriteTimeout,
		"IdleTimeout":       srv.IdleTimeout,
	} {
		if got <= 0 {
			t.Errorf("%s = %v, want a positive timeout", name, got)
		}
	}
	if srv.Handler == nil {
		t.Error("Handler is nil")
	}
	if srv.ErrorLog == nil {
		t.Error("ErrorLog is nil")
	}
}

func TestNewServerDefaultsBodyCap(t *testing.T) {
	srv := New(Config{Store: newFakeStore()})
	if srv.maxBody != DefaultMaxBodyBytes {
		t.Errorf("maxBody = %d, want %d", srv.maxBody, DefaultMaxBodyBytes)
	}
}

func TestIngestEmptyJSONObjectIsRejected(t *testing.T) {
	store := newFakeStore()
	srv := newTestServer(t, store, io.Discard)
	status, body, err := postEvents(srv.Client(), srv.URL, []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %q", status, body)
	}
}

// waitFor polls cond until it is true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
