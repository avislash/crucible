package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/server/store"
	"github.com/avislash/crucible/internal/termrelay"
)

func TestTerminalOpenTimeoutTellsMachineClose(t *testing.T) {
	old := relayOpenTimeout
	relayOpenTimeout = 50 * time.Millisecond
	t.Cleanup(func() { relayOpenTimeout = old })

	srv, st := newRelayTestServer(t, nil)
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
	defer func() { _ = browser.CloseNow() }()
	open := readLink(t, link)
	if open.Type != termrelay.TypeOpen {
		t.Fatalf("link frame = 0x%02x, want open", open.Type)
	}

	closeFrame := readLink(t, link)
	if closeFrame.Type != termrelay.TypeClose || closeFrame.Stream != open.Stream {
		t.Fatalf("machine close after timeout = %+v, want close on stream %d", closeFrame, open.Stream)
	}
}

func TestTerminalLateOpenAnswerTellsMachineClose(t *testing.T) {
	old := relayOpenTimeout
	relayOpenTimeout = 50 * time.Millisecond
	t.Cleanup(func() { relayOpenTimeout = old })

	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	browser, _, err := dialBrowser(t, srv, testMachineName, relayTestSession, relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err != nil {
		t.Fatalf("dial browser: %v", err)
	}
	defer func() { _ = browser.CloseNow() }()
	open := readLink(t, link)
	if open.Type != termrelay.TypeOpen {
		t.Fatalf("link frame = 0x%02x, want open", open.Type)
	}
	// Wait for the hub's timeout close first.
	timeoutClose := readLink(t, link)
	if timeoutClose.Type != termrelay.TypeClose || timeoutClose.Stream != open.Stream {
		t.Fatalf("timeout close = %+v, want close on stream %d", timeoutClose, open.Stream)
	}

	// A late opened answer must be answered with another close.
	sendLink(t, link, termrelay.TypeOpened, open.Stream, nil)
	lateClose := readLink(t, link)
	if lateClose.Type != termrelay.TypeClose || lateClose.Stream != open.Stream {
		t.Fatalf("late-open close = %+v, want close on stream %d", lateClose, open.Stream)
	}
}

func TestTerminalDataForUnknownStreamTellsMachineClose(t *testing.T) {
	srv, _ := newRelayTestServer(t, nil)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	const unknownStream = 4242
	sendLink(t, link, termrelay.TypeData, unknownStream, []byte("orphan output"))
	fr := readLink(t, link)
	if fr.Type != termrelay.TypeClose || fr.Stream != unknownStream {
		t.Fatalf("answer to unknown stream data = %+v, want close on stream %d", fr, unknownStream)
	}
}

func TestRelayRefusesInternalMachineToken(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	internalToken := newTestMachineToken()
	addFakeMachine(st, "gateway", "hub", internalToken, true)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, srv.URL+"/v1/relay", &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the response body.
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + internalToken}},
	})
	if err == nil {
		t.Fatal("relay accepted an internal machine token")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %v, want 401", resp)
	}
}

func TestTerminalSessionIDLoggedSanitized(t *testing.T) {
	var logs lockedBuffer
	srv, st := newRelayTestServer(t, &logs)
	st.allowTerminal(testMachineName)

	const rawSession = "bad\nsession-id"
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, mustMarshal(t, termrelay.Hello{
		Version: termrelay.Version,
		Sessions: []termrelay.SessionInfo{{
			ID:        rawSession,
			Name:      "claude",
			Harness:   "claude",
			Cwd:       "/tmp/project",
			StartedAt: time.Now(),
			Cols:      80,
			Rows:      24,
		}},
	}))
	waitForTerminals(t, srv, rawSession, 0)

	browser, resp, err := dialBrowser(t, srv, testMachineName, url.PathEscape(rawSession), relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial browser: %v (status %d)", err, status)
	}
	defer func() { _ = browser.CloseNow() }()
	open := readLink(t, link)
	if open.Type != termrelay.TypeOpen {
		t.Fatalf("link frame = 0x%02x, want open", open.Type)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "bad?session-id") {
		if time.Now().After(deadline) {
			t.Fatalf("log = %q, want the sanitized session id", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if strings.Contains(logs.String(), rawSession) {
		t.Errorf("log contains the raw control-character session id: %q", logs.String())
	}
}

func logoutSession(t *testing.T, baseURL string, cookie *http.Cookie) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/auth/logout", nil)
	if err != nil {
		t.Fatalf("build logout request: %v", err)
	}
	req.AddCookie(cookie)
	req.Header.Set(csrfHeader, csrfValue)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204", resp.StatusCode)
	}
}

func TestStreamClosesAfterLogoutAndExpiry(t *testing.T) {
	old := relaySessionRecheckInterval
	relaySessionRecheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { relaySessionRecheckInterval = old })

	t.Run("logout", func(t *testing.T) {
		fake := newFakeStore()
		srv := httptest.NewServer(New(Config{Store: fake, Key: testAPIKey, Log: io.Discard}))
		t.Cleanup(srv.Close)

		conn := dialStream(t, srv, "", nil)
		logoutSession(t, srv.URL, relayTestCookie())

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, _, err := conn.Read(ctx); err == nil {
			t.Fatal("stream stayed open after logout")
		}
	})

	t.Run("session expiry", func(t *testing.T) {
		fake := newFakeStore()
		now := time.Now()
		fake.mu.Lock()
		session := fake.sessions[string(store.HashSessionToken(testSessionToken))]
		session.expiresAt = now.Add(time.Minute)
		fake.sessions[string(store.HashSessionToken(testSessionToken))] = session
		fake.mu.Unlock()
		var current atomic.Int64
		current.Store(now.UnixNano())
		srv := httptest.NewServer(New(Config{
			Store: fake,
			Key:   testAPIKey,
			Log:   io.Discard,
			Now:   func() time.Time { return time.Unix(0, current.Load()) },
		}))
		t.Cleanup(srv.Close)

		conn := dialStream(t, srv, "", nil)
		current.Store(now.Add(2 * time.Minute).UnixNano())

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, _, err := conn.Read(ctx); err == nil {
			t.Fatal("stream stayed open after session expiry")
		}
	})
}

func TestTerminalClosesAfterLogout(t *testing.T) {
	old := relaySessionRecheckInterval
	relaySessionRecheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { relaySessionRecheckInterval = old })

	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)
	browser, stream := attachView(t, srv, link, testMachineName, relayTestSession)

	logoutSession(t, srv.URL, relayTestCookie())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := browser.Read(ctx); err == nil {
		t.Fatal("terminal browser socket stayed open after logout")
	}
	fr := readLink(t, link)
	if fr.Type != termrelay.TypeClose || fr.Stream != stream {
		t.Errorf("machine frame after logout = %+v, want close on stream %d", fr, stream)
	}
}

func TestTerminalClosesAfterSessionExpiry(t *testing.T) {
	old := relaySessionRecheckInterval
	relaySessionRecheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { relaySessionRecheckInterval = old })

	fake := newFakeStore()
	now := time.Now()
	fake.mu.Lock()
	session := fake.sessions[string(store.HashSessionToken(testSessionToken))]
	session.expiresAt = now.Add(time.Minute)
	fake.sessions[string(store.HashSessionToken(testSessionToken))] = session
	fake.mu.Unlock()
	var current atomic.Int64
	current.Store(now.UnixNano())
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Log:   io.Discard,
		Now:   func() time.Time { return time.Unix(0, current.Load()) },
	}))
	t.Cleanup(srv.Close)
	fake.allowTerminal(testMachineName)

	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)
	browser, stream := attachView(t, srv, link, testMachineName, relayTestSession)

	current.Store(now.Add(2 * time.Minute).UnixNano())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := browser.Read(ctx); err == nil {
		t.Fatal("terminal browser socket stayed open after session expiry")
	}
	fr := readLink(t, link)
	if fr.Type != termrelay.TypeClose || fr.Stream != stream {
		t.Errorf("machine frame after expiry = %+v, want close on stream %d", fr, stream)
	}
}
