package outbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

func TestHTTPHubSendsBearerToken(t *testing.T) {
	var (
		gotAuth string
		gotBody struct {
			Events []event.Event `json:"events"`
		}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"acked": gotBody.Events[len(gotBody.Events)-1].ID,
		})
	}))
	defer srv.Close()

	hub, err := NewHTTPHubWithToken(srv.URL, 2*time.Second, "test-token-value")
	if err != nil {
		t.Fatalf("NewHTTPHubWithToken: %v", err)
	}
	ev := testEvent(time.Now(), event.KindPrompt, testSession, map[string]any{"prompt": "x"})
	acked, err := hub.Send(context.Background(), encodeEventsBody(t, []event.Event{ev}))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if gotAuth != "Bearer test-token-value" {
		t.Error("the hub did not receive the expected Authorization header")
	}
	if acked != ev.ID {
		t.Errorf("acked = %q, want %q", acked, ev.ID)
	}
}

func TestHTTPHubSetToken(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]string{"acked": "event-id"})
	}))
	defer srv.Close()

	hub, err := NewHTTPHub(srv.URL, 2*time.Second)
	if err != nil {
		t.Fatalf("NewHTTPHub: %v", err)
	}
	hub.SetToken("first-token")
	if _, err := hub.Send(context.Background(), []byte(`{"events":[]}`)); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if gotAuth != "Bearer first-token" {
		t.Error("the hub did not receive the first token")
	}

	hub.SetToken("")
	if _, err := hub.Send(context.Background(), []byte(`{"events":[]}`)); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if gotAuth != "" {
		t.Error("SetToken(\"\") did not remove the Authorization header")
	}
}

func TestParseHubAddress(t *testing.T) {
	cases := []struct {
		input         string
		wantCanonical string
		wantHost      string
	}{
		{"http://localhost:8800", "http://localhost:8800", "localhost:8800"},
		{"https://hub.example.com/base/", "https://hub.example.com/base", "hub.example.com"},
		{"http://127.0.0.1:8800/", "http://127.0.0.1:8800", "127.0.0.1:8800"},
	}
	for _, tc := range cases {
		canonical, host, err := ParseHubAddress(tc.input)
		if err != nil {
			t.Errorf("ParseHubAddress(%q): %v", tc.input, err)
			continue
		}
		if canonical != tc.wantCanonical || host != tc.wantHost {
			t.Errorf("ParseHubAddress(%q) = %q, %q; want %q, %q",
				tc.input, canonical, host, tc.wantCanonical, tc.wantHost)
		}
	}

	for _, bad := range []string{"", "http://example.com", "ftp://localhost", "localhost:8800"} {
		if _, _, err := ParseHubAddress(bad); err == nil {
			t.Errorf("ParseHubAddress(%q) accepted an unsafe or invalid address", bad)
		}
	}
}
