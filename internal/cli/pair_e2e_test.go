package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"io"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/localsvc"
	"github.com/avislash/crucible/internal/outbox"
	"github.com/avislash/crucible/internal/server/api"
	"github.com/avislash/crucible/internal/server/hubkey"
	"github.com/avislash/crucible/internal/server/store"
)

// fakePairRequest mirrors the store's pairing row for the fake API store.
type fakePairRequest struct {
	req          store.NewPairRequest
	approvedAt   *time.Time
	approvedName *string
	deniedAt     *time.Time
	collectedAt  *time.Time
}

// fakeAPIStore implements api.Store in memory. It also exposes the hub-side
// approve action and records which paired machine ingested each event.
type fakeAPIStore struct {
	mu sync.Mutex

	events    map[string]event.Event
	seqs      map[string]int64
	pairedIDs map[string]int64
	order     []string
	nextSeq   int64

	pairRequests  map[string]*fakePairRequest
	machines      map[string]*store.Machine
	machineTokens map[string]*store.Machine
	nextMachineID int64

	pollToken string
	created   chan string
}

func newFakeAPIStore() *fakeAPIStore {
	return &fakeAPIStore{
		events:        make(map[string]event.Event),
		seqs:          make(map[string]int64),
		pairedIDs:     make(map[string]int64),
		pairRequests:  make(map[string]*fakePairRequest),
		machines:      make(map[string]*store.Machine),
		machineTokens: make(map[string]*store.Machine),
		pollToken:     testToken,
		created:       make(chan string, 4),
	}
}

func (f *fakeAPIStore) InsertEvents(_ context.Context, batch []event.Event, pairedMachineID int64) ([]store.StoredEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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

func (f *fakeAPIStore) ReplayEvents(_ context.Context, after int64, session, machine string, limit int) ([]store.StoredEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var stored []store.StoredEvent
	for _, id := range f.order {
		ev := f.events[id]
		if f.seqs[id] <= after {
			continue
		}
		if session != "" && ev.Session != session {
			continue
		}
		if machine != "" && ev.Machine != machine {
			continue
		}
		stored = append(stored, store.StoredEvent{Seq: f.seqs[id], Event: ev})
		if len(stored) == limit {
			break
		}
	}
	return stored, nil
}

func (f *fakeAPIStore) Ping(context.Context) error { return nil }

func (f *fakeAPIStore) PurgePayloads(context.Context, time.Time) (int64, int64, error) {
	return 0, 0, nil
}

func (f *fakeAPIStore) PurgeEvents(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func (f *fakeAPIStore) CreatePairRequest(_ context.Context, req store.NewPairRequest) error {
	f.mu.Lock()
	now := req.CreatedAt
	for id, pr := range f.pairRequests {
		if !now.Before(pr.req.ExpiresAt) {
			delete(f.pairRequests, id)
		}
	}
	pending := 0
	for _, pr := range f.pairRequests {
		if pr.approvedAt == nil && pr.deniedAt == nil && pr.collectedAt == nil && now.Before(pr.req.ExpiresAt) {
			pending++
		}
	}
	if pending >= store.MaxPendingPairRequests {
		f.mu.Unlock()
		return store.ErrTooManyPending
	}
	f.pairRequests[req.ID] = &fakePairRequest{req: req}
	f.mu.Unlock()

	select {
	case f.created <- req.ID:
	default:
	}
	return nil
}

func (f *fakeAPIStore) PollPairRequest(_ context.Context, id string, secretHash []byte, now time.Time) (store.PollResult, error) {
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
	f.nextMachineID++
	m := &store.Machine{ID: f.nextMachineID, Name: name, Machine: pr.req.Machine, PairedAt: now}
	f.machines[name] = m
	f.machineTokens[string(store.HashToken(f.pollToken))] = m
	pr.collectedAt = &now
	return store.PollResult{Status: store.PairApproved, Token: f.pollToken, Name: name}, nil
}

func (f *fakeAPIStore) MachineByTokenHash(_ context.Context, tokenHash []byte) (store.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.machineTokens[string(tokenHash)]
	if !ok {
		return store.Machine{}, store.ErrMachineNotFound
	}
	if m.RevokedAt != nil {
		return store.Machine{}, store.ErrMachineRevoked
	}
	return *m, nil
}

func (f *fakeAPIStore) TouchMachine(context.Context, int64, time.Time) error { return nil }

// The pairing end-to-end test never uses login, sessions or the admin API;
// these satisfy api.Store without changing its behaviour.

func (f *fakeAPIStore) UserByUsername(context.Context, string) (store.User, error) {
	return store.User{}, store.ErrUserNotFound
}

func (f *fakeAPIStore) CreateSession(context.Context, []byte, int64, time.Time, time.Time) error {
	return nil
}

func (f *fakeAPIStore) SessionUser(context.Context, []byte, time.Time) (store.User, error) {
	return store.User{}, store.ErrSessionNotFound
}

func (f *fakeAPIStore) DeleteSession(context.Context, []byte) error { return nil }

func (f *fakeAPIStore) PurgeExpiredSessions(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func (f *fakeAPIStore) ListPendingPairRequests(_ context.Context, now time.Time) ([]store.PairRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var pending []store.PairRequest
	for _, pr := range f.pairRequests {
		if pr.approvedAt != nil || pr.deniedAt != nil || pr.collectedAt != nil || !now.Before(pr.req.ExpiresAt) {
			continue
		}
		pending = append(pending, store.PairRequest{
			ID: pr.req.ID, Code: pr.req.Code, Name: pr.req.Name, Machine: pr.req.Machine,
			CreatedAt: pr.req.CreatedAt, ExpiresAt: pr.req.ExpiresAt,
			ApprovedAt: pr.approvedAt, DeniedAt: pr.deniedAt, CollectedAt: pr.collectedAt,
			ApprovedName: pr.approvedName,
		})
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt.Before(pending[j].CreatedAt) })
	return pending, nil
}

func (f *fakeAPIStore) ApprovePairRequest(_ context.Context, code, approvedName string, now time.Time) (store.PairRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	normalized, ok := store.NormalizePairCode(code)
	if !ok {
		return store.PairRequest{}, store.ErrPairCodeUnknown
	}
	for _, pr := range f.pairRequests {
		if pr.req.Code != normalized {
			continue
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
		pr.approvedAt = &now
		if approvedName != "" {
			pr.approvedName = &approvedName
		}
		return store.PairRequest{
			ID: pr.req.ID, Code: pr.req.Code, Name: pr.req.Name, Machine: pr.req.Machine,
			CreatedAt: pr.req.CreatedAt, ExpiresAt: pr.req.ExpiresAt,
			ApprovedAt: pr.approvedAt, ApprovedName: pr.approvedName,
		}, nil
	}
	return store.PairRequest{}, store.ErrPairCodeUnknown
}

func (f *fakeAPIStore) DenyPairRequest(_ context.Context, code string, now time.Time) (store.PairRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	normalized, ok := store.NormalizePairCode(code)
	if !ok {
		return store.PairRequest{}, store.ErrPairCodeUnknown
	}
	for _, pr := range f.pairRequests {
		if pr.req.Code != normalized {
			continue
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
		return store.PairRequest{
			ID: pr.req.ID, Code: pr.req.Code, Name: pr.req.Name, Machine: pr.req.Machine,
			CreatedAt: pr.req.CreatedAt, ExpiresAt: pr.req.ExpiresAt, DeniedAt: pr.deniedAt,
		}, nil
	}
	return store.PairRequest{}, store.ErrPairCodeUnknown
}

func (f *fakeAPIStore) ListMachines(context.Context) ([]store.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	machines := make([]store.Machine, 0, len(f.machines))
	for _, m := range f.machines {
		machines = append(machines, *m)
	}
	sort.Slice(machines, func(i, j int) bool { return machines[i].Name < machines[j].Name })
	return machines, nil
}

func (f *fakeAPIStore) RevokeMachine(_ context.Context, name string, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.machines[name]
	if !ok {
		return store.ErrMachineNotFound
	}
	if m.RevokedAt == nil {
		m.RevokedAt = &now
	}
	return nil
}

// approvePair is the hub-side approval the CLI would perform.
func (f *fakeAPIStore) approvePair(id string, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.pairRequests[id]
	if !ok {
		return
	}
	now := time.Now()
	pr.approvedAt = &now
	if name != "" {
		pr.approvedName = &name
	}
}

func (f *fakeAPIStore) eventCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

func (f *fakeAPIStore) machineID(name string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.machines[name]; ok {
		return m.ID
	}
	return 0
}

func (f *fakeAPIStore) pairedIDOf(eventID string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pairedIDs[eventID]
}

func e2eEvent() event.Event {
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(time.Now()),
		Machine: "laptop",
		Session: "cs_0123456789abcdef",
		Harness: "claude-code",
		Kind:    event.KindPrompt,
		Source:  "claude",
		Target:  "shell",
		Data:    map[string]any{"prompt": "hello"},
	}
}

// TestPairThenServiceForwardsAsPairedMachine runs the real hub handler with a
// fake store: pair, approve through the store, collect the token, then forward
// an outbox event and check the paired machine was recorded.
func TestPairThenServiceForwardsAsPairedMachine(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	keyring.MockInit()

	fake := newFakeAPIStore()
	rawKey := make([]byte, hubkey.PayloadKeySize)
	if _, err := rand.Read(rawKey); err != nil {
		t.Fatalf("generate event key: %v", err)
	}
	key, err := hubkey.NewPayloadKey(rawKey)
	if err != nil {
		t.Fatalf("NewPayloadKey: %v", err)
	}
	server := httptest.NewServer(api.New(api.Config{Store: fake, Key: key, Log: io.Discard}))
	t.Cleanup(server.Close)

	done, out := startPair(context.Background(), t, pairOptions{
		hub:          server.URL,
		name:         "laptop",
		pollInterval: 5 * time.Millisecond,
	})

	var id string
	select {
	case id = <-fake.created:
	case <-time.After(5 * time.Second):
		t.Fatal("the hub never received a pairing request")
	}
	fake.approvePair(id, "")

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runPair: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runPair did not finish after approval")
	}
	if !strings.Contains(out.String(), `Paired as "laptop"`) {
		t.Errorf("stdout = %q, want the paired line", out.String())
	}

	cfg, err := clientcfg.Load()
	if err != nil {
		t.Fatalf("Load client config: %v", err)
	}
	if cfg.Hub != server.URL || cfg.Name != "laptop" {
		t.Errorf("config = %+v, want hub %q and name laptop", cfg, server.URL)
	}
	if cfg.TokenStore != clientcfg.StoreKeychain {
		t.Errorf("token store = %q, want keychain", cfg.TokenStore)
	}

	dir := t.TempDir()
	outboxPath := filepath.Join(dir, "outbox.db")
	ev := e2eEvent()
	ob, err := outbox.Open(outbox.Config{Path: outboxPath})
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	if err := ob.Store(context.Background(), []event.Event{ev}); err != nil {
		t.Fatalf("store event: %v", err)
	}
	if err := ob.Close(); err != nil {
		t.Fatalf("close outbox: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- localsvc.Run(ctx, localsvc.Config{
			RuntimeDir:              filepath.Join(dir, "runtime"),
			OutboxPath:              outboxPath,
			HubAddress:              server.URL,
			TokenSource:             localsvc.ClientTokenSource(server.URL),
			ForwarderInitialBackoff: 10 * time.Millisecond,
			ForwarderMaxBackoff:     10 * time.Millisecond,
			Log:                     io.Discard,
		})
	}()

	if !waitForCond(t, 10*time.Second, func() bool { return fake.eventCount() > 0 }) {
		cancel()
		t.Fatal("the service did not forward the event")
	}
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not stop")
	}

	wantMachineID := fake.machineID("laptop")
	if wantMachineID == 0 {
		t.Fatal("the hub has no paired machine named laptop")
	}
	if got := fake.pairedIDOf(ev.ID); got != wantMachineID {
		t.Errorf("event was recorded for paired machine %d, want %d", got, wantMachineID)
	}
}
