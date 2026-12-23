package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

func postPair(t *testing.T, client *http.Client, baseURL, name, machine string) (int, pairCreateResponse) {
	t.Helper()
	body, err := json.Marshal(pairCreateRequest{Name: name, Machine: machine})
	if err != nil {
		t.Fatalf("encode pair request: %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/pair", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build pair request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/pair: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read pair response: %v", err)
	}
	var reply pairCreateResponse
	if resp.StatusCode == http.StatusCreated {
		if err := json.Unmarshal(data, &reply); err != nil {
			t.Fatalf("decode pair response %q: %v", data, err)
		}
	}
	return resp.StatusCode, reply
}

func pollPair(t *testing.T, client *http.Client, baseURL, id, secret string) (int, pairPollResponse) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/v1/pair/"+id, nil)
	if err != nil {
		t.Fatalf("build pair poll: %v", err)
	}
	req.Header.Set("Authorization", "Pair "+secret)
	return doPairPoll(t, client, req)
}

func doPairPoll(t *testing.T, client *http.Client, req *http.Request) (int, pairPollResponse) {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET pair poll: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read pair poll response: %v", err)
	}
	var reply pairPollResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(data, &reply); err != nil {
			t.Fatalf("decode pair poll response %q: %v", data, err)
		}
	}
	return resp.StatusCode, reply
}

func TestPairCreateReturnsRequest(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	logOut := &syncBuffer{}
	srv := httptest.NewServer(New(Config{Store: fake, Log: logOut, Now: func() time.Time { return now }}))
	t.Cleanup(srv.Close)

	status, reply := postPair(t, srv.Client(), srv.URL, "laptop", "laptop")
	if status != http.StatusCreated {
		t.Fatalf("status = %d, want 201", status)
	}
	if reply.ID == "" {
		t.Error("id is empty")
	}
	if normalized, ok := store.NormalizePairCode(reply.Code); !ok || normalized != reply.Code {
		t.Errorf("code = %q, want a normalized XXX-XXX code", reply.Code)
	}
	if reply.Secret == "" {
		t.Error("secret is empty")
	}
	wantExpiry := now.Add(store.PairRequestTTL).UTC().Format(time.RFC3339)
	if reply.ExpiresAt != wantExpiry {
		t.Errorf("expires_at = %q, want %q", reply.ExpiresAt, wantExpiry)
	}

	fake.mu.Lock()
	pr, ok := fake.pairRequests[reply.ID]
	fake.mu.Unlock()
	if !ok {
		t.Fatalf("store has no request %q", reply.ID)
	}
	if pr.req.Name != "laptop" || pr.req.Machine != "laptop" || pr.req.Code != reply.Code {
		t.Errorf("stored request = %+v, want name/machine laptop and code %q", pr.req, reply.Code)
	}
	if !bytes.Equal(pr.req.SecretHash, store.HashSecret(reply.Secret)) {
		t.Error("stored secret hash does not match the returned secret")
	}
	if !strings.Contains(logOut.String(), "pair request created") {
		t.Errorf("logs = %q, want a pair request created line", logOut.String())
	}
}

func TestPairCreateValidatesNameAndMachine(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	tooLong := strings.Repeat("a", 65)
	cases := []struct {
		name, machine string
	}{
		{"", "laptop"},
		{tooLong, "laptop"},
		{"bad name", "laptop"},
		{"laptop", ""},
		{"laptop", tooLong},
		{"laptop", "bad/machine"},
		{"laptop", "bad!machine"},
	}
	for _, tc := range cases {
		status, _ := postPair(t, srv.Client(), srv.URL, tc.name, tc.machine)
		if status != http.StatusBadRequest {
			t.Errorf("name=%q machine=%q status = %d, want 400", tc.name, tc.machine, status)
		}
	}
}

func TestPairCreateTooManyPending(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	fake.fillPending(store.MaxPendingPairRequests, now)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	status, _ := postPair(t, srv.Client(), srv.URL, "laptop", "laptop")
	if status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", status)
	}
}

func TestPairPollLifecycle(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard, Now: func() time.Time { return now }}))
	t.Cleanup(srv.Close)

	_, created := postPair(t, srv.Client(), srv.URL, "laptop", "laptop")

	// Pending.
	status, reply := pollPair(t, srv.Client(), srv.URL, created.ID, created.Secret)
	if status != http.StatusOK || reply.Status != "pending" {
		t.Fatalf("pending poll = %d %q, want 200 pending", status, reply.Status)
	}

	// Wrong secret and unknown id are indistinguishable 404s.
	if status, _ := pollPair(t, srv.Client(), srv.URL, created.ID, "wrong-secret"); status != http.StatusNotFound {
		t.Errorf("wrong secret status = %d, want 404", status)
	}
	if status, _ := pollPair(t, srv.Client(), srv.URL, "no-such-id", created.Secret); status != http.StatusNotFound {
		t.Errorf("unknown id status = %d, want 404", status)
	}

	// Approve, then the first poll returns the token.
	fake.approvePair(created.ID, now.Add(time.Minute), "Laptop Display")
	status, reply = pollPair(t, srv.Client(), srv.URL, created.ID, created.Secret)
	if status != http.StatusOK {
		t.Fatalf("approved poll status = %d, want 200", status)
	}
	if reply.Status != "approved" {
		t.Fatalf("approved poll status field = %q, want approved", reply.Status)
	}
	if reply.Token != fake.pollToken {
		t.Errorf("token = %q, want %q", reply.Token, fake.pollToken)
	}
	if reply.Name != "Laptop Display" {
		t.Errorf("name = %q, want %q", reply.Name, "Laptop Display")
	}

	// The token is returned exactly once.
	if status, _ := pollPair(t, srv.Client(), srv.URL, created.ID, created.Secret); status != http.StatusNotFound {
		t.Errorf("second poll status = %d, want 404", status)
	}

	// A denied request reports denied, not 404.
	_, denied := postPair(t, srv.Client(), srv.URL, "desktop", "desktop")
	fake.denyPair(denied.ID, now.Add(2*time.Minute))
	status, reply = pollPair(t, srv.Client(), srv.URL, denied.ID, denied.Secret)
	if status != http.StatusOK || reply.Status != "denied" {
		t.Fatalf("denied poll = %d %q, want 200 denied", status, reply.Status)
	}
}

func TestPairPollNameAlreadyTaken(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard, Now: func() time.Time { return now }}))
	t.Cleanup(srv.Close)

	// The fake store already has a machine named "default-machine". Approval
	// normally rejects a taken name, so this exercises only the defensive 409
	// path at collection.
	_, created := postPair(t, srv.Client(), srv.URL, testMachineName, "laptop")
	fake.approvePair(created.ID, now.Add(time.Minute), "")
	status, _ := pollPair(t, srv.Client(), srv.URL, created.ID, created.Secret)
	if status != http.StatusConflict {
		t.Fatalf("status = %d, want 409 for an already-paired name", status)
	}
}

func TestPairPollExpiredAndMissingCredentials(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard, Now: func() time.Time { return now }}))
	t.Cleanup(srv.Close)

	id, err := store.NewPairRequestID()
	if err != nil {
		t.Fatalf("NewPairRequestID: %v", err)
	}
	code, err := store.NewPairCode()
	if err != nil {
		t.Fatalf("NewPairCode: %v", err)
	}
	secret, secretHash, err := store.NewPairSecret()
	if err != nil {
		t.Fatalf("NewPairSecret: %v", err)
	}
	// Create an already-expired request directly in the fake.
	if err := fake.CreatePairRequest(context.Background(), store.NewPairRequest{
		ID:         id,
		Code:       code,
		Name:       "laptop",
		Machine:    "laptop",
		SecretHash: secretHash,
		CreatedAt:  now.Add(-time.Hour),
		ExpiresAt:  now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreatePairRequest: %v", err)
	}
	if status, _ := pollPair(t, srv.Client(), srv.URL, id, secret); status != http.StatusNotFound {
		t.Errorf("expired poll status = %d, want 404", status)
	}

	// Missing, wrong-scheme and empty credentials are 404, not 401.
	for _, header := range []string{"", "Basic x", "Pair", "Pair "} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/pair/"+id, nil)
		if err != nil {
			t.Fatalf("build poll: %v", err)
		}
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		if status, _ := doPairPoll(t, srv.Client(), req); status != http.StatusNotFound {
			t.Errorf("authorization %q status = %d, want 404", header, status)
		}
	}
}

func TestPairSecretsNeverAppearInLogs(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	logOut := &syncBuffer{}
	srv := httptest.NewServer(New(Config{Store: fake, Log: logOut, Now: func() time.Time { return now }}))
	t.Cleanup(srv.Close)

	_, created := postPair(t, srv.Client(), srv.URL, "laptop", "laptop")
	logs := logOut.String()
	for label, value := range map[string]string{
		"code":   created.Code,
		"secret": created.Secret,
		"id":     created.ID,
	} {
		if value != "" && strings.Contains(logs, value) {
			t.Errorf("logs contain the pairing %s: %q", label, logs)
		}
	}

	fake.approvePair(created.ID, now.Add(time.Minute), "")
	_, reply := pollPair(t, srv.Client(), srv.URL, created.ID, created.Secret)
	if reply.Token == "" {
		t.Fatal("approved poll returned no token")
	}
	logs = logOut.String()
	if strings.Contains(logs, reply.Token) {
		t.Errorf("logs contain the machine token: %q", logs)
	}
	if !strings.Contains(logs, "pair request collected") {
		t.Errorf("logs = %q, want a pair request collected line", logs)
	}
}

func TestPairCreateBodyCap(t *testing.T) {
	fake := newFakeStore()
	srv := newTestServer(t, fake, io.Discard)

	valid := []byte(`{"name":"laptop","machine":"laptop"}`)
	// Pad with spaces to exactly the cap; JSON allows trailing whitespace.
	atCap := append(append([]byte(nil), valid...), bytes.Repeat([]byte(" "), int(pairMaxBodyBytes)-len(valid))...)
	if len(atCap) != int(pairMaxBodyBytes) {
		t.Fatalf("padded body is %d bytes, want %d", len(atCap), pairMaxBodyBytes)
	}

	post := func(body []byte) (int, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/pair", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("build pair request: %v", err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /v1/pair: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read pair response: %v", err)
		}
		return resp.StatusCode, data
	}

	if status, body := post(atCap); status != http.StatusCreated {
		t.Fatalf("body at the cap status = %d, want 201; body = %q", status, body)
	}
	fake.mu.Lock()
	created := len(fake.pairRequests)
	fake.mu.Unlock()
	if created != 1 {
		t.Fatalf("store has %d pair requests, want 1", created)
	}

	overCap := append(append([]byte(nil), atCap...), ' ')
	status, body := post(overCap)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("body over the cap status = %d, want 413; body = %q", status, body)
	}
	if string(body) != "request too large" {
		t.Errorf("body = %q, want %q", body, "request too large")
	}
	fake.mu.Lock()
	after := len(fake.pairRequests)
	fake.mu.Unlock()
	if after != created {
		t.Errorf("store has %d pair requests after an oversized body, want %d", after, created)
	}
}
