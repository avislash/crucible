package termrelay

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/clientcfg"
)

type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestRejectedTokenLoggedOnceAndRepairReconnects(t *testing.T) {
	runtimeDir := t.TempDir()
	var attempts atomic.Int64
	connected := make(chan string, 4)
	var token atomic.Value
	token.Store("relay-old")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		auth := r.Header.Get("Authorization")
		if auth != "Bearer relay-new" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		fr, err := readRelay(conn)
		if err != nil || fr.Type != TypeHello {
			return
		}
		connected <- auth
	}))
	t.Cleanup(srv.Close)

	var log lockedLog
	client, err := New(Config{
		HubURL:         srv.URL,
		RuntimeDir:     runtimeDir,
		TokenSource:    func() (string, error) { return token.Load().(string), nil },
		Log:            &log,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		client.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("client.Run did not stop")
		}
	})

	deadline := time.Now().Add(5 * time.Second)
	for attempts.Load() < 3 || !strings.Contains(log.String(), clientcfg.RevokedTokenMessage) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for repeated 401s; attempts=%d log:\n%s", attempts.Load(), log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := strings.Count(log.String(), clientcfg.RevokedTokenMessage); n != 1 {
		t.Errorf("revoked line logged %d times over repeated 401s, want once:\n%s", n, log.String())
	}

	token.Store("relay-new")
	client.NotifyTokenChanged()
	select {
	case auth := <-connected:
		if auth != "Bearer relay-new" {
			t.Errorf("connected with %q, want the new token", auth)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("client did not reconnect after re-pair notification; log:\n%s", log.String())
	}
}

func TestDefaultMaxBackoffIsSixtySeconds(t *testing.T) {
	if DefaultMaxBackoff != 60*time.Second {
		t.Errorf("DefaultMaxBackoff = %v, want 60s", DefaultMaxBackoff)
	}
	c, err := New(Config{
		HubURL:      "http://127.0.0.1:8800",
		TokenSource: func() (string, error) { return "synthetic", nil },
		RuntimeDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.maxBackoff != 60*time.Second {
		t.Errorf("default maxBackoff = %v, want 60s", c.maxBackoff)
	}
}
