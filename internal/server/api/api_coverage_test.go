package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/server/store"
	"github.com/avislash/crucible/internal/termrelay"
)

// covStore wraps fakeStore so individual store calls can be made to fail. The
// embedded fakeStore supplies every other method, including
// SetMachineTerminal.
type covStore struct {
	*fakeStore
	listPendingErr   error
	approveErr       error
	denyErr          error
	listMachinesErr  error
	machineByNameErr error
	revokeErr        error
	setTerminalErr   error
	createPairErr    error
}

func (s *covStore) ListPendingPairRequests(ctx context.Context, now time.Time) ([]store.PairRequest, error) {
	if s.listPendingErr != nil {
		return nil, s.listPendingErr
	}
	return s.fakeStore.ListPendingPairRequests(ctx, now)
}

func (s *covStore) ApprovePairRequest(ctx context.Context, code, name string, now time.Time) (store.PairRequest, error) {
	if s.approveErr != nil {
		return store.PairRequest{}, s.approveErr
	}
	return s.fakeStore.ApprovePairRequest(ctx, code, name, now)
}

func (s *covStore) DenyPairRequest(ctx context.Context, code string, now time.Time) (store.PairRequest, error) {
	if s.denyErr != nil {
		return store.PairRequest{}, s.denyErr
	}
	return s.fakeStore.DenyPairRequest(ctx, code, now)
}

func (s *covStore) ListMachines(ctx context.Context) ([]store.Machine, error) {
	if s.listMachinesErr != nil {
		return nil, s.listMachinesErr
	}
	return s.fakeStore.ListMachines(ctx)
}

func (s *covStore) MachineByName(ctx context.Context, name string) (store.Machine, error) {
	if s.machineByNameErr != nil {
		return store.Machine{}, s.machineByNameErr
	}
	return s.fakeStore.MachineByName(ctx, name)
}

func (s *covStore) RevokeMachine(ctx context.Context, name string, now time.Time) error {
	if s.revokeErr != nil {
		return s.revokeErr
	}
	return s.fakeStore.RevokeMachine(ctx, name, now)
}

func (s *covStore) SetMachineTerminal(ctx context.Context, name string, allowed bool) error {
	if s.setTerminalErr != nil {
		return s.setTerminalErr
	}
	return s.fakeStore.SetMachineTerminal(ctx, name, allowed)
}

func (s *covStore) CreatePairRequest(ctx context.Context, req store.NewPairRequest) error {
	if s.createPairErr != nil {
		return s.createPairErr
	}
	return s.fakeStore.CreatePairRequest(ctx, req)
}

type covErrReader struct{}

func (covErrReader) Read([]byte) (int, error) { return 0, errors.New("synthetic read failure") }

// covAdminRequest builds a request that passes requireAdmin.
func covAdminRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequestWithContext(context.Background(), method, target, body)
	req.AddCookie(testSessionCookie())
	req.Header.Set(csrfHeader, csrfValue)
	return req
}

func TestCoverageAdminPairRequestErrors(t *testing.T) {
	newServer := func(st Store, maxBody int64) *Server {
		return New(Config{Store: st, Log: io.Discard, MaxBodyBytes: maxBody})
	}

	t.Run("list error", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), listPendingErr: errors.New("synthetic")}
		s := newServer(st, 0)
		rec := httptest.NewRecorder()
		s.handleAdminPairRequests(rec, covAdminRequest(http.MethodGet, "/v1/admin/pair-requests", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", rec.Code)
		}
	})

	approve := func(t *testing.T, st *covStore, body io.Reader, maxBody int64, code string) int {
		t.Helper()
		s := newServer(st, maxBody)
		rec := httptest.NewRecorder()
		s.handleAdminApprove(rec, covAdminRequest(http.MethodPost, "/v1/admin/pair-requests/"+code+"/approve", body), code)
		return rec.Code
	}

	t.Run("approve read error", func(t *testing.T) {
		if got := approve(t, &covStore{fakeStore: newFakeStore()}, covErrReader{}, 0, "ABC-DEF"); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("approve oversized", func(t *testing.T) {
		if got := approve(t, &covStore{fakeStore: newFakeStore()}, strings.NewReader("12345"), 4, "ABC-DEF"); got != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", got)
		}
	})
	t.Run("approve invalid json", func(t *testing.T) {
		if got := approve(t, &covStore{fakeStore: newFakeStore()}, strings.NewReader("not json"), 0, "ABC-DEF"); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("approve name with slash", func(t *testing.T) {
		if got := approve(t, &covStore{fakeStore: newFakeStore()}, strings.NewReader(`{"name":"a/b"}`), 0, "ABC-DEF"); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("approve not found", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), approveErr: store.ErrPairRequestNotFound}
		if got := approve(t, st, strings.NewReader("{}"), 0, "ABC-DEF"); got != http.StatusNotFound {
			t.Errorf("status = %d, want 404", got)
		}
	})
	t.Run("approve name taken", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), approveErr: store.ErrMachineNameTaken}
		if got := approve(t, st, strings.NewReader("{}"), 0, "ABC-DEF"); got != http.StatusConflict {
			t.Errorf("status = %d, want 409", got)
		}
	})
	t.Run("approve store error", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), approveErr: errors.New("synthetic")}
		if got := approve(t, st, strings.NewReader("{}"), 0, "ABC-DEF"); got != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", got)
		}
	})
	t.Run("approve success", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore()}
		_, code, _ := addFakePending(t, st.fakeStore, "coverage", "host", time.Now())
		if got := approve(t, st, strings.NewReader("{}"), 0, code); got != http.StatusNoContent {
			t.Errorf("status = %d, want 204", got)
		}
	})

	deny := func(t *testing.T, st *covStore) int {
		t.Helper()
		s := newServer(st, 0)
		rec := httptest.NewRecorder()
		s.handleAdminDeny(rec, covAdminRequest(http.MethodPost, "/v1/admin/pair-requests/ABC-DEF/deny", nil), "ABC-DEF")
		return rec.Code
	}
	t.Run("deny not found", func(t *testing.T) {
		if got := deny(t, &covStore{fakeStore: newFakeStore(), denyErr: store.ErrPairRequestNotFound}); got != http.StatusNotFound {
			t.Errorf("status = %d, want 404", got)
		}
	})
	t.Run("deny store error", func(t *testing.T) {
		if got := deny(t, &covStore{fakeStore: newFakeStore(), denyErr: errors.New("synthetic")}); got != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", got)
		}
	})
	t.Run("deny success", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore()}
		_, code, _ := addFakePending(t, st.fakeStore, "coverage", "host", time.Now())
		s := newServer(st, 0)
		rec := httptest.NewRecorder()
		s.handleAdminDeny(rec, covAdminRequest(http.MethodPost, "/v1/admin/pair-requests/"+code+"/deny", nil), code)
		if rec.Code != http.StatusNoContent {
			t.Errorf("status = %d, want 204", rec.Code)
		}
	})
}

func TestCoverageAdminMachineErrors(t *testing.T) {
	t.Run("list error", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), listMachinesErr: errors.New("synthetic")}
		s := New(Config{Store: st, Log: io.Discard})
		rec := httptest.NewRecorder()
		s.handleAdminMachines(rec, covAdminRequest(http.MethodGet, "/v1/admin/machines", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", rec.Code)
		}
	})

	revoke := func(t *testing.T, st *covStore, name string) int {
		t.Helper()
		s := New(Config{Store: st, Log: io.Discard})
		rec := httptest.NewRecorder()
		s.handleAdminRevoke(rec, covAdminRequest(http.MethodPost, "/v1/admin/machines/"+name+"/revoke", nil), name)
		return rec.Code
	}

	t.Run("revoke lookup error", func(t *testing.T) {
		if got := revoke(t, &covStore{fakeStore: newFakeStore(), machineByNameErr: errors.New("synthetic")}, testMachineName); got != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", got)
		}
	})
	t.Run("revoke not found", func(t *testing.T) {
		if got := revoke(t, &covStore{fakeStore: newFakeStore()}, "unknown"); got != http.StatusNotFound {
			t.Errorf("status = %d, want 404", got)
		}
	})
	t.Run("revoke internal", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore()}
		addFakeMachine(st.fakeStore, "gateway", "hub", newTestMachineToken(), true)
		if got := revoke(t, st, "gateway"); got != http.StatusConflict {
			t.Errorf("status = %d, want 409", got)
		}
	})
	t.Run("revoke store not found", func(t *testing.T) {
		if got := revoke(t, &covStore{fakeStore: newFakeStore(), revokeErr: store.ErrMachineNotFound}, testMachineName); got != http.StatusNotFound {
			t.Errorf("status = %d, want 404", got)
		}
	})
	t.Run("revoke store error", func(t *testing.T) {
		if got := revoke(t, &covStore{fakeStore: newFakeStore(), revokeErr: errors.New("synthetic")}, testMachineName); got != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", got)
		}
	})
	t.Run("revoke success", func(t *testing.T) {
		if got := revoke(t, &covStore{fakeStore: newFakeStore()}, testMachineName); got != http.StatusNoContent {
			t.Errorf("status = %d, want 204", got)
		}
	})
}

func TestCoverageAdminTerminalErrors(t *testing.T) {
	terminal := func(t *testing.T, st Store, body io.Reader, maxBody int64) int {
		t.Helper()
		s := New(Config{Store: st, Log: io.Discard, MaxBodyBytes: maxBody})
		rec := httptest.NewRecorder()
		s.handleAdminTerminal(rec, covAdminRequest(http.MethodPost, "/v1/admin/machines/m/terminal", body), "m")
		return rec.Code
	}

	t.Run("read error", func(t *testing.T) {
		if got := terminal(t, &covStore{fakeStore: newFakeStore()}, covErrReader{}, 0); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("oversized", func(t *testing.T) {
		if got := terminal(t, &covStore{fakeStore: newFakeStore()}, strings.NewReader("12345"), 4); got != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", got)
		}
	})
	t.Run("invalid json", func(t *testing.T) {
		if got := terminal(t, &covStore{fakeStore: newFakeStore()}, strings.NewReader("not json"), 0); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("missing allowed", func(t *testing.T) {
		if got := terminal(t, &covStore{fakeStore: newFakeStore()}, strings.NewReader("{}"), 0); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("store without capability", func(t *testing.T) {
		if got := terminal(t, newBlockingStore(), strings.NewReader(`{"allowed":true}`), 0); got != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", got)
		}
	})
	t.Run("machine not found", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), setTerminalErr: store.ErrMachineNotFound}
		if got := terminal(t, st, strings.NewReader(`{"allowed":true}`), 0); got != http.StatusNotFound {
			t.Errorf("status = %d, want 404", got)
		}
	})
	t.Run("store error", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), setTerminalErr: errors.New("synthetic")}
		if got := terminal(t, st, strings.NewReader(`{"allowed":true}`), 0); got != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", got)
		}
	})
	t.Run("allow success", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore()}
		addFakeMachine(st.fakeStore, "m", "host", newTestMachineToken(), false)
		if got := terminal(t, st, strings.NewReader(`{"allowed":true}`), 0); got != http.StatusNoContent {
			t.Errorf("status = %d, want 204", got)
		}
	})
	t.Run("deny success", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore()}
		addFakeMachine(st.fakeStore, "m", "host", newTestMachineToken(), false)
		if got := terminal(t, st, strings.NewReader(`{"allowed":false}`), 0); got != http.StatusNoContent {
			t.Errorf("status = %d, want 204", got)
		}
	})
}

func TestCoveragePairCreateErrors(t *testing.T) {
	create := func(t *testing.T, st Store, body io.Reader) int {
		t.Helper()
		s := New(Config{Store: st, Log: io.Discard})
		rec := httptest.NewRecorder()
		s.handlePairCreate(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/pair", body))
		return rec.Code
	}

	t.Run("read error", func(t *testing.T) {
		if got := create(t, newFakeStore(), covErrReader{}); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("oversized", func(t *testing.T) {
		if got := create(t, newFakeStore(), strings.NewReader(strings.Repeat("a", int(pairMaxBodyBytes)+1))); got != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", got)
		}
	})
	t.Run("invalid json", func(t *testing.T) {
		if got := create(t, newFakeStore(), strings.NewReader("not json")); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("invalid name", func(t *testing.T) {
		if got := create(t, newFakeStore(), strings.NewReader(`{"name":"bad name","machine":"ok"}`)); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("invalid machine", func(t *testing.T) {
		if got := create(t, newFakeStore(), strings.NewReader(`{"name":"ok","machine":"bad name"}`)); got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	})
	t.Run("too many pending", func(t *testing.T) {
		st := newFakeStore()
		st.fillPending(store.MaxPendingPairRequests, time.Now())
		if got := create(t, st, strings.NewReader(`{"name":"ok","machine":"host"}`)); got != http.StatusTooManyRequests {
			t.Errorf("status = %d, want 429", got)
		}
	})
	t.Run("store error", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), createPairErr: errors.New("synthetic")}
		if got := create(t, st, strings.NewReader(`{"name":"ok","machine":"host"}`)); got != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", got)
		}
	})
	t.Run("success", func(t *testing.T) {
		if got := create(t, newFakeStore(), strings.NewReader(`{"name":"ok","machine":"host"}`)); got != http.StatusCreated {
			t.Errorf("status = %d, want 201", got)
		}
	})
	// The random-value generation failure branches have no injection seam.
}

func TestCoverageLoginPruneAndEvict(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	a := newLoginAttempts()
	a.entries["locked-expired"] = &loginAttempt{lockedUntil: now.Add(-time.Second)}
	a.entries["stale"] = &loginAttempt{last: now.Add(-loginLockDuration - time.Second)}
	a.entries["recent"] = &loginAttempt{last: now}
	a.prune(now)
	if _, ok := a.entries["locked-expired"]; ok {
		t.Error("prune kept an elapsed lock")
	}
	if _, ok := a.entries["stale"]; ok {
		t.Error("prune kept a stale failure count")
	}
	if _, ok := a.entries["recent"]; !ok {
		t.Error("prune dropped a recent failure count")
	}

	b := newLoginAttempts()
	b.entries["old"] = &loginAttempt{last: now.Add(-time.Hour)}
	b.entries["new"] = &loginAttempt{last: now}
	b.evictOldest(now)
	if _, ok := b.entries["old"]; ok {
		t.Error("evictOldest kept the oldest entry")
	}
	if _, ok := b.entries["new"]; !ok {
		t.Error("evictOldest dropped the newest entry")
	}

	c := newLoginAttempts()
	c.entries["locked"] = &loginAttempt{lockedUntil: now.Add(time.Hour), last: now}
	c.evictOldest(now)
	if len(c.entries) != 1 {
		t.Error("evictOldest dropped a locked entry")
	}

	// fail evicts the oldest when the map is full, then creates the new entry.
	d := newLoginAttempts()
	for i := 0; i < maxTrackedLoginNames; i++ {
		d.entries[fmt.Sprintf("user-%d", i)] = &loginAttempt{last: now}
	}
	locked, _, left := d.fail("new-user", now)
	if locked || left != loginMaxFailures-1 {
		t.Errorf("fail(full, evictable) = (locked %v, left %d)", locked, left)
	}
	if _, ok := d.entries["new-user"]; !ok {
		t.Error("fail did not create an entry after eviction")
	}

	// fail refuses to grow a map full of active locks.
	e := newLoginAttempts()
	for i := 0; i < maxTrackedLoginNames; i++ {
		e.entries[fmt.Sprintf("locked-%d", i)] = &loginAttempt{lockedUntil: now.Add(time.Hour), last: now}
	}
	locked, retry, left := e.fail("new-user", now)
	if locked || retry != 0 || left != loginMaxFailures-1 {
		t.Errorf("fail(full, locked) = (locked %v, retry %d, left %d)", locked, retry, left)
	}
	if _, ok := e.entries["new-user"]; ok {
		t.Error("fail grew a map full of active locks")
	}

	// A fifth failure locks the account.
	f := newLoginAttempts()
	for i := 0; i < loginMaxFailures-1; i++ {
		if locked, _, _ := f.fail("alice", now); locked {
			t.Fatalf("failure %d locked the account early", i+1)
		}
	}
	if locked, retry, _ := f.fail("alice", now); !locked || retry != int(loginLockDuration.Seconds()) {
		t.Errorf("fifth failure = (locked %v, retry %d)", locked, retry)
	}
}

func TestCoverageWriteSessionError(t *testing.T) {
	// No cookie: 401 through writeSessionError's default branch.
	st := newFakeStore()
	s := New(Config{Store: st, Log: io.Discard})
	rec := httptest.NewRecorder()
	s.handleMe(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/auth/me", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("me without a cookie = %d, want 401", rec.Code)
	}

	// A store failure: 503.
	st.setAuthErr(errors.New("synthetic store failure"))
	rec = httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/auth/me", nil)
	req.AddCookie(testSessionCookie())
	s.handleMe(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("me with a store failure = %d, want 503", rec.Code)
	}
}

// covManualLink builds a machineLink around a throwaway WebSocket connection.
func covManualLink(t *testing.T, s *Server, id int64, name string) *machineLink {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	conn, _, err := websocket.Dial(ctx, srv.URL, nil) //nolint:bodyclose // websocket.Dial owns the response body.
	if err != nil {
		cancel()
		t.Fatalf("dial manual link: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = conn.CloseNow()
	})
	return &machineLink{
		srv:      s,
		hub:      s.relay,
		conn:     conn,
		ctx:      ctx,
		cancel:   cancel,
		id:       id,
		name:     name,
		streams:  make(map[uint32]*relayStream),
		lastRecv: time.Now(),
	}
}

func TestCoverageReadLoopErrors(t *testing.T) {
	// Each case sends one frame that readLoop must reject; the link then
	// closes, so the client's next read fails.
	cases := map[string]func(t *testing.T, conn *websocket.Conn){
		"non-binary": func(t *testing.T, conn *websocket.Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := conn.Write(ctx, websocket.MessageText, []byte("text")); err != nil {
				t.Fatalf("write text frame: %v", err)
			}
		},
		"malformed frame": func(t *testing.T, conn *websocket.Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := conn.Write(ctx, websocket.MessageBinary, []byte{0x7f, 0, 0, 0, 0}); err != nil {
				t.Fatalf("write malformed frame: %v", err)
			}
		},
		"bad hello version": func(t *testing.T, conn *websocket.Conn) {
			sendLink(t, conn, termrelay.TypeHello, 0, mustMarshal(t, termrelay.Hello{Version: 99}))
		},
		"bad hello json": func(t *testing.T, conn *websocket.Conn) {
			sendLink(t, conn, termrelay.TypeHello, 0, []byte("not json"))
		},
		"bad sessions json": func(t *testing.T, conn *websocket.Conn) {
			sendLink(t, conn, termrelay.TypeSessions, 0, []byte("not json"))
		},
		"bad open failed json": func(t *testing.T, conn *websocket.Conn) {
			sendLink(t, conn, termrelay.TypeOpenFailed, 1, []byte("not json"))
		},
		"unexpected frame": func(t *testing.T, conn *websocket.Conn) {
			sendLink(t, conn, termrelay.TypeResize, 1, mustMarshal(t, termrelay.Resize{Cols: 1, Rows: 1}))
		},
	}
	for name, send := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := newRelayTestServer(t, io.Discard)
			conn := dialRelay(t, srv, testMachineToken)
			send(t, conn)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for {
				if _, _, err := conn.Read(ctx); err != nil {
					return
				}
			}
		})
	}
}

func TestCoverageKeepalive(t *testing.T) {
	oldPing, oldDead := relayPingInterval, relayDeadAfter
	t.Cleanup(func() { relayPingInterval, relayDeadAfter = oldPing, oldDead })

	t.Run("timeout", func(t *testing.T) {
		relayPingInterval = 5 * time.Millisecond
		relayDeadAfter = time.Millisecond
		s := New(Config{Store: newFakeStore(), Log: io.Discard})
		link := covManualLink(t, s, 1, "m")
		done := make(chan struct{})
		go func() {
			link.keepalive()
			close(done)
		}()
		select {
		case <-link.ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("keepalive did not close an unresponsive link")
		}
		<-done
	})

	t.Run("write failure", func(t *testing.T) {
		relayPingInterval = 5 * time.Millisecond
		relayDeadAfter = time.Hour
		s := New(Config{Store: newFakeStore(), Log: io.Discard})
		link := covManualLink(t, s, 1, "m")
		_ = link.conn.CloseNow()
		done := make(chan struct{})
		go func() {
			link.keepalive()
			close(done)
		}()
		select {
		case <-link.ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("keepalive did not close after a failed ping write")
		}
		<-done
	})
}

func TestCoverageMonitorBranches(t *testing.T) {
	old := relayRevalidateInterval
	relayRevalidateInterval = 5 * time.Millisecond
	t.Cleanup(func() { relayRevalidateInterval = old })

	t.Run("store error continues", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), listMachinesErr: errors.New("synthetic")}
		s := New(Config{Store: st, Log: io.Discard})
		link := covManualLink(t, s, 1, "m")
		done := make(chan struct{})
		go func() {
			link.monitor()
			close(done)
		}()
		time.Sleep(30 * time.Millisecond)
		if link.ctx.Err() != nil {
			t.Error("monitor closed the link on a store error")
		}
		link.cancel()
		<-done
	})

	t.Run("revoked closes", func(t *testing.T) {
		st := newFakeStore()
		st.revokeMachine(testMachineName)
		s := New(Config{Store: st, Log: io.Discard})
		link := covManualLink(t, s, st.machineID(testMachineName), testMachineName)
		done := make(chan struct{})
		go func() {
			link.monitor()
			close(done)
		}()
		select {
		case <-link.ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("monitor did not close a revoked link")
		}
		<-done
	})

	t.Run("missing closes", func(t *testing.T) {
		st := newFakeStore()
		s := New(Config{Store: st, Log: io.Discard})
		link := covManualLink(t, s, 999999, "missing")
		done := make(chan struct{})
		go func() {
			link.monitor()
			close(done)
		}()
		select {
		case <-link.ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("monitor did not close a link whose machine disappeared")
		}
		<-done
	})

	t.Run("denied closes views", func(t *testing.T) {
		st := newFakeStore()
		s := New(Config{Store: st, Log: io.Discard})
		link := covManualLink(t, s, st.machineID(testMachineName), testMachineName)
		view := newRelayStream(link.hub, link, 1, relayTestSession, nil)
		link.streams[1] = view
		done := make(chan struct{})
		go func() {
			link.monitor()
			close(done)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			link.mu.Lock()
			n := len(link.streams)
			link.mu.Unlock()
			if n == 0 {
				link.cancel()
				<-done
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		link.cancel()
		<-done
		t.Fatal("monitor did not close views on a denied machine")
	})

	t.Run("allowed keeps link", func(t *testing.T) {
		st := newFakeStore()
		st.allowTerminal(testMachineName)
		s := New(Config{Store: st, Log: io.Discard})
		link := covManualLink(t, s, st.machineID(testMachineName), testMachineName)
		done := make(chan struct{})
		go func() {
			link.monitor()
			close(done)
		}()
		time.Sleep(30 * time.Millisecond)
		if link.ctx.Err() != nil {
			t.Error("monitor closed a link with terminal access allowed")
		}
		link.cancel()
		<-done
	})
}

func TestCoverageDeliverViews(t *testing.T) {
	s := New(Config{Store: newFakeStore(), Log: io.Discard})
	link := covManualLink(t, s, 1, "m")
	valid := mustMarshal(t, termrelay.Views{Views: 2})

	// Invalid payload is ignored.
	link.deliverViews(termrelay.Frame{Type: termrelay.TypeViews, Stream: 0, Payload: []byte("not json")})

	// A specific stream that is not registered is ignored.
	link.deliverViews(termrelay.Frame{Type: termrelay.TypeViews, Stream: 9, Payload: valid})

	// A registered stream receives the control frame.
	view := newRelayStream(link.hub, link, 1, relayTestSession, nil)
	link.streams[1] = view
	link.deliverViews(termrelay.Frame{Type: termrelay.TypeViews, Stream: 1, Payload: valid})
	view.mu.Lock()
	first := len(view.queue)
	view.mu.Unlock()
	if first != 1 {
		t.Errorf("specific stream queue = %d, want 1", first)
	}

	// Stream zero broadcasts to every view.
	link.deliverViews(termrelay.Frame{Type: termrelay.TypeViews, Stream: 0, Payload: valid})
	view.mu.Lock()
	second := len(view.queue)
	view.mu.Unlock()
	if second != 2 {
		t.Errorf("broadcast queue = %d, want 2", second)
	}
}

func TestCoverageCloseStreamAndEndWithClose(t *testing.T) {
	s := New(Config{Store: newFakeStore(), Log: io.Discard})
	link := covManualLink(t, s, 1, "m")

	// Unknown stream: no-op.
	link.closeStream(9)

	view := newRelayStream(link.hub, link, 1, relayTestSession, nil)
	link.streams[1] = view
	link.closeStream(1)
	if link.stream(1) != nil {
		t.Error("closeStream did not remove the view")
	}
	view.mu.Lock()
	queued := len(view.queue)
	ended := view.ended
	view.mu.Unlock()
	if queued != 1 || !ended {
		t.Errorf("close frame queue = %d, ended = %v, want 1 and true", queued, ended)
	}

	// endWithClose on a closed view is a no-op.
	view.closeOnce.Do(func() {
		view.mu.Lock()
		view.closed = true
		view.mu.Unlock()
	})
	view.endWithClose()
}

func TestCoverageMachineTerminalAllowed(t *testing.T) {
	ctx := context.Background()

	t.Run("store error", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), machineByNameErr: errors.New("synthetic")}
		s := New(Config{Store: st, Log: io.Discard})
		if _, _, err := s.machineTerminalAllowed(ctx, "m"); err == nil {
			t.Error("machineTerminalAllowed(store error) returned no error")
		}
	})
	t.Run("revoked", func(t *testing.T) {
		st := newFakeStore()
		st.revokeMachine(testMachineName)
		s := New(Config{Store: st, Log: io.Discard})
		allowed, found, err := s.machineTerminalAllowed(ctx, testMachineName)
		if err != nil || !found || allowed {
			t.Errorf("machineTerminalAllowed(revoked) = (%v, %v, %v)", allowed, found, err)
		}
	})
	t.Run("allowed", func(t *testing.T) {
		st := newFakeStore()
		st.allowTerminal(testMachineName)
		s := New(Config{Store: st, Log: io.Discard})
		allowed, found, err := s.machineTerminalAllowed(ctx, testMachineName)
		if err != nil || !found || !allowed {
			t.Errorf("machineTerminalAllowed(allowed) = (%v, %v, %v)", allowed, found, err)
		}
	})
	t.Run("not found", func(t *testing.T) {
		s := New(Config{Store: newFakeStore(), Log: io.Discard})
		allowed, found, err := s.machineTerminalAllowed(ctx, "unknown")
		if err != nil || found || allowed {
			t.Errorf("machineTerminalAllowed(missing) = (%v, %v, %v)", allowed, found, err)
		}
	})
}

func TestCoverageNormalizeOpenError(t *testing.T) {
	for _, code := range []string{"not_found", "denied", "failed"} {
		if got := normalizeOpenError(code); got != code {
			t.Errorf("normalizeOpenError(%q) = %q", code, got)
		}
	}
	if got := normalizeOpenError("anything-else"); got != "failed" {
		t.Errorf("normalizeOpenError(unknown) = %q, want failed", got)
	}
}

func TestCoverageParseSizeQuery(t *testing.T) {
	info := termrelay.SessionInfo{Cols: 100, Rows: 40}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/terminal/m/s", nil)
	if cols, rows := parseSizeQuery(req, info); cols != 100 || rows != 40 {
		t.Errorf("parseSizeQuery(defaults) = (%d, %d), want 100x40", cols, rows)
	}

	req = httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/terminal/m/s?cols=120&rows=50", nil)
	if cols, rows := parseSizeQuery(req, info); cols != 120 || rows != 50 {
		t.Errorf("parseSizeQuery(valid) = (%d, %d), want 120x50", cols, rows)
	}

	req = httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/terminal/m/s?cols=nope&rows=0", nil)
	if cols, rows := parseSizeQuery(req, info); cols != 100 || rows != 40 {
		t.Errorf("parseSizeQuery(invalid) = (%d, %d), want the announced size", cols, rows)
	}

	req = httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/terminal/m/s?cols=99999&rows=70000", nil)
	if cols, rows := parseSizeQuery(req, info); cols != 100 || rows != 40 {
		t.Errorf("parseSizeQuery(out of range) = (%d, %d), want the announced size", cols, rows)
	}

	// A session with no announced size falls back to the defaults.
	req = httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/terminal/m/s", nil)
	if cols, rows := parseSizeQuery(req, termrelay.SessionInfo{}); cols != relayDefaultCols || rows != relayDefaultRows {
		t.Errorf("parseSizeQuery(no info) = (%d, %d), want %dx%d", cols, rows, relayDefaultCols, relayDefaultRows)
	}
}

func TestCoverageHandleTerminalErrors(t *testing.T) {
	terminal := func(t *testing.T, st Store, path string) int {
		t.Helper()
		s := New(Config{Store: st, Log: io.Discard})
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
		req.AddCookie(testSessionCookie())
		req.Header.Set("Origin", "http://example.com")
		rec := httptest.NewRecorder()
		s.handleTerminal(rec, req)
		return rec.Code
	}

	t.Run("permission store error", func(t *testing.T) {
		st := &covStore{fakeStore: newFakeStore(), machineByNameErr: errors.New("synthetic")}
		if got := terminal(t, st, "/v1/terminal/m/s"); got != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", got)
		}
	})
	t.Run("machine not found", func(t *testing.T) {
		if got := terminal(t, newFakeStore(), "/v1/terminal/unknown/s"); got != http.StatusNotFound {
			t.Errorf("status = %d, want 404", got)
		}
	})
	t.Run("not allowed", func(t *testing.T) {
		if got := terminal(t, newFakeStore(), "/v1/terminal/"+testMachineName+"/"+relayTestSession); got != http.StatusForbidden {
			t.Errorf("status = %d, want 403", got)
		}
	})
	t.Run("handshake failure", func(t *testing.T) {
		st := newFakeStore()
		st.allowTerminal(testMachineName)
		s := New(Config{Store: st, Log: io.Discard})
		// A plain HTTP request (no Upgrade headers) makes websocket.Accept fail
		// after every access check has passed.
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/terminal/"+testMachineName+"/"+relayTestSession, nil)
		req.AddCookie(testSessionCookie())
		req.Header.Set("Origin", "http://example.com")
		rec := httptest.NewRecorder()
		s.handleTerminal(rec, req)
		if rec.Code != http.StatusUpgradeRequired {
			t.Errorf("status = %d, want the handshake 426", rec.Code)
		}
	})
}

func TestCoverageTerminalOpenFailed(t *testing.T) {
	srv, st := newRelayTestServer(t, io.Discard)
	st.allowTerminal(testMachineName)

	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	browser, resp, err := dialBrowser(t, srv, testMachineName, relayTestSession, relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial browser: %v (status %d)", err, status)
	}
	open := readLink(t, link)
	if open.Type != termrelay.TypeOpen {
		t.Fatalf("link frame = 0x%02x, want open", open.Type)
	}
	sendLink(t, link, termrelay.TypeOpenFailed, open.Stream, mustMarshal(t, termrelay.OpenFailed{Error: "denied"}))

	fr := readBrowser(t, browser)
	if fr.Type != termrelay.TypeError {
		t.Fatalf("browser frame = 0x%02x, want error", fr.Type)
	}
	var failure termrelay.Error
	if err := json.Unmarshal(fr.Payload, &failure); err != nil {
		t.Fatalf("decode error frame: %v", err)
	}
	if failure.Error != "denied" {
		t.Errorf("error = %q, want denied", failure.Error)
	}
}

func TestCoverageNewHTTPServerNilErrorLog(t *testing.T) {
	srv := NewHTTPServer("127.0.0.1:0", New(Config{Store: newFakeStore()}), nil)
	if srv.ErrorLog == nil {
		t.Error("NewHTTPServer(nil) left ErrorLog nil")
	}
}
