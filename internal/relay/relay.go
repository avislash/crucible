// Package relay implements the local Anthropic relay used by Claude Code on a
// work machine.
//
// The relay listens on loopback and forwards only /anthropic/*. When the hub's
// gateway answers its health check the relay forwards to the hub's
// /anthropic/* route; otherwise it forwards straight to
// https://api.anthropic.com with the prefix removed. Forwarding is
// byte-for-byte: method, path, raw query, headers (including Authorization) and
// body are passed through unchanged, and the response is streamed with a flush
// per write. Nothing is added, decompressed or logged beyond one line per
// request (method, path without query, route, status, duration).
//
// The relay is deliberately isolated from the hub database, hooks and sessions.
// Its machine-token source is supplied by the caller as Config.TokenSource and
// used for the hub header. It owns its listener and goroutines, and a panic in
// one request is recovered so it affects only that request.
package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultPort is the relay's default loopback port.
	DefaultPort = 8803

	// AnthropicPrefix is the only route the relay forwards. It is removed
	// before the request reaches the hub gateway or Anthropic.
	AnthropicPrefix = "/anthropic"

	// RecordingPath is the relay path the client checks (doctor and status)
	// call to ask the hub gateway whether model calls are recorded. It goes
	// through the same token-adding hub route as a recorded model call and is
	// never sent to Anthropic on the hub route.
	RecordingPath = AnthropicPrefix + "/v1/crucible/recording"

	// MachineTokenHeader carries the machine token to the hub gateway. It is
	// added only on hub-routed requests and never logged.
	MachineTokenHeader = "X-Crucible-Machine-Token" //nolint:gosec // header name, not a credential

	// DefaultDirectURL is the only direct upstream. It is deliberately not
	// configurable: the request's Authorization header carries the user's
	// Claude sign-in token, which must only ever reach Anthropic.
	DefaultDirectURL = "https://api.anthropic.com"

	// DefaultProbeInterval is how often the relay checks the hub gateway.
	DefaultProbeInterval = 5 * time.Second
	// DefaultProbeTimeout bounds one hub health probe.
	DefaultProbeTimeout = 1 * time.Second

	// DefaultDrainTimeout is how long Serve waits after shutdown begins for
	// in-flight decrypted model calls to finish before cutting them. It must
	// stay below the service unit's TimeoutStopSec.
	DefaultDrainTimeout = 60 * time.Second
	// DrainTimeoutEnv overrides DefaultDrainTimeout with a Go duration string
	// such as "90s".
	DrainTimeoutEnv = "CRUCIBLE_RELAY_DRAIN_TIMEOUT"

	// DefaultShutdownGrace is how long Serve waits after shutdown begins before
	// closing blind tunnels, upgraded (101) connections and GET event streams.
	DefaultShutdownGrace = 2 * time.Second
	// DefaultMaxConcurrentConnections caps concurrent blind tunnels plus
	// decrypted connections. CONNECT above the cap is answered with 503.
	DefaultMaxConcurrentConnections = 512
	// DefaultTunnelIdleTimeout closes a blind tunnel with no bytes moving in
	// either direction.
	DefaultTunnelIdleTimeout = 10 * time.Minute
	// DefaultConnectDialTimeout bounds dialing a blind tunnel's upstream.
	DefaultConnectDialTimeout = 10 * time.Second

	// failuresToDirect and successesToHub are the consecutive probe results
	// that change the route.
	failuresToDirect = 2
	successesToHub   = 2

	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 1 << 20

	dialTimeout           = DefaultConnectDialTimeout
	tlsHandshakeTimeout   = 10 * time.Second
	idleConnTimeout       = 90 * time.Second
	expectContinueTimeout = 1 * time.Second

	// loopbackResolveTimeout bounds the DNS lookup used to refuse a CONNECT
	// whose host name resolves to a loopback address on the relay's own port.
	loopbackResolveTimeout = 500 * time.Millisecond
)

// hopByHopHeaders are the headers HTTP forbids forwarding.
var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// forwardingHeaders are stripped by ReverseProxy before Rewrite runs. They are
// restored from the inbound request when present; the relay never adds them.
var forwardingHeaders = []string{
	"Forwarded",
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
}

// Route is the path a request took.
type Route int

const (
	// RouteHub forwards through the hub gateway.
	RouteHub Route = iota
	// RouteDirect forwards straight to Anthropic.
	RouteDirect
	// RouteTunnel is a blind CONNECT tunnel to a host other than
	// api.anthropic.com:443.
	RouteTunnel
	// RouteMITM is a decrypted CONNECT connection to api.anthropic.com:443
	// (the individual requests inside it carry hub/direct in their own logs).
	RouteMITM
	// RouteRefused is a CONNECT request refused before a tunnel was made.
	RouteRefused
)

func (r Route) String() string {
	switch r {
	case RouteDirect:
		return "direct"
	case RouteTunnel:
		return "tunnel"
	case RouteMITM:
		return "mitm"
	case RouteRefused:
		return "refused"
	default:
		return "hub"
	}
}

// Config configures a relay Server.
type Config struct {
	// Port is the loopback port. It is used by Listen and by the managed unit.
	// Serve can also use an inherited listener, whose port may differ.
	Port int
	// HubURL is the hub gateway base, for example http://localhost:8801. Plain
	// http is allowed only for loopback hosts.
	HubURL string
	// TokenSource returns the machine token sent to the hub gateway as
	// X-Crucible-Machine-Token. It is called for each hub-routed request so a
	// reloaded token is picked up without a restart. Nil or an error means the
	// header is omitted; the token is never logged.
	TokenSource func() (string, error)
	// Log receives one line per request and one line per route change. Nil
	// discards them.
	Log io.Writer
	// ProbeInterval and ProbeTimeout are test seams. Zero uses the defaults.
	ProbeInterval time.Duration
	ProbeTimeout  time.Duration
	// DrainTimeout is how long Serve waits for in-flight requests to finish
	// after shutdown begins before cutting them. Zero means the duration in
	// CRUCIBLE_RELAY_DRAIN_TIMEOUT when set and valid, otherwise
	// DefaultDrainTimeout. Tests set a short value.
	DrainTimeout time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
	// CA is the constrained CA used to decrypt api.anthropic.com:443. Nil
	// loads or creates the CA in CADir, or in the default config folder when
	// CADir is also empty (lazily, on the first intercepted CONNECT).
	CA *CA
	// CADir is the folder holding ca.crt and ca.key. Ignored when CA is set.
	CADir string
	// DialTimeout and TLSHandshakeTimeout are test seams. Zero uses defaults.
	DialTimeout         time.Duration
	TLSHandshakeTimeout time.Duration
	// MaxConcurrentConnections is a test seam for the cap on concurrent blind
	// tunnels plus decrypted connections. Zero uses
	// DefaultMaxConcurrentConnections.
	MaxConcurrentConnections int
	// TunnelIdleTimeout is a test seam for the per-tunnel idle timeout. Zero
	// uses DefaultTunnelIdleTimeout.
	TunnelIdleTimeout time.Duration
	// ShutdownGrace is a test seam for how long Serve waits before closing
	// tunnels, upgrades and GET event streams. Zero uses DefaultShutdownGrace.
	ShutdownGrace time.Duration
}

// Server is the local relay HTTP handler.
type Server struct {
	hubURL          *url.URL
	directURL       *url.URL
	tokenSource     func() (string, error)
	log             io.Writer
	probeEvery      time.Duration
	probeFor        time.Duration
	now             func() time.Time
	health          *healthState
	hubProxy        *httputil.ReverseProxy
	directProxy     *httputil.ReverseProxy
	mitmHubProxy    *httputil.ReverseProxy
	mitmDirectProxy *httputil.ReverseProxy
	hubTransport    *http.Transport
	directTransport *http.Transport
	drainTimeout    time.Duration

	caMu     sync.Mutex
	ca       *CA
	caDir    string
	reg      *connRegistry
	port     atomic.Int64
	dialFor  time.Duration
	tlsFor   time.Duration
	life     *lifecycle
	maxConns int
	idleFor  time.Duration
	graceFor time.Duration

	// activeConns counts concurrent blind tunnels plus decrypted connections.
	activeConns atomic.Int64

	// inflight counts requests (including tunnels and inner MITM requests)
	// currently being served.
	inflight atomic.Int64

	// beforeProxy is a test seam: a panic here is recovered per request.
	beforeProxy func()
	// ticks is a test seam: it returns the channel on which probe ticks arrive
	// and a function that stops them. Nil means a real time.Ticker, so tests
	// can drive the probe loop from a fake clock.
	ticks func(time.Duration) (<-chan time.Time, func())
	// onProbe is a test seam: it is called with each probe result after the
	// route has been updated.
	onProbe func(ok bool)
}

// New returns a relay server for cfg. The direct upstream is always
// DefaultDirectURL; tests in this package replace the unexported directURL
// field with a local fake.
func New(cfg Config) (*Server, error) {
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("relay: port %d is outside 1-65535", cfg.Port)
	}
	hub, err := parseBaseURL(cfg.HubURL)
	if err != nil {
		return nil, fmt.Errorf("relay: hub gateway address: %w", err)
	}

	logOut := cfg.Log
	if logOut == nil {
		logOut = io.Discard
	}
	probeEvery := cfg.ProbeInterval
	if probeEvery <= 0 {
		probeEvery = DefaultProbeInterval
	}
	probeFor := cfg.ProbeTimeout
	if probeFor <= 0 {
		probeFor = DefaultProbeTimeout
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	drainTimeout := cfg.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = envDrainTimeout()
	}
	if drainTimeout <= 0 {
		drainTimeout = DefaultDrainTimeout
	}
	maxConns := cfg.MaxConcurrentConnections
	if maxConns <= 0 {
		maxConns = DefaultMaxConcurrentConnections
	}
	idleFor := cfg.TunnelIdleTimeout
	if idleFor <= 0 {
		idleFor = DefaultTunnelIdleTimeout
	}
	graceFor := cfg.ShutdownGrace
	if graceFor <= 0 {
		graceFor = DefaultShutdownGrace
	}

	s := &Server{
		hubURL:       hub,
		directURL:    mustParseURL(DefaultDirectURL),
		tokenSource:  cfg.TokenSource,
		log:          logOut,
		probeEvery:   probeEvery,
		probeFor:     probeFor,
		now:          now,
		health:       newHealthState(),
		drainTimeout: drainTimeout,
		ca:           cfg.CA,
		caDir:        strings.TrimSpace(cfg.CADir),
		reg:          newConnRegistry(),
		dialFor:      cfg.DialTimeout,
		tlsFor:       cfg.TLSHandshakeTimeout,
		life:         newLifecycle(),
		maxConns:     maxConns,
		idleFor:      idleFor,
		graceFor:     graceFor,
	}
	if s.dialFor <= 0 {
		s.dialFor = dialTimeout
	}
	if s.tlsFor <= 0 {
		s.tlsFor = tlsHandshakeTimeout
	}
	s.port.Store(int64(cfg.Port))
	if s.ca == nil && s.caDir != "" {
		ca, caErr := LoadOrCreateCA(s.caDir)
		if caErr != nil {
			return nil, caErr
		}
		s.ca = ca
	}
	s.hubTransport = s.newTrackedTransport()
	s.directTransport = s.newTrackedTransport()
	s.hubProxy = s.newProxy(func() *url.URL { return s.hubURL }, s.fallbackTransport(), false)
	s.directProxy = s.newProxy(func() *url.URL { return s.directURL }, s.directTransport, true)
	s.mitmHubProxy = s.newMITMProxy(s.fallbackTransport(), s.rewriteMITMHub)
	s.mitmDirectProxy = s.newMITMProxy(s.directTransport, s.rewriteMITMDirect)
	return s, nil
}

// ensureCA returns the relay's CA, loading or creating it on first use.
func (s *Server) ensureCA() (*CA, error) {
	s.caMu.Lock()
	defer s.caMu.Unlock()
	if s.ca != nil {
		return s.ca, nil
	}
	dir := s.caDir
	if dir == "" {
		var err error
		dir, err = DefaultCADir()
		if err != nil {
			return nil, err
		}
	}
	ca, err := LoadOrCreateCA(dir)
	if err != nil {
		return nil, err
	}
	s.ca = ca
	s.caDir = dir
	return ca, nil
}

// Handler returns the HTTP handler. Tests use it with httptest; Serve uses it
// behind a real listener.
func (s *Server) Handler() http.Handler { return s }

// Route reports the current health-based route.
func (s *Server) Route() Route { return s.health.route() }

// Serve accepts connections on ln until ctx is cancelled. It starts the health
// probe loop and owns the listener; it does not close a caller-supplied
// listener until shutdown.
//
// Shutdown is graceful. When ctx is cancelled, Serve first closes ln so this
// process stops accepting new connections. In the managed systemd setup ln is
// an inherited duplicate of the socket held by crucible.socket; closing this
// process's copy leaves the listening socket open in systemd, so connections
// that arrive during the drain wait in the kernel backlog for the next
// service process instead of being accepted by the draining one. Serve then
// waits for requests already in flight (including long SSE streams) to finish
// for up to the drain timeout. When the timeout expires, it cuts the remaining
// connections and logs only how many requests were cut. With a plain listener
// (no socket activation) closing ln makes new connections fail; requests
// already in flight are still drained the same way.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if addr, ok := ln.Addr().(*net.TCPAddr); ok && addr.Port > 0 {
		s.port.Store(int64(addr.Port))
	}
	probeCtx, stopProbes := context.WithCancel(ctx)
	defer stopProbes()
	go s.runProbes(probeCtx)

	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0),
	}

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ln)
	}()

	var serveErr error
	select {
	case serveErr = <-serveDone:
		// The listener failed or was closed externally.
		stopProbes()
	case <-ctx.Done():
		stopProbes()
		// Shutdown closes the listener first, so this process immediately
		// stops accepting new connections, then waits for active requests to
		// return to idle. Hijacked connections (CONNECT tunnels and upgraded
		// streams) are not tracked by net/http, so the loop below also waits
		// for the relay's own in-flight count and cuts the connection registry
		// when the drain limit expires.
		drainLimit := s.drainTimeout
		if drainLimit <= 0 {
			drainLimit = DefaultDrainTimeout
		}
		grace := s.graceFor
		if grace <= 0 {
			grace = DefaultShutdownGrace
		}
		if grace > drainLimit {
			grace = drainLimit
		}
		drainCtx, cancel := context.WithTimeout(context.Background(), drainLimit)
		defer cancel()
		s.life.beginShutdown()
		shutdownDone := make(chan struct{})
		go func() {
			_ = srv.Shutdown(drainCtx)
			close(shutdownDone)
		}()

		var tunnelsClosed, upgradesClosed, streamsClosed int
		asyncClosed := false
		graceDeadline := time.Now().Add(grace)
		closeAsync := func() {
			if asyncClosed {
				return
			}
			asyncClosed = true
			tunnelsClosed = s.life.closeTunnels()
			upgradesClosed = s.life.closeUpgrades()
			streamsClosed = s.life.closeEventStreams()
		}
		cutCalled := false
		cutRemaining := func() {
			cutCalled = true
			closeAsync()
			s.life.cutModelCalls()
			s.reg.closeAll()
			_ = srv.Close()
			<-shutdownDone
		}

		for {
			shutdownFinished := false
			select {
			case <-shutdownDone:
				shutdownFinished = true
			default:
			}
			if shutdownFinished && s.inflight.Load() == 0 {
				break
			}
			if !asyncClosed && !time.Now().Before(graceDeadline) {
				closeAsync()
			}
			if asyncClosed && s.life.activeModelCalls() == 0 {
				// Only recorded model calls are waited for past the grace
				// period; cut whatever else is left.
				cutRemaining()
				break
			}
			if drainCtx.Err() != nil {
				cutRemaining()
				break
			}
			select {
			case <-shutdownDone:
			case <-drainCtx.Done():
			case <-time.After(5 * time.Millisecond):
			}
		}
		if !cutCalled {
			// Let inner MITM servers finish flushing their final response bytes
			// and close idle connections gracefully.
			shutdownCtx, stopMITM := context.WithTimeout(context.Background(), time.Second)
			s.life.shutdownServers(shutdownCtx)
			stopMITM()
		}
		// Close idle hijacked/MITM connections so a clean drain does not leave
		// them behind.
		s.reg.closeAll()
		completed, cut := s.life.counts()
		s.logf("shutdown: tunnels closed %d, upgrades closed %d, event streams closed %d, model calls completed %d, model calls cut %d",
			tunnelsClosed, upgradesClosed, streamsClosed, completed, cut)
		serveErr = <-serveDone
	}

	if errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}
	return serveErr
}

// envDrainTimeout parses CRUCIBLE_RELAY_DRAIN_TIMEOUT. An unset, invalid or
// non-positive value returns zero so DefaultDrainTimeout applies.
func envDrainTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(DrainTimeoutEnv))
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// Listen opens the relay's loopback listener. It refuses any address other
// than 127.0.0.1.
func Listen(port int) (net.Listener, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("relay: port %d is outside 1-65535", port)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("relay: listen on 127.0.0.1:%d: %w", port, err)
	}
	return ln, nil
}

// ActivatedListener returns the listener systemd passed on fd 3 when
// LISTEN_FDS=1 and LISTEN_PID names this process. A wrong PID is ignored, so
// the caller falls back to listening itself. When no socket activation is
// present it returns activated false and a nil listener.
func ActivatedListener() (ln net.Listener, activated bool, err error) {
	if os.Getenv("LISTEN_FDS") != "1" {
		return nil, false, nil
	}
	pid, err := strconv.Atoi(os.Getenv("LISTEN_PID"))
	if err != nil || pid != os.Getpid() {
		return nil, false, nil
	}
	f := os.NewFile(uintptr(3), "crucible-relay")
	if f == nil {
		return nil, false, errors.New("relay: systemd passed fd 3 but it is not open")
	}
	defer func() { _ = f.Close() }()
	ln, err = net.FileListener(f)
	if err != nil {
		return nil, false, fmt.Errorf("relay: fd 3 is not a listener: %w", err)
	}
	return ln, true, nil
}

// ServeHTTP handles both the legacy /anthropic/* base-URL relay and CONNECT
// forward-proxy requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.inflight.Add(1)
	defer s.inflight.Add(-1)
	start := s.now()
	cw := &countingWriter{ResponseWriter: w}
	tracker := &routeTracker{}
	tracker.set(s.health.route())
	logPath := r.URL.Path

	defer func() {
		rec := recover()
		status := int(cw.status.Load())
		if status == 0 {
			status = http.StatusOK
		}
		target := sanitizeLogPath(logPath)
		if r.Method == http.MethodConnect {
			switch tracker.routeValue() {
			case RouteMITM:
				target = sanitizeLogPath(r.Host)
			case RouteTunnel:
				target = "opaque"
			default:
				target = "refused"
			}
		}
		if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
			// ReverseProxy raises ErrAbortHandler when the upstream body dies
			// mid-copy. Returning normally here would end the chunked response
			// cleanly, so the client would see a 200 that simply stops instead
			// of a broken connection. Log the request and re-panic so net/http
			// aborts the connection.
			s.logf("%s %s %s %d aborted %s",
				r.Method, target, tracker.routeValue(), status,
				time.Since(start).Round(time.Millisecond))
			panic(http.ErrAbortHandler)
		}
		if rec != nil {
			// A panic in one request must not affect the next. If nothing was
			// written yet, answer 502; otherwise the connection is already
			// committed and only the log line remains.
			if !cw.wroteHeader.Load() {
				writeError(cw, http.StatusBadGateway, "bad gateway")
				status = http.StatusBadGateway
			}
		}
		s.logf("%s %s %s %d %s",
			r.Method, target, tracker.routeValue(), status,
			time.Since(start).Round(time.Millisecond))
	}()

	if s.beforeProxy != nil {
		s.beforeProxy()
	}

	if r.Method == http.MethodConnect {
		s.handleConnect(cw, r, tracker)
		return
	}

	// A plain (absolute-form) proxy request, e.g. GET http://host/path, is not
	// supported: the proxy only tunnels HTTPS with CONNECT and keeps the
	// legacy /anthropic/* base-URL route.
	if isPlainProxyRequest(r) {
		cw.Header().Set("Allow", http.MethodConnect)
		writeError(cw, http.StatusMethodNotAllowed, "method not allowed: use CONNECT")
		return
	}

	if !strings.HasPrefix(r.URL.Path, AnthropicPrefix+"/") {
		writeError(cw, http.StatusNotFound, "not found")
		return
	}

	if r.Body != nil && r.Body != http.NoBody {
		r.Body = newRetryableBody(r.Body)
	}

	ctx := r.Context()
	if r.Method == http.MethodPost && r.URL.Path == AnthropicPrefix+"/v1/messages" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		mc := s.life.beginModelCall(cancel, nil)
		defer s.life.endModelCall(mc)
	}
	ctx = context.WithValue(ctx, trackerKey{}, tracker)
	r = r.WithContext(ctx)
	if tracker.routeValue() == RouteDirect {
		s.directProxy.ServeHTTP(cw, r)
		return
	}
	s.hubProxy.ServeHTTP(cw, r)
}

// isPlainProxyRequest reports whether r is in absolute-form proxy syntax
// rather than origin-form for the legacy base-URL route.
func isPlainProxyRequest(r *http.Request) bool {
	if r.URL != nil && (r.URL.Scheme != "" || r.URL.Host != "") {
		return true
	}
	uri := r.RequestURI
	return strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://") || strings.HasPrefix(uri, "HTTP://") || strings.HasPrefix(uri, "HTTPS://")
}

// runProbes checks the hub gateway every probeEvery until ctx is cancelled.
func (s *Server) runProbes(ctx context.Context) {
	ticks, stop := s.probeTicks()
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			s.noteProbe(s.probe(ctx))
		}
	}
}

// probeTicks returns the channel probe ticks arrive on. Tests replace ticks
// with a fake clock; otherwise it is a real ticker at probeEvery.
func (s *Server) probeTicks() (<-chan time.Time, func()) {
	if s.ticks != nil {
		return s.ticks(s.probeEvery)
	}
	ticker := time.NewTicker(s.probeEvery)
	return ticker.C, ticker.Stop
}

// probe reports whether the hub gateway answers GET /healthz with 200.
func (s *Server) probe(ctx context.Context) bool {
	pctx, cancel := context.WithTimeout(ctx, s.probeFor)
	defer cancel()
	url := strings.TrimRight(s.hubURL.String(), "/") + "/healthz"
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	client := &http.Client{
		Transport: s.hubTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// noteProbe records one probe result and logs a route change once.
func (s *Server) noteProbe(ok bool) {
	changed, route := s.health.observe(ok)
	if changed {
		s.logRoute(route)
	}
	if s.onProbe != nil {
		s.onProbe(ok)
	}
}

func (s *Server) logRoute(route Route) {
	if route == RouteDirect {
		s.logf("hub unreachable: sending model calls directly to Anthropic")
		return
	}
	s.logf("hub reachable again: sending model calls through the hub")
}

func (s *Server) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.log, "relay: "+format+"\n", args...)
}

// newProxy returns a ReverseProxy that forwards to upstream using the same
// rules as the hub gateway.
func (s *Server) newProxy(upstream func() *url.URL, transport http.RoundTripper, stripPrefix bool) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			s.rewriteTo(upstream(), pr, stripPrefix)
		},
		Transport:     transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			// The error can hold a URL with a query, a header or a body, so it
			// is neither logged nor returned.
			writeError(w, http.StatusBadGateway, "bad gateway")
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
}

// newMITMProxy returns a ReverseProxy for requests received on a decrypted
// CONNECT connection to api.anthropic.com:443.
func (s *Server) newMITMProxy(transport http.RoundTripper, rewrite func(*httputil.ProxyRequest)) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:        rewrite,
		Transport:      transport,
		ModifyResponse: s.modifyMITMResponse,
		FlushInterval:  -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			writeError(w, http.StatusBadGateway, "bad gateway")
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
}

// rewriteTo points the outbound request at upstream. The hub gateway expects
// the /anthropic prefix, so it is kept for the hub route and removed for the
// direct route. Everything else is left as received. Only hub-routed requests
// carry the machine token header.
func (s *Server) rewriteTo(upstream *url.URL, pr *httputil.ProxyRequest, stripPrefix bool) {
	setUpstream(upstream, pr)

	if stripPrefix {
		pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, AnthropicPrefix)
		if pr.In.URL.RawPath != "" {
			pr.Out.URL.RawPath = strings.TrimPrefix(pr.In.URL.RawPath, AnthropicPrefix)
		} else {
			pr.Out.URL.RawPath = ""
		}
	} else {
		pr.Out.URL.Path = pr.In.URL.Path
		pr.Out.URL.RawPath = pr.In.URL.RawPath
	}

	restoreForwardedRequest(pr)
	s.setMachineTokenHeader(pr.Out.Header, !stripPrefix)
}

// rewriteMITMHub forwards a decrypted request to the hub gateway. The hub
// gateway expects the /anthropic prefix, which is added when the client request
// (POST /v1/messages) does not already carry it.
func (s *Server) rewriteMITMHub(pr *httputil.ProxyRequest) {
	setUpstream(s.hubURL, pr)
	path := pr.In.URL.Path
	rawPath := pr.In.URL.RawPath
	if !strings.HasPrefix(path, AnthropicPrefix+"/") && path != AnthropicPrefix {
		pr.Out.URL.Path = AnthropicPrefix + path
		if rawPath != "" {
			pr.Out.URL.RawPath = AnthropicPrefix + rawPath
		} else {
			pr.Out.URL.RawPath = ""
		}
	} else {
		pr.Out.URL.Path = path
		pr.Out.URL.RawPath = rawPath
	}
	restoreForwardedRequest(pr)
	s.setMachineTokenHeader(pr.Out.Header, true)
}

// rewriteMITMDirect forwards a decrypted request straight to Anthropic (or the
// test direct upstream). The path is preserved.
func (s *Server) rewriteMITMDirect(pr *httputil.ProxyRequest) {
	setUpstream(s.directURL, pr)
	pr.Out.URL.Path = pr.In.URL.Path
	pr.Out.URL.RawPath = pr.In.URL.RawPath
	restoreForwardedRequest(pr)
	s.setMachineTokenHeader(pr.Out.Header, false)
}

// setMachineTokenHeader sets X-Crucible-Machine-Token for a hub-routed
// request, replacing any client-supplied value, and always removes it for a
// direct request so a machine token can only ever reach the hub gateway.
func (s *Server) setMachineTokenHeader(h http.Header, toHub bool) {
	h.Del(MachineTokenHeader)
	if !toHub || s.tokenSource == nil {
		return
	}
	token, err := s.tokenSource()
	if err != nil {
		return
	}
	if token = strings.TrimSpace(token); token != "" {
		h.Set(MachineTokenHeader, token)
	}
}

func setUpstream(upstream *url.URL, pr *httputil.ProxyRequest) {
	pr.Out.URL.Scheme = upstream.Scheme
	pr.Out.URL.Host = upstream.Host
	pr.Out.Host = upstream.Host
}

func restoreForwardedRequest(pr *httputil.ProxyRequest) {
	// ReverseProxy cleans unparsable query parameters before Rewrite. The
	// query must reach upstream byte for byte, so restore it.
	pr.Out.URL.RawQuery = pr.In.URL.RawQuery
	pr.Out.URL.ForceQuery = pr.In.URL.ForceQuery

	for _, name := range forwardingHeaders {
		if values, ok := pr.In.Header[name]; ok {
			pr.Out.Header[name] = append([]string(nil), values...)
		}
	}

	upgrade := ""
	preserveUpgrade := connectionHasToken(pr.In.Header.Values("Connection"), "upgrade")
	if preserveUpgrade {
		upgrade = pr.In.Header.Get("Upgrade")
		if upgrade != "" {
			pr.Out.Header.Set("Upgrade", upgrade)
		}
	}
	stripHopByHopHeaders(pr.Out.Header)
	stripConnectionHeaders(pr.Out.Header, pr.In.Header.Values("Connection"))
	if preserveUpgrade && upgrade != "" {
		pr.Out.Header.Set("Connection", "Upgrade")
		pr.Out.Header.Set("Upgrade", upgrade)
	}
}

func connectionHasToken(values []string, token string) bool {
	for _, value := range values {
		for _, name := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(name), token) {
				return true
			}
		}
	}
	return false
}

// fallbackTransport tries the hub first and, when dialling it fails before the
// body was read, retries the same request directly against Anthropic. Once any
// byte of the request reached the hub it is never re-sent.
func (s *Server) fallbackTransport() http.RoundTripper {
	return &fallbackTransport{
		hub:       s.hubTransport,
		direct:    s.directTransport,
		directURL: func() *url.URL { return s.directURL },
	}
}

type fallbackTransport struct {
	hub       *http.Transport
	direct    *http.Transport
	directURL func() *url.URL
}

func (t *fallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.hub.RoundTrip(req)
	if err == nil {
		return resp, nil
	}
	if !isDialError(err) || bodyWasRead(req.Body) {
		return nil, err
	}

	// Dialling failed before any request byte was sent, so retrying is safe:
	// nothing reached the hub and the body has not been consumed.
	if tracker := trackerFromContext(req.Context()); tracker != nil {
		tracker.set(RouteDirect)
	}
	clone := req.Clone(req.Context())
	direct := t.directURL()
	clone.URL.Scheme = direct.Scheme
	clone.URL.Host = direct.Host
	clone.Host = direct.Host
	// The hub request carried the machine token; Anthropic must never see it.
	clone.Header.Del(MachineTokenHeader)
	// The hub request kept the /anthropic prefix; Anthropic expects it
	// removed.
	clone.URL.Path = strings.TrimPrefix(clone.URL.Path, AnthropicPrefix)
	if clone.URL.RawPath != "" {
		clone.URL.RawPath = strings.TrimPrefix(clone.URL.RawPath, AnthropicPrefix)
	}
	resp, derr := t.direct.RoundTrip(clone)
	if derr != nil {
		closeRetryBody(req.Body)
		return nil, derr
	}
	return resp, nil
}

// isDialError reports whether err came from dialling the hub, before any
// request byte could have been sent.
func isDialError(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

// bodyWasRead reports whether the retryable request body has been consumed.
func bodyWasRead(body io.ReadCloser) bool {
	if rb, ok := body.(*retryableBody); ok {
		return rb.read.Load()
	}
	return false
}

// retryableBody lets the hub attempt close the body without closing the
// underlying reader when nothing was read, so the direct fallback can still
// stream it. The second close, or a close after a read, closes the underlying
// reader.
type retryableBody struct {
	rc     io.ReadCloser
	read   atomic.Bool
	closes atomic.Int32
	closed atomic.Bool
}

func newRetryableBody(rc io.ReadCloser) *retryableBody {
	return &retryableBody{rc: rc}
}

func (b *retryableBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.read.Store(true)
	}
	return n, err
}

func (b *retryableBody) Close() error {
	if b.read.Load() {
		return b.closeUnderlying()
	}
	if b.closes.Add(1) >= 2 {
		return b.closeUnderlying()
	}
	return nil
}

func (b *retryableBody) closeUnderlying() error {
	if b.closed.CompareAndSwap(false, true) {
		return b.rc.Close()
	}
	return nil
}

func closeRetryBody(body io.ReadCloser) {
	if rb, ok := body.(*retryableBody); ok {
		_ = rb.closeUnderlying()
	}
}

// routeTracker carries the route a request actually took. The fallback
// transport updates it when a hub request goes direct.
type routeTracker struct {
	route atomic.Int32
}

func (t *routeTracker) set(route Route) {
	// #nosec G115 -- Route has only two values, so int -> int32 is safe.
	t.route.Store(int32(route))
}
func (t *routeTracker) routeValue() Route {
	return Route(t.route.Load())
}

// trackerKey is the context key for a *routeTracker.
type trackerKey struct{}

func trackerFromContext(ctx context.Context) *routeTracker {
	tracker, _ := ctx.Value(trackerKey{}).(*routeTracker)
	return tracker
}

// healthState tracks the consecutive probe results and the current route.
type healthState struct {
	mu        sync.Mutex
	healthy   bool
	failures  int
	successes int
}

func newHealthState() *healthState {
	// Start optimistic: the hub is expected to be there, and a request that
	// finds it unreachable falls back for that request only.
	return &healthState{healthy: true}
}

func (h *healthState) route() Route {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.healthy {
		return RouteHub
	}
	return RouteDirect
}

func (h *healthState) observe(ok bool) (changed bool, route Route) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ok {
		h.failures = 0
		h.successes++
		if !h.healthy && h.successes >= successesToHub {
			h.healthy = true
			h.successes = 0
			return true, RouteHub
		}
		return false, h.currentLocked()
	}
	h.successes = 0
	h.failures++
	if h.healthy && h.failures >= failuresToDirect {
		h.healthy = false
		h.failures = 0
		return true, RouteDirect
	}
	return false, h.currentLocked()
}

func (h *healthState) currentLocked() Route {
	if h.healthy {
		return RouteHub
	}
	return RouteDirect
}

// newTrackedTransport returns an upstream transport. Compression is disabled so
// the relay neither adds Accept-Encoding nor decompresses; a gzip response
// reaches Claude Code byte for byte. No proxy is used, so the sign-in token
// cannot be diverted through an environment-configured proxy. Dialed
// connections are registered with the relay so a drain timeout can cut active
// streams promptly.
func (s *Server) newTrackedTransport() *http.Transport {
	return newTransportWithDialer(s.dialFor, s.reg)
}

func newTransportWithDialer(timeout time.Duration, reg *connRegistry) *http.Transport {
	if timeout <= 0 {
		timeout = dialTimeout
	}
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	var dialContext func(context.Context, string, string) (net.Conn, error)
	if reg != nil {
		dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return reg.track(conn), nil
		}
	} else {
		dialContext = dialer.DialContext
	}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       idleConnTimeout,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ExpectContinueTimeout: expectContinueTimeout,
		DisableCompression:    true,
	}
}

func stripHopByHopHeaders(h http.Header) {
	stripConnectionHeaders(h, h.Values("Connection"))
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}

func stripConnectionHeaders(h http.Header, connectionValues []string) {
	for _, value := range connectionValues {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message)
}

// sanitizeLogPath replaces control characters so one request cannot write more
// than one log line. The query string is not part of URL.Path.
func sanitizeLogPath(path string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, path)
}

func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic("relay: invalid URL: " + raw)
	}
	return u
}

// parseBaseURL validates a hub gateway base address. Plain http is allowed
// only for loopback hosts; there may be no query or fragment.
func parseBaseURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("address is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid address: %w", err)
	}
	switch u.Scheme {
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("plain http is allowed only for loopback hosts; use https for %q", u.Host)
		}
	case "https":
	default:
		return nil, fmt.Errorf("address must use http or https, not %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("address has no host")
	}
	if u.User != nil {
		return nil, errors.New("address must not contain a username or password")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("address must not have a query or fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path != "" {
		return nil, errors.New("address must not have a path")
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// countingWriter records the response status and body bytes and keeps the
// Flusher behaviour ReverseProxy needs to stream server-sent events promptly.
type countingWriter struct {
	http.ResponseWriter
	status      atomic.Int64
	wroteHeader atomic.Bool
	n           atomic.Int64
}

func (c *countingWriter) WriteHeader(code int) {
	if code >= 200 {
		c.status.CompareAndSwap(0, int64(code))
	}
	c.wroteHeader.Store(true)
	c.ResponseWriter.WriteHeader(code)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.wroteHeader.Store(true)
	c.status.CompareAndSwap(0, int64(http.StatusOK))
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *countingWriter) Unwrap() http.ResponseWriter {
	return c.ResponseWriter
}
