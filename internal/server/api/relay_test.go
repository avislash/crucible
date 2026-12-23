package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/server/store"
	"github.com/avislash/crucible/internal/termrelay"
)

const relayTestSession = "0123456789abcdef"

// lockedBuffer is a log sink safe for concurrent writers.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// SetMachineTerminal makes fakeStore satisfy the terminal permission endpoint.
// It changes the live machine with the given name; revoked rows are ignored.
func (f *fakeStore) SetMachineTerminal(_ context.Context, name string, allowed bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.liveMachineLocked(name)
	if m == nil {
		return store.ErrMachineNotFound
	}
	m.AllowedTerminal = allowed
	return nil
}

func (f *fakeStore) allowTerminal(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.liveMachineLocked(name); m != nil {
		m.AllowedTerminal = true
	}
}

func (f *fakeStore) terminalAllowed(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.liveMachineLocked(name)
	return m != nil && m.AllowedTerminal
}

func relayTestCookie() *http.Cookie {
	return &http.Cookie{Name: sessionCookieName, Value: testSessionToken} //nolint:gosec // request cookie in a test.
}

func relayTestOrigin(srv *httptest.Server) string {
	return srv.URL
}

func newRelayTestServer(t *testing.T, log io.Writer) (*httptest.Server, *fakeStore) {
	t.Helper()
	st := newFakeStore()
	if log == nil {
		log = io.Discard
	}
	srv := httptest.NewServer(New(Config{Store: st, Log: log}))
	t.Cleanup(srv.Close)
	return srv, st
}

func dialRelay(t *testing.T, srv *httptest.Server, token string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, srv.URL+"/v1/relay", &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the response body.
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial relay: %v (status %d)", err, status)
	}
	conn.SetReadLimit(int64(termrelay.MaxFramePayload + 5))
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func dialBrowser(t *testing.T, srv *httptest.Server, machine, session string, cookie *http.Cookie, origin string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	header := http.Header{}
	if cookie != nil {
		header.Set("Cookie", cookie.String())
	}
	if origin != "" {
		header.Set("Origin", origin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, srv.URL+"/v1/terminal/"+machine+"/"+session, &websocket.DialOptions{
		HTTPHeader: header,
	})
	if err == nil {
		conn.SetReadLimit(int64(termrelay.MaxFramePayload + 5))
		t.Cleanup(func() { _ = conn.CloseNow() })
	}
	return conn, resp, err
}

func sendLink(t *testing.T, conn *websocket.Conn, typ byte, stream uint32, payload []byte) {
	t.Helper()
	data, err := termrelay.EncodeFrame(termrelay.Frame{Type: typ, Stream: stream, Payload: payload})
	if err != nil {
		t.Fatalf("encode frame: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageBinary, data); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func readLink(t *testing.T, conn *websocket.Conn) termrelay.Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if typ != websocket.MessageBinary {
		t.Fatalf("message type = %v, want binary", typ)
	}
	fr, err := termrelay.DecodeFrame(data)
	if err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	return fr
}

func sendBrowser(t *testing.T, conn *websocket.Conn, typ byte, payload []byte) {
	t.Helper()
	sendLink(t, conn, typ, 0, payload)
}

func readBrowser(t *testing.T, conn *websocket.Conn) termrelay.Frame {
	t.Helper()
	return readLink(t, conn)
}

func helloPayload(sessionID string) []byte {
	data, err := json.Marshal(termrelay.Hello{
		Version: termrelay.Version,
		Sessions: []termrelay.SessionInfo{{
			ID:        sessionID,
			Name:      "claude",
			Harness:   "claude",
			Cwd:       "/tmp/project",
			StartedAt: time.Now(),
			Cols:      80,
			Rows:      24,
		}},
	})
	if err != nil {
		panic(err)
	}
	return data
}

func getTerminals(t *testing.T, srv *httptest.Server) []terminalEntry {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/terminals", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.AddCookie(relayTestCookie())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/terminals: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/terminals status = %d", resp.StatusCode)
	}
	var entries []terminalEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		t.Fatalf("decode terminals: %v", err)
	}
	return entries
}

func waitForTerminals(t *testing.T, srv *httptest.Server, sessionID string, views int) terminalEntry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, entry := range getTerminals(t, srv) {
			if entry.Session == sessionID && entry.Views == views {
				return entry
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s with %d view(s) never appeared in /v1/terminals", sessionID, views)
	return terminalEntry{}
}

func adminTerminal(t *testing.T, srv *httptest.Server, name string, allowed bool) *http.Response {
	t.Helper()
	body := fmt.Sprintf(`{"allowed":%t}`, allowed)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/admin/machines/"+name+"/terminal", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.AddCookie(relayTestCookie())
	req.Header.Set(csrfHeader, csrfValue)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST terminal: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func adminRevoke(t *testing.T, srv *httptest.Server, name string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/admin/machines/"+name+"/revoke", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.AddCookie(relayTestCookie())
	req.Header.Set(csrfHeader, csrfValue)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST revoke: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// attachView connects a browser and completes the open/opened handshake,
// returning the browser connection and the hub-chosen stream id.
func attachView(t *testing.T, srv *httptest.Server, link *websocket.Conn, machine, sessionID string) (*websocket.Conn, uint32) {
	t.Helper()
	browser, resp, err := dialBrowser(t, srv, machine, sessionID, relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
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
	sendLink(t, link, termrelay.TypeOpened, open.Stream, nil)
	return browser, open.Stream
}

func TestTerminalRelayEndToEnd(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)

	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	entry := waitForTerminals(t, srv, relayTestSession, 0)
	if entry.Machine != testMachineName || !entry.Allowed || entry.Name != "claude" || entry.Harness != "claude" || entry.Cwd != "/tmp/project" {
		t.Fatalf("terminal entry = %+v", entry)
	}

	browser, stream := attachView(t, srv, link, testMachineName, relayTestSession)

	// Browser input reaches the machine with the hub's stream id.
	sendBrowser(t, browser, termrelay.TypeData, []byte("ls\n"))
	input := readLink(t, link)
	if input.Type != termrelay.TypeData || input.Stream != stream || string(input.Payload) != "ls\n" {
		t.Fatalf("machine input = %+v, want data on stream %d", input, stream)
	}

	// Machine output reaches the browser on stream 0.
	sendLink(t, link, termrelay.TypeData, stream, []byte("output\r\n"))
	out := readBrowser(t, browser)
	if out.Type != termrelay.TypeData || out.Stream != 0 || string(out.Payload) != "output\r\n" {
		t.Fatalf("browser output = %+v", out)
	}

	// Resize is forwarded with the stream id.
	sendBrowser(t, browser, termrelay.TypeResize, mustMarshal(t, termrelay.Resize{Cols: 120, Rows: 40}))
	resize := readLink(t, link)
	if resize.Type != termrelay.TypeResize || resize.Stream != stream {
		t.Fatalf("machine resize = %+v", resize)
	}
	var rz termrelay.Resize
	if err := json.Unmarshal(resize.Payload, &rz); err != nil || rz.Cols != 120 || rz.Rows != 40 {
		t.Fatalf("resize payload = %s (%v)", resize.Payload, err)
	}

	// The view count is forwarded to the browser.
	sendLink(t, link, termrelay.TypeViews, stream, mustMarshal(t, termrelay.Views{Views: 2}))
	views := readBrowser(t, browser)
	if views.Type != termrelay.TypeViews {
		t.Fatalf("browser frame = 0x%02x, want views", views.Type)
	}

	// Closing the browser detaches the view and tells the machine.
	sendBrowser(t, browser, termrelay.TypeClose, nil)
	closeFrame := readLink(t, link)
	if closeFrame.Type != termrelay.TypeClose || closeFrame.Stream != stream {
		t.Fatalf("machine close = %+v", closeFrame)
	}
	waitForTerminals(t, srv, relayTestSession, 0)
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return data
}

func TestTerminalExitPropagates(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)

	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)
	browser, stream := attachView(t, srv, link, testMachineName, relayTestSession)

	code := 3
	sendLink(t, link, termrelay.TypeExit, stream, mustMarshal(t, termrelay.Exit{Code: &code}))

	exit := readBrowser(t, browser)
	if exit.Type != termrelay.TypeExit {
		t.Fatalf("browser frame = 0x%02x, want exit", exit.Type)
	}
	var got termrelay.Exit
	if err := json.Unmarshal(exit.Payload, &got); err != nil || got.Code == nil || *got.Code != 3 {
		t.Fatalf("exit payload = %s (%v)", exit.Payload, err)
	}
	closeFrame := readBrowser(t, browser)
	if closeFrame.Type != termrelay.TypeClose {
		t.Fatalf("browser frame = 0x%02x, want close", closeFrame.Type)
	}
	// The hub also tells the machine the view ended.
	machineClose := readLink(t, link)
	if machineClose.Type != termrelay.TypeClose || machineClose.Stream != stream {
		t.Fatalf("machine close = %+v", machineClose)
	}
}

func TestTerminalSecondViewAndViewsCount(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)

	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	first, stream1 := attachView(t, srv, link, testMachineName, relayTestSession)
	second, stream2 := attachView(t, srv, link, testMachineName, relayTestSession)
	if stream1 == stream2 {
		t.Fatalf("two views got the same stream id %d", stream1)
	}
	entry := waitForTerminals(t, srv, relayTestSession, 2)
	if entry.Views != 2 {
		t.Fatalf("views = %d, want 2", entry.Views)
	}

	sendBrowser(t, first, termrelay.TypeClose, nil)
	if fr := readLink(t, link); fr.Type != termrelay.TypeClose || fr.Stream != stream1 {
		t.Fatalf("first close = %+v", fr)
	}
	waitForTerminals(t, srv, relayTestSession, 1)
	_ = second
}

func TestTerminalRequiresPermission(t *testing.T) {
	srv, _ := newRelayTestServer(t, nil)
	// Terminal access is off by default.
	_, resp, err := dialBrowser(t, srv, testMachineName, relayTestSession, relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err == nil {
		t.Fatal("browser attach without permission succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %v, want 403", resp)
	}
}

// addSameNamePair registers a revoked and a live machine under the same name,
// in the requested insertion order, and returns the live machine's token.
func addSameNamePair(st *fakeStore, name string, revokedFirst bool) string {
	revokedToken := newTestMachineToken()
	liveToken := newTestMachineToken()
	if revokedFirst {
		st.addMachine(name, "old-host", revokedToken, true)
		st.addMachine(name, "live-host", liveToken, false)
	} else {
		st.addMachine(name, "live-host", liveToken, false)
		st.addMachine(name, "old-host", revokedToken, true)
	}
	return liveToken
}

// fakeMachinesNamed returns copies of every machine row with the given name.
func fakeMachinesNamed(st *fakeStore, name string) []store.Machine {
	st.mu.Lock()
	defer st.mu.Unlock()
	var rows []store.Machine
	for _, m := range st.machines {
		if m.Name == name {
			rows = append(rows, *m)
		}
	}
	return rows
}

func TestTerminalAttachUsesLiveMachineWithSameName(t *testing.T) {
	const name = "gullinkambi"
	for _, revokedFirst := range []bool{true, false} {
		order := "live-first"
		if revokedFirst {
			order = "revoked-first"
		}
		t.Run(order, func(t *testing.T) {
			srv, st := newRelayTestServer(t, nil)
			liveToken := addSameNamePair(st, name, revokedFirst)
			st.allowTerminal(name)

			link := dialRelay(t, srv, liveToken)
			sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
			waitForTerminals(t, srv, relayTestSession, 0)

			browser, stream := attachView(t, srv, link, name, relayTestSession)
			if stream == 0 {
				t.Fatal("attach got stream id 0")
			}
			sendBrowser(t, browser, termrelay.TypeClose, nil)
			if fr := readLink(t, link); fr.Type != termrelay.TypeClose || fr.Stream != stream {
				t.Fatalf("close frame = %+v, want close on stream %d", fr, stream)
			}
		})
	}
}

func TestTerminalAttachRefusedWhenOnlyRevokedMachineHasName(t *testing.T) {
	const name = "gullinkambi"
	for _, revokedFirst := range []bool{true, false} {
		order := "live-first"
		if revokedFirst {
			order = "revoked-first"
		}
		t.Run(order, func(t *testing.T) {
			srv, st := newRelayTestServer(t, nil)
			st.addMachine(name, "old-host", newTestMachineToken(), true)
			// Even with terminal access set on the revoked row, attach is
			// refused as before.
			st.mu.Lock()
			if m := st.liveMachineLocked(name); m != nil {
				t.Fatal("unexpected live machine")
			}
			for _, m := range st.machines {
				if m.Name == name {
					m.AllowedTerminal = true
				}
			}
			st.mu.Unlock()

			_, resp, err := dialBrowser(t, srv, name, relayTestSession, relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
			if err == nil {
				t.Fatal("browser attach to a revoked-only machine succeeded")
			}
			if resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %v, want 403", resp)
			}
		})
	}
}

func TestAdminTerminalToggleTargetsLiveMachineWithSameName(t *testing.T) {
	const name = "gullinkambi"
	for _, revokedFirst := range []bool{true, false} {
		order := "live-first"
		if revokedFirst {
			order = "revoked-first"
		}
		t.Run(order, func(t *testing.T) {
			srv, st := newRelayTestServer(t, nil)
			addSameNamePair(st, name, revokedFirst)

			resp := adminTerminal(t, srv, name, true) //nolint:bodyclose // closed by the helper's cleanup.
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("allow-terminal status = %d, want 204", resp.StatusCode)
			}
			for _, m := range fakeMachinesNamed(st, name) {
				if m.RevokedAt == nil && !m.AllowedTerminal {
					t.Error("live machine was not updated by terminal toggle")
				}
				if m.RevokedAt != nil && m.AllowedTerminal {
					t.Error("revoked machine was changed by terminal toggle")
				}
			}

			resp = adminTerminal(t, srv, name, false) //nolint:bodyclose // closed by the helper's cleanup.
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("deny-terminal status = %d, want 204", resp.StatusCode)
			}
			for _, m := range fakeMachinesNamed(st, name) {
				if m.AllowedTerminal {
					t.Errorf("machine id %d still allows terminal access after deny", m.ID)
				}
			}
		})
	}
}

func TestAdminTerminalToggleRevokedOnlyIsNotFound(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	const name = "gullinkambi"
	st.addMachine(name, "old-host", newTestMachineToken(), true)
	resp := adminTerminal(t, srv, name, true) //nolint:bodyclose // closed by the helper's cleanup.
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("terminal toggle on revoked-only machine = %d, want 404", resp.StatusCode)
	}
}

func TestTerminalRoutingAndListIgnoreRevokedMachineWithSameName(t *testing.T) {
	const name = "gullinkambi"
	srv, st := newRelayTestServer(t, nil)

	// Connect the old machine while it is live, then revoke it directly in the
	// store so its relay link stays registered briefly, and pair a live
	// replacement under the same name.
	oldToken := newTestMachineToken()
	st.addMachine(name, "old-host", oldToken, false)
	oldLink := dialRelay(t, srv, oldToken)
	sendLink(t, oldLink, termrelay.TypeHello, 0, helloPayload("aaaaaaaaaaaaaaaa"))
	waitForTerminals(t, srv, "aaaaaaaaaaaaaaaa", 0)

	st.revokeMachine(name)
	liveToken := newTestMachineToken()
	st.addMachine(name, "live-host", liveToken, false)
	st.allowTerminal(name)

	liveLink := dialRelay(t, srv, liveToken)
	sendLink(t, liveLink, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	// /v1/terminals lists only live machines' links, never the revoked one.
	for _, entry := range getTerminals(t, srv) {
		if entry.Session == "aaaaaaaaaaaaaaaa" {
			t.Fatalf("revoked machine's session is listed: %+v", entry)
		}
		if entry.Session == relayTestSession && !entry.Allowed {
			t.Fatalf("live machine's session reports allowed=false: %+v", entry)
		}
	}

	// Browser attach by name routes to the live machine's link.
	browser, stream := attachView(t, srv, liveLink, name, relayTestSession)
	_ = stream
	sendBrowser(t, browser, termrelay.TypeClose, nil)
	_ = readLink(t, liveLink)
}

func TestTerminalRequiresLogin(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	_, resp, err := dialBrowser(t, srv, testMachineName, relayTestSession, nil, relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err == nil {
		t.Fatal("browser attach without login succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %v, want 401", resp)
	}
}

func TestTerminalBadOriginRefused(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	_, resp, err := dialBrowser(t, srv, testMachineName, relayTestSession, relayTestCookie(), "http://evil.example") //nolint:bodyclose // websocket.Dial owns the response body.
	if err == nil {
		t.Fatal("browser attach with a cross-origin Origin succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %v, want 403", resp)
	}

	// A missing Origin is refused too: the browser contract requires one.
	_, resp, err = dialBrowser(t, srv, testMachineName, relayTestSession, relayTestCookie(), "") //nolint:bodyclose // websocket.Dial owns the response body.
	if err == nil {
		t.Fatal("browser attach with no Origin succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %v, want 403", resp)
	}
}

func TestTerminalMachineOffline(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)

	browser, resp, err := dialBrowser(t, srv, testMachineName, relayTestSession, relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial browser: %v (status %d)", err, status)
	}
	fr := readBrowser(t, browser)
	if fr.Type != termrelay.TypeError {
		t.Fatalf("frame = 0x%02x, want error", fr.Type)
	}
	var got termrelay.Error
	if err := json.Unmarshal(fr.Payload, &got); err != nil || got.Error != "machine_offline" {
		t.Fatalf("error payload = %s (%v), want machine_offline", fr.Payload, err)
	}
}

func TestTerminalSessionNotFound(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	browser, resp, err := dialBrowser(t, srv, testMachineName, "ffffffffffffffff", relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial browser: %v (status %d)", err, status)
	}
	fr := readBrowser(t, browser)
	if fr.Type != termrelay.TypeError {
		t.Fatalf("frame = 0x%02x, want error", fr.Type)
	}
	var got termrelay.Error
	if err := json.Unmarshal(fr.Payload, &got); err != nil || got.Error != "not_found" {
		t.Fatalf("error payload = %s (%v), want not_found", fr.Payload, err)
	}
}

func TestAdminTerminalEndpoint(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	_ = st

	// The admin machine list carries allowed_terminal, false by default.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/admin/machines", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.AddCookie(relayTestCookie())
	req.Header.Set(csrfHeader, csrfValue)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET machines: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var machines []adminMachine
	if err := json.NewDecoder(resp.Body).Decode(&machines); err != nil {
		t.Fatalf("decode machines: %v", err)
	}
	if len(machines) != 1 || machines[0].AllowedTerminal {
		t.Fatalf("machines = %+v, want one with allowed_terminal false", machines)
	}

	resp = adminTerminal(t, srv, testMachineName, true)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("allow-terminal status = %d, want 204", resp.StatusCode)
	}
	if !st.terminalAllowed(testMachineName) {
		t.Error("store still reports terminal access denied")
	}

	resp = adminTerminal(t, srv, "no-such-machine", true)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown machine status = %d, want 404", resp.StatusCode)
	}

	// A body without "allowed" is refused.
	req, err = http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/admin/machines/"+testMachineName+"/terminal", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.AddCookie(relayTestCookie())
	req.Header.Set(csrfHeader, csrfValue)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST empty terminal: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty body status = %d, want 400", resp.StatusCode)
	}
}

func TestDenyTerminalClosesViews(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)
	browser, _ := attachView(t, srv, link, testMachineName, relayTestSession)

	resp := adminTerminal(t, srv, testMachineName, false) //nolint:bodyclose // closed by the helper's cleanup.
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("deny status = %d, want 204", resp.StatusCode)
	}

	fr := readBrowser(t, browser)
	if fr.Type != termrelay.TypeError {
		t.Fatalf("frame = 0x%02x, want error", fr.Type)
	}
	var got termrelay.Error
	if err := json.Unmarshal(fr.Payload, &got); err != nil || got.Error != "denied" {
		t.Fatalf("error payload = %s (%v), want denied", fr.Payload, err)
	}
	closeFrame := readBrowser(t, browser)
	if closeFrame.Type != termrelay.TypeClose {
		t.Fatalf("frame = 0x%02x, want close", closeFrame.Type)
	}
	waitForTerminals(t, srv, relayTestSession, 0)
}

// TestDenyBeforeMachineOpenedStillClosesView forces the race where the admin
// denies a machine before the machine's opened answer reaches the hub. The view
// must still receive the error and close frames instead of waiting for the open
// timeout.
func TestDenyBeforeMachineOpenedStillClosesView(t *testing.T) {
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

	// The hub has sent the open request; hold the machine's answer back.
	open := readLink(t, link)
	if open.Type != termrelay.TypeOpen {
		t.Fatalf("link frame = 0x%02x, want open", open.Type)
	}

	resp = adminTerminal(t, srv, testMachineName, false) //nolint:bodyclose // closed by the helper's cleanup.
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("deny status = %d, want 204", resp.StatusCode)
	}

	fr := readBrowser(t, browser)
	if fr.Type != termrelay.TypeError {
		t.Fatalf("frame = 0x%02x, want error", fr.Type)
	}
	var got termrelay.Error
	if err := json.Unmarshal(fr.Payload, &got); err != nil || got.Error != "denied" {
		t.Fatalf("error payload = %s (%v), want denied", fr.Payload, err)
	}
	closeFrame := readBrowser(t, browser)
	if closeFrame.Type != termrelay.TypeClose {
		t.Fatalf("frame = 0x%02x, want close", closeFrame.Type)
	}

	// The machine's late answer must be harmless.
	sendLink(t, link, termrelay.TypeOpened, open.Stream, nil)
	waitForTerminals(t, srv, relayTestSession, 0)
}

func TestRevokeClosesLinkAndViews(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)
	browser, _ := attachView(t, srv, link, testMachineName, relayTestSession)

	resp := adminRevoke(t, srv, testMachineName) //nolint:bodyclose // closed by the helper's cleanup.
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204", resp.StatusCode)
	}

	fr := readBrowser(t, browser)
	if fr.Type != termrelay.TypeError {
		t.Fatalf("frame = 0x%02x, want error", fr.Type)
	}
	// The relay link itself is closed: the next read fails.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := link.Read(ctx); err == nil {
		t.Fatal("relay link is still open after revoke")
	}
	// The machine disappears from the list.
	waitForEmptyTerminals(t, srv)
}

func waitForEmptyTerminals(t *testing.T, srv *httptest.Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(getTerminals(t, srv)) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("terminals did not disappear")
}

func TestSlowBrowserClosedWithTooSlow(t *testing.T) {
	oldLimit := relayViewBufferLimit
	relayViewBufferLimit = 1
	t.Cleanup(func() { relayViewBufferLimit = oldLimit })

	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)
	browser, stream := attachView(t, srv, link, testMachineName, relayTestSession)

	sendLink(t, link, termrelay.TypeData, stream, []byte("too much"))
	fr := readBrowser(t, browser)
	if fr.Type != termrelay.TypeError {
		t.Fatalf("frame = 0x%02x, want error", fr.Type)
	}
	var got termrelay.Error
	if err := json.Unmarshal(fr.Payload, &got); err != nil || got.Error != "too_slow" {
		t.Fatalf("error payload = %s (%v), want too_slow", fr.Payload, err)
	}
	// The machine is told the view ended.
	machineClose := readLink(t, link)
	if machineClose.Type != termrelay.TypeClose || machineClose.Stream != stream {
		t.Fatalf("machine close = %+v", machineClose)
	}
}

func TestBrowserInputCap(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)
	browser, stream := attachView(t, srv, link, testMachineName, relayTestSession)

	// Exactly 64 KiB is accepted.
	atLimit := bytes.Repeat([]byte("a"), relayMaxInputBytes)
	sendBrowser(t, browser, termrelay.TypeData, atLimit)
	fr := readLink(t, link)
	if fr.Type != termrelay.TypeData || fr.Stream != stream || len(fr.Payload) != relayMaxInputBytes {
		t.Fatalf("at-limit input = %+v", fr)
	}

	// One byte over the cap closes the browser connection.
	overLimit := bytes.Repeat([]byte("b"), relayMaxInputBytes+1)
	if err := browser.Write(context.Background(), websocket.MessageBinary,
		append([]byte{termrelay.TypeData, 0, 0, 0, 0}, overLimit...)); err != nil {
		t.Fatalf("write over-limit input: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := browser.Read(ctx); err == nil {
		t.Fatal("browser connection stayed open after an oversized input")
	}
	// The hub tells the machine the view ended.
	machineClose := readLink(t, link)
	if machineClose.Type != termrelay.TypeClose || machineClose.Stream != stream {
		t.Fatalf("machine close = %+v", machineClose)
	}
}

func TestNoTerminalBytesInLogs(t *testing.T) {
	var logs lockedBuffer
	srv, st := newRelayTestServer(t, &logs)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)
	browser, stream := attachView(t, srv, link, testMachineName, relayTestSession)

	marker := "MARKER-7f3c-terminal-content"
	sendBrowser(t, browser, termrelay.TypeData, []byte(marker))
	if fr := readLink(t, link); fr.Type != termrelay.TypeData || string(fr.Payload) != marker {
		t.Fatalf("input = %+v", fr)
	}
	sendLink(t, link, termrelay.TypeData, stream, []byte(marker))
	if fr := readBrowser(t, browser); fr.Type != termrelay.TypeData || string(fr.Payload) != marker {
		t.Fatalf("output = %+v", fr)
	}
	sendBrowser(t, browser, termrelay.TypeClose, nil)
	_ = readLink(t, link)

	if got := logs.String(); strings.Contains(got, marker) {
		t.Errorf("log contains terminal content:\n%s", got)
	}
}

func TestRelayReplacesOldLink(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)

	first := dialRelay(t, srv, testMachineToken)
	sendLink(t, first, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	second := dialRelay(t, srv, testMachineToken)
	sendLink(t, second, termrelay.TypeSessions, 0, mustMarshal(t, termrelay.Sessions{
		Sessions: []termrelay.SessionInfo{{ID: "fedcba9876543210", Name: "claude-2"}},
	}))
	waitForTerminals(t, srv, "fedcba9876543210", 0)

	// The first link is closed.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := first.Read(ctx); err == nil {
		t.Fatal("the replaced relay link is still open")
	}
}

func TestTerminalsRequiresLogin(t *testing.T) {
	srv, _ := newRelayTestServer(t, nil)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/terminals", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/terminals: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestTerminalsDisappearWhenLinkDrops(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	_ = link.CloseNow()
	waitForEmptyTerminals(t, srv)
}

func TestRelayUnauthorized(t *testing.T) {
	srv, _ := newRelayTestServer(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, srv.URL+"/v1/relay", &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the response body.
		HTTPHeader: http.Header{"Authorization": []string{"Bearer not-a-valid-token"}},
	})
	if err == nil {
		t.Fatal("relay dial with a bad token succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %v, want 401", resp)
	}
}

func TestRelayMalformedFrameClosesLink(t *testing.T) {
	srv, _ := newRelayTestServer(t, nil)
	link := dialRelay(t, srv, testMachineToken)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := link.Write(ctx, websocket.MessageBinary, []byte{0x7f, 0, 0, 0, 0}); err != nil {
		t.Fatalf("write malformed frame: %v", err)
	}
	if _, _, err := link.Read(ctx); err == nil {
		t.Fatal("link stayed open after a malformed frame")
	}
}

func TestTerminalViewLimit(t *testing.T) {
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)
	link := dialRelay(t, srv, testMachineToken)
	sendLink(t, link, termrelay.TypeHello, 0, helloPayload(relayTestSession))
	waitForTerminals(t, srv, relayTestSession, 0)

	for i := 0; i < relayMaxViewsPerSession; i++ {
		_, stream := attachView(t, srv, link, testMachineName, relayTestSession)
		_ = stream
	}
	_, resp, err := dialBrowser(t, srv, testMachineName, relayTestSession, relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err == nil {
		t.Fatal("a ninth view was accepted")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %v, want 503", resp)
	}
}
