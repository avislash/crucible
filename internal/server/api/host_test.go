package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// serveWithHost runs one request through the handler with a chosen Host header.
// It bypasses a real listener so the Host can be set to any value, including a
// name a client could not normally connect through.
func serveWithHost(t *testing.T, handler http.Handler, method, path, host string, body []byte) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, reader)
	req.Host = host
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestHostCheckAcceptsLoopbackAndConfiguredHosts(t *testing.T) {
	fake := newFakeStore()
	handler := New(Config{
		Store:        fake,
		Log:          io.Discard,
		AllowedHosts: []string{"hub.example", "other.example:8443"},
	})

	for _, host := range []string{
		"localhost",
		"localhost:8800",
		"127.0.0.1",
		"127.0.0.1:8800",
		"[::1]",
		"[::1]:8800",
		"hub.example",
		"hub.example:8800",
		"HUB.EXAMPLE:9000",
		"hub.example.",
		"other.example",
		"other.example:8443",
	} {
		t.Run(host, func(t *testing.T) {
			status, body := serveWithHost(t, handler, http.MethodGet, "/healthz", host, nil)
			if status != http.StatusOK || body != "ok" {
				t.Errorf("Host %q: status = %d body = %q, want 200 ok", host, status, body)
			}
		})
	}
}

func TestHostCheckRejectsOtherHostsBeforeRouting(t *testing.T) {
	fake := newFakeStore()
	handler := New(Config{Store: fake, Log: io.Discard, AllowedHosts: []string{"hub.example"}})

	badHosts := []string{
		"",
		"evil.example",
		"evil.example:8800",
		"127.0.0.1.evil.example",
		"localhost.evil.example",
		"0.0.0.0:8800",
		"10.0.0.1:8800",
	}
	requests := []struct {
		method, path string
		body         []byte
	}{
		{http.MethodGet, "/healthz", nil},
		{http.MethodPost, "/v1/events", []byte(`{"events":[]}`)},
		{http.MethodPost, "/v1/pair", []byte(`{"name":"laptop","machine":"laptop"}`)},
		{http.MethodGet, "/v1/stream", nil},
		{http.MethodPost, "/v1/auth/login", []byte(`{}`)},
		{http.MethodGet, "/nope", nil},
	}
	for _, host := range badHosts {
		for _, req := range requests {
			t.Run(host+" "+req.method+" "+req.path, func(t *testing.T) {
				status, body := serveWithHost(t, handler, req.method, req.path, host, req.body)
				if status != http.StatusMisdirectedRequest {
					t.Errorf("status = %d, want 421", status)
				}
				if body != "misdirected request" {
					t.Errorf("body = %q, want the fixed 421 body", body)
				}
			})
		}
	}

	if got := fake.insertCount(); got != 0 {
		t.Errorf("store InsertEvents was called %d times for a rejected Host", got)
	}
	fake.mu.Lock()
	pairs := len(fake.pairRequests)
	fake.mu.Unlock()
	if pairs != 0 {
		t.Errorf("store has %d pair requests after rejected Hosts, want 0", pairs)
	}
}

// TestHostCheckStopsDNSRebinding proves the Host check runs before the stream's
// Origin rule: a rebound name whose Origin matches its own Host would otherwise
// pass originAllowed.
func TestHostCheckStopsDNSRebinding(t *testing.T) {
	fake := newFakeStore()
	handler := New(Config{Store: fake, Log: io.Discard})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/stream", nil)
	req.Host = "rebound.example"
	req.Header.Set("Origin", "http://rebound.example")
	req.Header.Set("Cookie", sessionCookieName+"="+testSessionToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusMisdirectedRequest {
		t.Errorf("status = %d, want 421", rec.Code)
	}
	if rec.Body.String() != "misdirected request" {
		t.Errorf("body = %q, want the fixed 421 body", rec.Body.String())
	}
}
