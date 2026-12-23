//go:build e2e

// Package e2e wires the real crucible components together in one process:
// the hub API and gateway, the local service (outbox, forwarder and terminal
// relay), and the local Anthropic relay. Nothing contacts an external host:
// the gateway's upstream and the relay's fallback upstream are local fakes
// replaying the sanitized capture in testdata/gw/claude-code-2.1.332.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
	"github.com/avislash/crucible/internal/localsvc"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/server/api"
	"github.com/avislash/crucible/internal/server/gw"
	"github.com/avislash/crucible/internal/server/hubkey"
	"github.com/avislash/crucible/internal/server/store"
)

const (
	// setupTimeout bounds each wait in the helpers. The tests run the whole
	// stack locally, so a few seconds are enough; the generous bound leaves
	// room for a loaded CI machine.
	setupTimeout = 15 * time.Second

	sessionCookieName = "crucible_session"
	csrfHeader        = "X-Crucible-CSRF"
	csrfValue         = "1"

	fixturePath = "../../testdata/gw/claude-code-2.1.332/03-post-v1_messages.json"
)

// pairNamePattern is the shape the hub accepts for a pairing name and machine.
var pairNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// logBuffer is the shared log sink for every component in one test. It is
// safe for concurrent writers.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// fixture is the sanitized capture replayed by the fake Anthropic upstream.
type fixture struct {
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           string            `json:"query"`
	RequestHeaders  map[string]string `json:"request_headers"`
	Status          int               `json:"status"`
	ResponseHeaders map[string]string `json:"response_headers"`
	RequestBody     map[string]any    `json:"request_body"`
	ResponseSSE     string            `json:"response_sse"`
}

// newTestPayloadKey generates a fresh hub key for tests at run time; no key
// bytes live in the source.
func newTestPayloadKey(tb testing.TB) *hubkey.PayloadKey {
	tb.Helper()
	raw := make([]byte, hubkey.PayloadKeySize)
	if _, err := rand.Read(raw); err != nil {
		tb.Fatalf("generate payload key: %v", err)
	}
	key, err := hubkey.NewPayloadKey(raw)
	if err != nil {
		tb.Fatalf("NewPayloadKey: %v", err)
	}
	return key
}

// httpService is a real HTTP server on a loopback listener that can be stopped
// and started again on the same address, as the hub outage test needs.
type httpService struct {
	addr       string
	makeServer func(addr string) *http.Server

	mu   sync.Mutex
	srv  *http.Server
	done chan struct{}
}

// start listens on the service's address (a fresh loopback port the first
// time) and serves the handler built by makeServer. It returns the address.
func (h *httpService) start(t *testing.T) string {
	t.Helper()

	listenAddr := h.addr
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", listenAddr)
	if err != nil {
		t.Fatalf("listen on %s: %v", listenAddr, err)
	}
	h.addr = ln.Addr().String()
	srv := h.makeServer(h.addr)

	done := make(chan struct{})
	h.mu.Lock()
	h.srv = srv
	h.done = done
	h.mu.Unlock()

	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	return h.addr
}

// stop closes the server and waits for Serve to return. It is safe when the
// service is already stopped.
func (h *httpService) stop(t *testing.T) {
	t.Helper()

	h.mu.Lock()
	srv := h.srv
	done := h.done
	h.srv = nil
	h.done = nil
	h.mu.Unlock()
	if srv == nil {
		return
	}
	_ = srv.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("HTTP server on %s did not stop", h.addr)
	}
}

// stack is one fully wired crucible installation: a hub with Postgres, an API
// and a gateway, a paired local service, and the local relay.
type stack struct {
	t    *testing.T
	logs *logBuffer

	dbURL  string
	schema string
	st     *store.Postgres

	fixture        fixture
	fakeUpstream   *httpUpstream
	directUpstream *httpUpstream

	apiSrv *httpService
	gwSrv  *httpService
	apiURL string
	gwURL  string

	delivery   *gw.Delivery
	payloads   *gw.PayloadQueue
	payloadKey *gw.PayloadKey

	relaySrv    *relay.Server
	relayURL    string
	relayCA     *relay.CA
	relayCancel context.CancelFunc
	relayDone   chan struct{}

	localCancel context.CancelFunc
	localDone   chan struct{}
	runtimeDir  string

	clientName  string
	clientToken string
	machineID   int64
	gwToken     string
	pairSecret  string

	adminUser     string
	adminPassword string
	cookie        *http.Cookie
}

// httpUpstream is a local fake upstream. Its URL is a plain loopback address.
type httpUpstream struct {
	url  string
	stop func()
}

// newStack builds and starts every component. It skips when the sandbox
// database URL is not configured.
func newStack(t *testing.T) *stack {
	t.Helper()

	baseDB := strings.TrimSpace(os.Getenv("CRUCIBLE_TEST_DATABASE_URL"))
	if baseDB == "" {
		t.Skip("CRUCIBLE_TEST_DATABASE_URL is not set; skipping end-to-end tests")
	}

	logs := &logBuffer{}
	s := &stack{t: t, logs: logs}

	// Keep every client setting in the test's temp folder: the token must go
	// to the file store, never the real keychain.
	cfgHome := filepath.Join(t.TempDir(), "config")
	t.Setenv("XDG_CONFIG_HOME", cfgHome)

	s.schema = fmt.Sprintf("crucible_e2e_%d_%s", time.Now().UnixNano(), randHex(t, 4))
	createSchema(t, baseDB, s.schema)
	t.Cleanup(func() { dropSchema(t, baseDB, s.schema) })

	s.dbURL = withSearchPath(t, baseDB, s.schema)
	st, err := store.Open(context.Background(), s.dbURL, logs)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	s.st = st
	t.Cleanup(st.Close)

	now := time.Now().UTC()
	s.adminUser = "e2e-admin-" + randHex(t, 4)
	s.adminPassword = randHex(t, 16)
	hash, err := store.HashPassword(s.adminPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := st.SetUserPassword(context.Background(), s.adminUser, hash, now); err != nil {
		t.Fatalf("SetUserPassword: %v", err)
	}

	s.gwToken, err = st.CreateInternalMachine(context.Background(), "gateway", "hub", now)
	if err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}

	s.fixture = loadFixture(t)
	s.fakeUpstream = newFakeAnthropic(t, s.fixture)
	t.Cleanup(s.fakeUpstream.stop)
	s.directUpstream = newDirectUpstream(t)
	t.Cleanup(s.directUpstream.stop)

	s.payloadKey = newTestPayloadKey(t)
	s.st.SetEventKey(s.payloadKey)

	// The API must exist before pairing: the real pairing flow goes through
	// its HTTP endpoints.
	s.apiSrv = &httpService{makeServer: func(addr string) *http.Server {
		return api.NewHTTPServer(addr, api.New(api.Config{Store: s.st, Key: s.payloadKey, Log: logs}), logs)
	}}
	s.apiURL = "http://" + s.apiSrv.start(t)
	t.Cleanup(func() { s.apiSrv.stop(t) })

	// Pair this machine exactly as the CLI does: create the request over HTTP,
	// approve it through the store, and collect the token through the poll
	// endpoint.
	// The hub accepts only letters, digits, dot, underscore and hyphen. A
	// hostname that does not match is replaced with a safe name; the service
	// still reports events under the hostname, which the hub records against
	// the paired machine id either way.
	s.clientName = event.Machine()
	if !pairNamePattern.MatchString(s.clientName) {
		s.clientName = "e2e-client-" + randHex(t, 4)
	}
	s.clientToken, s.pairSecret = pairClient(t, s.apiURL, s.clientName, s.clientName, s.st)
	if _, err := clientcfg.SaveToken(s.apiURL, s.clientToken, false); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if err := clientcfg.Save(clientcfg.Config{
		Hub:        s.apiURL,
		Name:       s.clientName,
		TokenStore: clientcfg.StoreFile,
	}); err != nil {
		t.Fatalf("clientcfg.Save: %v", err)
	}
	machines, err := s.st.ListMachines(context.Background())
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	for _, m := range machines {
		if m.Name == s.clientName {
			s.machineID = m.ID
		}
	}
	if s.machineID == 0 {
		t.Fatalf("paired machine %q not found", s.clientName)
	}

	s.payloads = gw.NewPayloadQueue(gw.PayloadQueueConfig{Writer: s.st, Key: s.payloadKey, Log: logs})
	t.Cleanup(s.payloads.Close)

	s.delivery = gw.NewDelivery(gw.DeliveryConfig{
		APIURL:     s.apiURL,
		Token:      s.gwToken,
		Log:        logs,
		MinBackoff: 20 * time.Millisecond,
		MaxBackoff: 100 * time.Millisecond,
	})
	t.Cleanup(s.delivery.Close)

	upstreamURL, err := url.Parse(s.fakeUpstream.url)
	if err != nil {
		t.Fatalf("parse fake upstream URL: %v", err)
	}
	s.gwSrv = &httpService{makeServer: func(addr string) *http.Server {
		handler := gw.New(gw.Config{Log: logs, Sink: s.delivery, Payloads: s.payloads, Tokens: s.st})
		gw.SetUpstreamForTest(handler, upstreamURL)
		return gw.NewHTTPServer(addr, handler, logs)
	}}
	s.gwURL = "http://" + s.gwSrv.start(t)
	t.Cleanup(func() { s.gwSrv.stop(t) })

	// The real local service: outbox, forwarder, hook socket and terminal
	// relay, in a private temp runtime folder.
	s.runtimeDir = filepath.Join(t.TempDir(), "runtime")
	outboxPath := filepath.Join(t.TempDir(), "outbox", "outbox.db")
	localCtx, localCancel := context.WithCancel(context.Background())
	s.localCancel = localCancel
	s.localDone = make(chan struct{})
	go func() {
		defer close(s.localDone)
		err := localsvc.Run(localCtx, localsvc.Config{
			RuntimeDir:              s.runtimeDir,
			OutboxPath:              outboxPath,
			HubAddress:              s.apiURL,
			TokenSource:             localsvc.ClientTokenSource(s.apiURL),
			ForwarderInitialBackoff: 20 * time.Millisecond,
			ForwarderMaxBackoff:     100 * time.Millisecond,
			Log:                     logs,
		})
		if err != nil {
			t.Errorf("localsvc.Run: %v", err)
		}
	}()
	t.Cleanup(func() {
		localCancel()
		select {
		case <-s.localDone:
		case <-time.After(10 * time.Second):
			t.Errorf("localsvc.Run did not stop")
		}
	})
	waitForFile(t, hook.EventsSocketPath(s.runtimeDir), setupTimeout)

	// The real local relay, pointed at the gateway. The probe intervals are
	// shortened through the relay's documented test seams.
	var relayLC net.ListenConfig
	relayLn, err := relayLC.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for relay: %v", err)
	}
	relayPort := relayLn.Addr().(*net.TCPAddr).Port
	ca, err := relay.LoadOrCreateCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		_ = relayLn.Close()
		t.Fatalf("LoadOrCreateCA: %v", err)
	}
	relaySrv, err := relay.New(relay.Config{
		Port:          relayPort,
		HubURL:        s.gwURL,
		TokenSource:   func() (string, error) { return s.clientToken, nil },
		Log:           logs,
		CA:            ca,
		ProbeInterval: 25 * time.Millisecond,
		ProbeTimeout:  50 * time.Millisecond,
	})
	if err != nil {
		_ = relayLn.Close()
		t.Fatalf("relay.New: %v", err)
	}
	s.relayCA = ca
	directURL, err := url.Parse(s.directUpstream.url)
	if err != nil {
		_ = relayLn.Close()
		t.Fatalf("parse direct upstream URL: %v", err)
	}
	relay.SetDirectURLForTest(relaySrv, directURL)
	s.relaySrv = relaySrv
	s.relayURL = "http://" + relayLn.Addr().String()

	relayCtx, relayCancel := context.WithCancel(context.Background())
	s.relayCancel = relayCancel
	s.relayDone = make(chan struct{})
	go func() {
		defer close(s.relayDone)
		_ = relaySrv.Serve(relayCtx, relayLn)
	}()
	t.Cleanup(func() {
		relayCancel()
		select {
		case <-s.relayDone:
		case <-time.After(5 * time.Second):
			t.Errorf("relay did not stop")
		}
	})

	// Sign in as the hub owner. The same cookie is used for the live stream,
	// the terminal list and the admin endpoints.
	s.cookie = login(t, s.apiURL, s.adminUser, s.adminPassword)

	return s
}

// loadFixture reads the sanitized capture the fake upstream replays.
func loadFixture(t *testing.T) fixture {
	t.Helper()
	data, err := os.ReadFile(fixturePath) //nolint:gosec // a fixed testdata path.
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var f fixture
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	if f.ResponseSSE == "" || f.Status == 0 {
		t.Fatalf("fixture %s has no response", fixturePath)
	}
	return f
}

// newFakeAnthropic starts a local server that replays the fixture's response
// bytes for POST /v1/messages.
func newFakeAnthropic(t *testing.T, f fixture) *httpUpstream {
	t.Helper()
	srv := newLocalServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", f.ResponseHeaders["content-type"])
		w.WriteHeader(f.Status)
		_, _ = io.WriteString(w, f.ResponseSSE)
	}))
	return &httpUpstream{url: srv.URL, stop: srv.Close}
}

// directMarker is what the fallback fake upstream returns. It is deliberately
// different from the fixture so the test can tell which route was used.
const directMarker = "event: message_start\ndata: {\"type\":\"direct\"}\n\n"

// newDirectUpstream starts the fake upstream the relay falls back to.
func newDirectUpstream(t *testing.T) *httpUpstream {
	t.Helper()
	srv := newLocalServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, directMarker)
	}))
	return &httpUpstream{url: srv.URL, stop: srv.Close}
}

// newLocalServer starts an httptest-style server bound to loopback. It is a
// plain net/http server; the fake upstream is not a crucible component, so it
// does not need the components' log sink.
func newLocalServer(t *testing.T, handler http.Handler) *localServer {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for fake upstream: %v", err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	return &localServer{URL: "http://" + ln.Addr().String(), srv: srv, done: done}
}

type localServer struct {
	URL  string
	srv  *http.Server
	done chan struct{}
}

func (s *localServer) Close() {
	_ = s.srv.Close()
	<-s.done
}

// pairClient runs the real pairing flow and returns the machine token and the
// poll secret. The approval is done through the store, as the hub CLI does.
func pairClient(t *testing.T, apiURL, name, machine string, st *store.Postgres) (token, secret string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	body, err := json.Marshal(map[string]string{"name": name, "machine": machine})
	if err != nil {
		t.Fatalf("encode pair request: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/v1/pair", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build pair request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := newHTTPClient().Do(req)
	if err != nil {
		t.Fatalf("create pair request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("pair request status = %d, want 201", resp.StatusCode)
	}
	var created struct {
		ID     string `json:"id"`
		Code   string `json:"code"`
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("hub returned an invalid pairing reply")
	}

	if _, err := st.ApprovePairRequest(ctx, created.Code, "", time.Now().UTC()); err != nil {
		t.Fatalf("ApprovePairRequest: %v", err)
	}

	pollReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/v1/pair/"+url.PathEscape(created.ID), nil)
	if err != nil {
		t.Fatalf("build pair poll: %v", err)
	}
	pollReq.Header.Set("Authorization", "Pair "+created.Secret)
	pollResp, err := newHTTPClient().Do(pollReq)
	if err != nil {
		t.Fatalf("poll pair request: %v", err)
	}
	defer func() { _ = pollResp.Body.Close() }()
	if pollResp.StatusCode != http.StatusOK {
		t.Fatalf("pair poll status = %d, want 200", pollResp.StatusCode)
	}
	var polled struct {
		Status string `json:"status"`
		Token  string `json:"token"`
	}
	if err := json.NewDecoder(pollResp.Body).Decode(&polled); err != nil {
		t.Fatalf("hub returned an invalid pairing poll reply")
	}
	if polled.Status != "approved" || polled.Token == "" {
		t.Fatalf("pair poll status = %q, want approved with a token", polled.Status)
	}
	return polled.Token, created.Secret
}

// login signs in with the admin account and returns the session cookie.
func login(t *testing.T, apiURL, username, password string) *http.Cookie {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	body, err := json.Marshal(map[string]any{"username": username, "password": password})
	if err != nil {
		t.Fatalf("encode login: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build login: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := newHTTPClient().Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login status = %d, want 204", resp.StatusCode)
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == sessionCookieName {
			return cookie
		}
	}
	t.Fatalf("login did not set %s", sessionCookieName)
	return nil
}

// noProxyTransport returns a transport that ignores environment proxies, so a
// crucible component or test client never sends a sign-in token through an
// unintended proxy.
func noProxyHTTPClient() *http.Client {
	return &http.Client{Transport: noProxyTransport()}
}

func noProxyTransport() *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     90 * time.Second,
	}
}

// newHTTPClient returns a client that does not follow redirects and bounds
// every request.
func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: noProxyTransport(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// proxyHTTPClient reaches https://api.anthropic.com through the local relay's
// CONNECT forward proxy, completing its TLS handshake with the crucible CA.
// Proxy is nil: the CONNECT is performed in DialContext.
func (s *stack) proxyHTTPClient() *http.Client {
	relayAddr := strings.TrimPrefix(s.relayURL, "http://")
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "tcp", relayAddr)
			if err != nil {
				return nil, err
			}
			if deadline, ok := ctx.Deadline(); ok {
				_ = conn.SetDeadline(deadline)
			}
			if _, err := io.WriteString(conn, "CONNECT "+addr+" HTTP/1.1\r\nHost: "+addr+"\r\n\r\n"); err != nil {
				_ = conn.Close()
				return nil, err
			}
			br := bufio.NewReader(conn)
			line, err := br.ReadString('\n')
			if err != nil {
				_ = conn.Close()
				return nil, err
			}
			fields := strings.Fields(line)
			if len(fields) < 2 || fields[1] != "200" {
				_ = conn.Close()
				return nil, fmt.Errorf("proxy CONNECT answered %q", strings.TrimSpace(line))
			}
			for {
				h, readErr := br.ReadString('\n')
				if readErr != nil {
					_ = conn.Close()
					return nil, readErr
				}
				if h == "\r\n" || h == "\n" {
					break
				}
			}
			if br.Buffered() > 0 {
				return &bufferedE2EConn{Conn: conn, reader: br}, nil
			}
			return conn, nil
		},
		TLSClientConfig: &tls.Config{
			RootCAs:    s.relayCA.Pool(),
			ServerName: "api.anthropic.com",
			NextProtos: []string{"http/1.1"},
			MinVersion: tls.VersionTLS12,
		},
		ForceAttemptHTTP2:  false,
		DisableCompression: true,
	}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

type bufferedE2EConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedE2EConn) Read(p []byte) (int, error) {
	if c.reader != nil && c.reader.Buffered() > 0 {
		return c.reader.Read(p)
	}
	return c.Conn.Read(p)
}

// sendModelRequestProxy sends body through the relay's intercepting CONNECT
// proxy as https://api.anthropic.com/v1/messages and returns the response
// bytes the client received.
func (s *stack) sendModelRequestProxy(t *testing.T, body []byte) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://api.anthropic.com/v1/messages?beta=true", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build proxy model request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Claude-Code-Session-Id", s.fixture.RequestHeaders["x-claude-code-session-id"])
	req.Header.Set("Authorization", "Bearer e2e-test")
	resp, err := s.proxyHTTPClient().Do(req)
	if err != nil {
		t.Fatalf("send model request through proxy: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read proxy model response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy model response status = %d, want 200", resp.StatusCode)
	}
	return data
}

// sendProxyGet sends a GET to a non-messages path through the CONNECT proxy;
// the relay must forward it straight to the direct upstream.
func (s *stack) sendProxyGet(t *testing.T, path string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com"+path, nil)
	if err != nil {
		t.Fatalf("build proxy GET: %v", err)
	}
	resp, err := s.proxyHTTPClient().Do(req)
	if err != nil {
		t.Fatalf("send GET through proxy: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read proxy GET response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy GET status = %d, want 200", resp.StatusCode)
	}
	return data
}

// cookieHeader renders the session cookie for a request header.
func (s *stack) cookieHeader() string {
	return s.cookie.Name + "=" + s.cookie.Value
}

// sendHook writes one hook frame to the service's events socket and waits for
// the ack.
func (s *stack) sendHook(t *testing.T, raw map[string]any) {
	t.Helper()
	payloadJSON, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("encode hook payload: %v", err)
	}
	payload, err := hook.EncodeHookPayload(hook.Payload{
		Time: time.Now().UTC().Format(time.RFC3339Nano),
	}, payloadJSON)
	if err != nil {
		t.Fatalf("EncodeHookPayload: %v", err)
	}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dialCancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(dialCtx, "unix", hook.EventsSocketPath(s.runtimeDir))
	if err != nil {
		t.Fatalf("dial events socket: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if err := hook.WriteFrame(conn, hook.FrameHook, payload); err != nil {
		t.Fatalf("write hook frame: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set ack deadline: %v", err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		t.Fatalf("read hook ack: %v", err)
	}
	if ack[0] != hook.Ack {
		t.Fatalf("hook ack = %d, want %d", ack[0], hook.Ack)
	}
}

// waitForEvents waits until the hub has stored one event of each wanted kind
// for session, and returns them by kind.
func (s *stack) waitForEvents(t *testing.T, session string, kinds ...event.Kind) map[event.Kind]event.Event {
	t.Helper()
	var found map[event.Kind]event.Event
	waitFor(t, setupTimeout, fmt.Sprintf("events %v for %s", kinds, session), func() bool {
		stored, err := s.st.ReplayEvents(context.Background(), 0, session, "", 1000)
		if err != nil {
			return false
		}
		found = make(map[event.Kind]event.Event, len(stored))
		for _, se := range stored {
			found[se.Event.Kind] = se.Event
		}
		for _, kind := range kinds {
			if _, ok := found[kind]; !ok {
				return false
			}
		}
		return true
	})
	return found
}

// eventCount returns the number of stored events for session.
func (s *stack) eventCount(t *testing.T, session string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, s.dbURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var count int64
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM events WHERE session = $1", session).Scan(&count); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return count
}

// pairedMachineID returns the paired_machine_id recorded for session's first
// event.
func (s *stack) pairedMachineID(t *testing.T, session string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, s.dbURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var paired int64
	if err := conn.QueryRow(ctx,
		"SELECT paired_machine_id FROM events WHERE session = $1 ORDER BY seq LIMIT 1", session,
	).Scan(&paired); err != nil {
		t.Fatalf("read paired_machine_id: %v", err)
	}
	return paired
}

// modelRequestBody builds the fixture's request with a planted secret and
// email address in the first user message.
func (s *stack) modelRequestBody(t *testing.T, secret, email string) []byte {
	t.Helper()
	data, err := json.Marshal(s.fixture.RequestBody)
	if err != nil {
		t.Fatalf("encode fixture request: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatalf("decode fixture request: %v", err)
	}
	messages, ok := body["messages"].([]any)
	if !ok || len(messages) == 0 {
		t.Fatalf("fixture has no messages")
	}
	first, ok := messages[0].(map[string]any)
	if !ok {
		t.Fatalf("fixture message is not an object")
	}
	content, ok := first["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("fixture message has no content")
	}
	block, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("fixture content block is not an object")
	}
	block["text"] = "planted credential " + secret + " and contact " + email
	out, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode model request: %v", err)
	}
	return out
}

// sendModelRequest sends body to the local relay's /anthropic route and
// returns the response bytes the client received.
func (s *stack) sendModelRequest(t *testing.T, body []byte) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.relayURL+"/anthropic/v1/messages?beta=true", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build model request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Claude-Code-Session-Id", s.fixture.RequestHeaders["x-claude-code-session-id"])
	req.Header.Set("Authorization", "Bearer e2e-test")

	resp, err := newHTTPClient().Do(req)
	if err != nil {
		t.Fatalf("send model request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read model response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("model response status = %d, want 200", resp.StatusCode)
	}
	return data
}

// openStream connects a signed-in live stream replaying from the start.
func (s *stack) openStream(t *testing.T, session string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(s.apiURL, "http") + "/v1/stream?after=0&session=" + url.QueryEscape(session)

	// The dial context must outlive the connection: net/http ties the upgraded
	// connection's lifetime to it, so cancelling it after Dial would close the
	// socket and lose later frames.
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the response body.
		HTTPClient: noProxyHTTPClient(),
		HTTPHeader: http.Header{"Cookie": []string{s.cookieHeader()}},
	})
	if err != nil {
		t.Fatalf("dial stream: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

// readStreamUntil reads replayed and live events until every wanted kind has
// been seen.
func readStreamUntil(t *testing.T, conn *websocket.Conn, wanted ...event.Kind) map[event.Kind]event.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	need := make(map[event.Kind]bool, len(wanted))
	for _, kind := range wanted {
		need[kind] = true
	}
	seen := make(map[event.Kind]event.Event, len(wanted))
	for len(need) > 0 {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg struct {
			Seq   int64       `json:"seq"`
			Event event.Event `json:"event"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("hub sent an invalid stream message")
		}
		if need[msg.Event.Kind] {
			seen[msg.Event.Kind] = msg.Event
			delete(need, msg.Event.Kind)
		}
	}
	return seen
}

// setTerminalAllowed allows or denies browser terminal access for the paired
// machine through the admin endpoint.
func (s *stack) setTerminalAllowed(t *testing.T, allowed bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	body := fmt.Sprintf(`{"allowed":%t}`, allowed)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.apiURL+"/v1/admin/machines/"+url.PathEscape(s.clientName)+"/terminal", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build terminal access request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(csrfHeader, csrfValue)
	req.AddCookie(s.cookie)
	resp, err := newHTTPClient().Do(req)
	if err != nil {
		t.Fatalf("set terminal access: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("terminal access status = %d, want 204", resp.StatusCode)
	}
}

// terminalEntry mirrors one row of GET /v1/terminals.
type terminalEntry struct {
	Machine   string `json:"machine"`
	Session   string `json:"session"`
	Name      string `json:"name"`
	Harness   string `json:"harness"`
	Cwd       string `json:"cwd"`
	StartedAt string `json:"started_at"`
	Views     int    `json:"views"`
	Allowed   bool   `json:"allowed"`
}

// listTerminals returns the signed-in terminal list.
func (s *stack) listTerminals(t *testing.T) []terminalEntry {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.apiURL+"/v1/terminals", nil)
	if err != nil {
		t.Fatalf("build terminal list: %v", err)
	}
	req.AddCookie(s.cookie)
	resp, err := newHTTPClient().Do(req)
	if err != nil {
		t.Fatalf("list terminals: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("terminal list status = %d, want 200", resp.StatusCode)
	}
	var entries []terminalEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		t.Fatalf("decode terminal list: %v", err)
	}
	return entries
}

// randHex returns n random bytes as lowercase hex.
func randHex(t *testing.T, n int) string {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("read random bytes: %v", err)
	}
	return hex.EncodeToString(buf)
}

// randSecret returns a syntactically valid but fake Anthropic key. It is
// generated per run so no fixture ever carries a credential-shaped literal.
func randSecret(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("read random bytes: %v", err)
	}
	return "sk-ant-api03-" + base64.RawURLEncoding.EncodeToString(buf)
}

// randEmail returns a synthetic address in the reserved .invalid domain.
func randEmail(t *testing.T) string {
	t.Helper()
	return "e2e-" + randHex(t, 8) + "@example.invalid"
}

// waitFor polls cond until it is true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForFile waits until path exists.
func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	waitFor(t, timeout, "file "+path, func() bool {
		_, err := os.Lstat(path)
		return err == nil
	})
}

// createSchema creates a fresh PostgreSQL schema so tests (and repeated runs)
// never share rows.
func createSchema(t *testing.T, baseURL, schema string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		t.Fatalf("connect to CRUCIBLE_TEST_DATABASE_URL: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
}

// dropSchema removes the test schema and everything in it.
func dropSchema(t *testing.T, baseURL, schema string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		t.Logf("drop test schema: connect: %v", err)
		return
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
		t.Logf("drop test schema: %v", err)
	}
}

// withSearchPath returns baseURL with search_path set to schema.
func withSearchPath(t *testing.T, baseURL, schema string) string {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse CRUCIBLE_TEST_DATABASE_URL: %v", err)
	}
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	return u.String()
}
