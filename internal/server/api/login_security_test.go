package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type loginResult struct {
	status     int
	body       []byte
	retryAfter string
	err        error
}

func doLogin(client *http.Client, baseURL, username, password string) loginResult {
	body := loginBody(username, password, false)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/auth/login", strings.NewReader(body))
	if err != nil {
		return loginResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return loginResult{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return loginResult{err: err}
	}
	return loginResult{status: resp.StatusCode, body: data, retryAfter: resp.Header.Get("Retry-After")}
}

func TestLoginParallelWrongGuessesLockAccount(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	handler := New(Config{
		Store: fake,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	})
	// Fast verification so the test exercises the lock state machine, not PBKDF2.
	handler.verifyPassword = func(password, _ string) (bool, error) {
		return password == testAdminPassword, nil
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	const attempts = 20
	start := make(chan struct{})
	results := make(chan loginResult, attempts)
	for i := 0; i < attempts; i++ {
		go func() {
			<-start
			results <- doLogin(srv.Client(), srv.URL, testAdminUser, "wrong-password")
		}()
	}
	close(start)

	unauthorized, locked := 0, 0
	for i := 0; i < attempts; i++ {
		r := <-results
		if r.err != nil {
			t.Fatalf("parallel login %d: %v", i, r.err)
		}
		switch r.status {
		case http.StatusUnauthorized:
			unauthorized++
		case http.StatusTooManyRequests:
			locked++
		default:
			t.Errorf("parallel login %d status = %d, want 401 or 429", i, r.status)
		}
	}
	if unauthorized != loginMaxFailures-1 {
		t.Errorf("unauthorized responses = %d, want %d", unauthorized, loginMaxFailures-1)
	}
	if locked != attempts-(loginMaxFailures-1) {
		t.Errorf("locked responses = %d, want %d", locked, attempts-(loginMaxFailures-1))
	}

	// A correct password inside the lock window is refused with the lock body.
	correct := doLogin(srv.Client(), srv.URL, testAdminUser, testAdminPassword)
	if correct.err != nil {
		t.Fatalf("locked correct login: %v", correct.err)
	}
	if correct.status != http.StatusTooManyRequests {
		t.Fatalf("correct login inside lock window status = %d, want 429; body = %q", correct.status, correct.body)
	}
	var reply lockedLoginResponse
	if err := json.Unmarshal(correct.body, &reply); err != nil {
		t.Fatalf("decode locked body %q: %v", correct.body, err)
	}
	if reply.Error != "locked" || reply.RetryAfterS != int(loginLockDuration.Seconds()) {
		t.Errorf("locked body = %+v, want locked with %d seconds", reply, int(loginLockDuration.Seconds()))
	}
}

func TestLoginBodyAndUsernameCaps(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	// A body over 4 KiB is refused with 413 before parsing.
	oversized := strings.Repeat(" ", int(loginMaxBodyBytes)+1)
	status, _, body := postLogin(t, srv.Client(), srv.URL, oversized)
	if status != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized login body status = %d, want 413; body = %q", status, body)
	}

	// Exactly 4 KiB is accepted by the cap (trailing whitespace is valid JSON).
	base := loginBody("nobody", "x", false)
	if int64(len(base)) < loginMaxBodyBytes {
		atLimit := base + strings.Repeat(" ", int(loginMaxBodyBytes)-len(base))
		status, _, body = postLogin(t, srv.Client(), srv.URL, atLimit)
		if status != http.StatusUnauthorized {
			t.Errorf("at-limit login body status = %d, want 401; body = %q", status, body)
		}
	}

	// A username over 128 bytes is refused with 400.
	longName := strings.Repeat("a", loginMaxUsernameBytes+1)
	status, _, body = postLogin(t, srv.Client(), srv.URL, loginBody(longName, "x", false))
	if status != http.StatusBadRequest {
		t.Errorf("oversized username status = %d, want 400; body = %q", status, body)
	}

	// Exactly 128 bytes is allowed through to authentication.
	exactName := strings.Repeat("a", loginMaxUsernameBytes)
	status, _, body = postLogin(t, srv.Client(), srv.URL, loginBody(exactName, "x", false))
	if status != http.StatusUnauthorized {
		t.Errorf("128-byte username status = %d, want 401; body = %q", status, body)
	}
}

func TestLoginConcurrentVerificationLimit(t *testing.T) {
	fake := newFakeStore()
	handler := New(Config{Store: fake, Log: io.Discard})
	entered := make(chan struct{}, loginMaxConcurrentVerifications+2)
	release := make(chan struct{})
	handler.verifyPassword = func(_, _ string) (bool, error) {
		entered <- struct{}{}
		<-release
		return false, nil
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	const requests = loginMaxConcurrentVerifications + 1
	results := make(chan loginResult, requests)
	for i := 0; i < requests; i++ {
		go func(i int) {
			results <- doLogin(srv.Client(), srv.URL, fmt.Sprintf("user-%d", i), "password")
		}(i)
	}
	for i := 0; i < loginMaxConcurrentVerifications; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d verifications started, want %d", i, loginMaxConcurrentVerifications)
		}
	}

	var limited *loginResult
	deadline := time.After(3 * time.Second)
	for limited == nil {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("concurrent login: %v", r.err)
			}
			if r.status != http.StatusTooManyRequests {
				close(release)
				t.Fatalf("excess login status = %d, want 429; body = %q", r.status, r.body)
			}
			rr := r
			limited = &rr
		case <-deadline:
			close(release)
			t.Fatal("the excess login was not answered while verifications were in flight")
		}
	}
	if limited.retryAfter != "1" {
		t.Errorf("excess login Retry-After = %q, want 1", limited.retryAfter)
	}
	close(release)

	remaining := 0
	for remaining < loginMaxConcurrentVerifications {
		r := <-results
		if r.err != nil {
			t.Fatalf("waiting login: %v", r.err)
		}
		if r.status != http.StatusUnauthorized {
			t.Errorf("in-flight login status = %d, want 401; body = %q", r.status, r.body)
		}
		remaining++
	}
	select {
	case <-entered:
		t.Errorf("more than %d verifications started concurrently", loginMaxConcurrentVerifications)
	default:
	}
}
