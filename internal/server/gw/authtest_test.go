package gw

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

// testGatewayMachineToken is generated at run time, never stored as a fixture.
var testGatewayMachineToken = func() string {
	token, _, err := store.NewMachineToken()
	if err != nil {
		panic("generate test gateway machine token: " + err.Error())
	}
	return token
}()

var testGatewayMachine = store.Machine{ID: 42, Name: "laptop", Machine: "laptop"}

// fakeTokenLookup is an in-memory TokenLookup for gateway tests.
type fakeTokenLookup struct {
	mu       sync.Mutex
	machines map[string]store.Machine
	err      error
	calls    int
}

func newTestTokenLookup() *fakeTokenLookup {
	f := &fakeTokenLookup{machines: make(map[string]store.Machine)}
	f.addToken(testGatewayMachineToken, testGatewayMachine)
	return f
}

func (f *fakeTokenLookup) addToken(token string, machine store.Machine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.machines == nil {
		f.machines = make(map[string]store.Machine)
	}
	f.machines[string(store.HashToken(token))] = machine
}

func (f *fakeTokenLookup) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// revokeToken marks the machine for token revoked in the fake store, as the
// hub CLI or admin handler would.
func (f *fakeTokenLookup) revokeToken(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := string(store.HashToken(token))
	m, ok := f.machines[key]
	if !ok || m.RevokedAt != nil {
		return
	}
	now := time.Now()
	m.RevokedAt = &now
	f.machines[key] = m
}

// removeToken deletes the machine row for token from the fake store.
func (f *fakeTokenLookup) removeToken(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.machines, string(store.HashToken(token)))
}

func (f *fakeTokenLookup) MachineByTokenHash(_ context.Context, tokenHash []byte) (store.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return store.Machine{}, f.err
	}
	m, ok := f.machines[string(tokenHash)]
	if !ok {
		return store.Machine{}, store.ErrMachineNotFound
	}
	if m.RevokedAt != nil {
		return store.Machine{}, store.ErrMachineRevoked
	}
	return m, nil
}

// machineTokenTransport adds the test machine token to requests that do not
// already carry one, so recording tests exercise the authenticated path.
type machineTokenTransport struct {
	base http.RoundTripper
}

func (t machineTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get(MachineTokenHeader) == "" {
		clone := req.Clone(req.Context())
		clone.Header.Set(MachineTokenHeader, testGatewayMachineToken)
		return t.base.RoundTrip(clone)
	}
	return t.base.RoundTrip(req)
}

// testClientNoToken is a client that never adds the machine token header.
func testClientNoToken() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableCompression: true}}
}
