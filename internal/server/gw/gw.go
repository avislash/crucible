package gw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avislash/crucible/internal/server/store"
)

const (
	// defaultUpstreamURL is the only upstream the gateway ever contacts. It is
	// deliberately not configurable: the request's Authorization header carries
	// the user's Claude sign-in token, which must only ever reach Anthropic.
	defaultUpstreamURL = "https://api.anthropic.com"

	// anthropicPrefix is the route prefix Claude Code is pointed at. It is
	// removed before forwarding.
	anthropicPrefix = "/anthropic"

	// RecordingPath is the gateway path the doctor and status checks call to
	// ask whether this machine's model calls would be recorded. It is answered
	// locally and never forwarded upstream.
	RecordingPath = anthropicPrefix + "/v1/crucible/recording"

	// recordingCheckLimit is how many recording checks one remote address may
	// make per recordingCheckWindow.
	recordingCheckLimit  = 10
	recordingCheckWindow = time.Minute

	// readHeaderTimeout bounds how long a client may take to send request
	// headers. There is deliberately no read, write or response-header timeout:
	// a model call can take minutes before and while streaming, and a client
	// disconnect cancels the upstream request.
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second

	dialTimeout           = 10 * time.Second
	tlsHandshakeTimeout   = 10 * time.Second
	idleConnTimeout       = 90 * time.Second
	expectContinueTimeout = 1 * time.Second

	// MachineTokenHeader carries the local relay's machine token to the hub
	// gateway. It is always stripped before a request is forwarded upstream.
	MachineTokenHeader = "X-Crucible-Machine-Token" //nolint:gosec // header name, not a credential
)

// hopByHopHeaders are the headers HTTP forbids forwarding. They are removed
// from requests and responses, along with any header named in Connection.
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

// forwardingHeaders are stripped by httputil.ReverseProxy before Rewrite runs
// so a client cannot spoof them. They are ordinary client headers here, so
// they are restored from the inbound request when present. The gateway never
// adds them itself.
var forwardingHeaders = []string{
	"Forwarded",
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
}

// TokenLookup is the part of the hub store the gateway uses to authenticate
// the relay's machine tokens. *store.Postgres implements it through
// MachineByTokenHash, the same lookup /v1/events uses.
type TokenLookup interface {
	MachineByTokenHash(ctx context.Context, tokenHash []byte) (store.Machine, error)
}

// Config configures a Server. There is no upstream setting: see
// defaultUpstreamURL.
type Config struct {
	// Log receives one line per request. Nil discards it. Request content is
	// never written to it.
	Log io.Writer
	// Sink receives model-call events recorded on the side. Nil disables
	// recording while forwarding stays unchanged.
	Sink Sink
	// Payloads stores redacted, pseudonymized request and response payloads.
	// Nil disables payload storage while forwarding and events stay unchanged.
	Payloads PayloadSink
	// Tokens authenticates the X-Crucible-Machine-Token header against the
	// hub's machine tokens. Nil (or a failed lookup) means no call is recorded;
	// forwarding is never refused.
	Tokens TokenLookup
	// Now returns the current time for the recording-check rate limit. Nil
	// means time.Now.
	Now func() time.Time
}

type recordingCheckLimitEntry struct {
	window time.Time
	count  int
}

// Server is the crucible-gw HTTP handler.
type Server struct {
	log       io.Writer
	sink      Sink
	payloads  PayloadSink
	tokens    TokenLookup
	now       func() time.Time
	upstream  *url.URL
	transport *http.Transport
	proxy     *httputil.ReverseProxy

	gap *gapTracker

	recordingLimitMu sync.Mutex
	recordingLimit   map[string]recordingCheckLimitEntry
}

// New returns the gateway handler. The upstream is always Anthropic; tests in
// this package replace the unexported upstream field with a local fake.
func New(cfg Config) *Server {
	logOut := cfg.Log
	if logOut == nil {
		logOut = io.Discard
	}
	s := &Server{
		log:            logOut,
		sink:           cfg.Sink,
		payloads:       cfg.Payloads,
		tokens:         cfg.Tokens,
		now:            cfg.Now,
		upstream:       mustParseURL(defaultUpstreamURL),
		transport:      newTransport(),
		gap:            newGapTracker(cfg.Sink, logOut),
		recordingLimit: make(map[string]recordingCheckLimitEntry),
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.proxy = &httputil.ReverseProxy{
		Rewrite:        s.rewrite,
		ModifyResponse: s.modifyResponse,
		Transport:      s.transport,
		FlushInterval:  -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			// The error can hold a URL with a query, a header or a body, so it
			// is neither logged nor returned.
			if rec := recorderFromContext(r.Context()); rec != nil {
				rec.markGatewayFailed()
			}
			writeError(w, http.StatusBadGateway, "bad gateway")
		},
		// ReverseProxy would otherwise log proxy errors, including the error
		// text, on its own logger.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	return s
}

// ServeHTTP routes GET /healthz, forwards everything under /anthropic/, and
// answers 404 for everything else. /anthropic without the trailing slash is
// not forwarded and gets 404.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	cw := &countingWriter{ResponseWriter: w}
	cr := &countingReadCloser{ReadCloser: r.Body}
	if cr.ReadCloser == nil {
		cr.ReadCloser = http.NoBody
	}
	r.Body = cr

	var rec *recorder
	var unrecorded *unrecordedRequest
	if (s.sink != nil || s.payloads != nil) &&
		r.Method == http.MethodPost && r.URL.Path == anthropicPrefix+"/v1/messages" {
		machine, cause := s.authenticateRecording(r.Context(), r.Header.Get(MachineTokenHeader))
		if cause != "" {
			if s.sink != nil {
				unrecorded = newUnrecordedRequest(cause, machine, r.Header.Get("X-Claude-Code-Session-Id"))
				cr.ReadCloser = &captureTee{ReadCloser: cr.ReadCloser, capture: &unrecorded.capture}
			}
		} else {
			rec = newRecorder(r.Context(), s.sink, s.payloads, s.log, start, r.Header.Get("X-Claude-Code-Session-Id"))
			rec.machine = machine.Machine
			rec.anthropicBeta = strings.Join(r.Header.Values("Anthropic-Beta"), ",")
			cr.ReadCloser = &requestTee{ReadCloser: cr.ReadCloser, rec: rec}
			cw.onWriteError = rec.markClientCancelled
			r = r.WithContext(withRecorder(r.Context(), rec))
		}
	}

	defer func() {
		status := cw.status.Load()
		if status == 0 {
			status = int64(http.StatusOK)
		}
		s.logf("%s %s %d %s %dB in %dB out",
			r.Method, sanitizeLogPath(r.URL.Path), status,
			time.Since(start).Round(time.Millisecond), cr.n.Load(), cw.n.Load())
		if rec != nil {
			rec.finish()
		}
		if unrecorded != nil {
			unrecorded.finish(s.gap)
		}
	}()

	if r.URL.Path == "/healthz" {
		if r.Method != http.MethodGet {
			cw.Header().Set("Allow", http.MethodGet)
			writeError(cw, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		cw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		cw.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(cw, "ok")
		return
	}

	if r.URL.Path == RecordingPath {
		s.serveRecordingCheck(cw, r)
		return
	}

	if !strings.HasPrefix(r.URL.Path, anthropicPrefix+"/") {
		writeError(cw, http.StatusNotFound, "not found")
		return
	}

	s.proxy.ServeHTTP(cw, r)
}

type recordingStatusReply struct {
	Recording bool   `json:"recording"`
	Cause     string `json:"cause"`
	Machine   string `json:"machine"`
}

// serveRecordingCheck answers whether a model call carrying this machine token
// would be recorded. It is local to the gateway and never forwarded upstream.
func (s *Server) serveRecordingCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.allowRecordingCheck(r.RemoteAddr) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	machine, cause := s.authenticateRecording(r.Context(), r.Header.Get(MachineTokenHeader))
	name := machineName(machine)
	if name == "" {
		name = "unknown"
	}
	reply := recordingStatusReply{
		Recording: cause == "",
		Cause:     string(cause),
		Machine:   name,
	}
	body, err := json.Marshal(reply)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// allowRecordingCheck applies a fixed-window limit per remote address.
func (s *Server) allowRecordingCheck(remoteAddr string) bool {
	key := remoteAddressKey(remoteAddr)
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	s.recordingLimitMu.Lock()
	defer s.recordingLimitMu.Unlock()
	if s.recordingLimit == nil {
		s.recordingLimit = make(map[string]recordingCheckLimitEntry)
	}
	entry, ok := s.recordingLimit[key]
	if !ok || !now.Before(entry.window.Add(recordingCheckWindow)) {
		s.recordingLimit[key] = recordingCheckLimitEntry{window: now, count: 1}
		return true
	}
	if entry.count >= recordingCheckLimit {
		return false
	}
	entry.count++
	s.recordingLimit[key] = entry
	return true
}

func remoteAddressKey(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// modifyResponse installs the response side copy without touching the bytes the
// client receives. The recorder comes from the inbound request's context, which
// ReverseProxy carries onto the outbound request.
func (s *Server) modifyResponse(resp *http.Response) error {
	if rec := recorderFromContext(resp.Request.Context()); rec != nil && resp.Body != nil {
		rec.startResponse(resp)
		resp.Body = &responseTee{ReadCloser: resp.Body, rec: rec}
	}
	return nil
}

// rewrite points the outbound request at the fixed upstream and removes the
// /anthropic prefix. Everything else is left as received.
func (s *Server) rewrite(pr *httputil.ProxyRequest) {
	pr.Out.URL.Scheme = s.upstream.Scheme
	pr.Out.URL.Host = s.upstream.Host
	pr.Out.Host = s.upstream.Host

	pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, anthropicPrefix)
	if pr.In.URL.RawPath != "" {
		pr.Out.URL.RawPath = strings.TrimPrefix(pr.In.URL.RawPath, anthropicPrefix)
	} else {
		pr.Out.URL.RawPath = ""
	}

	// ReverseProxy cleans unparsable query parameters before calling Rewrite.
	// Claude Code's query must reach upstream byte for byte, so restore it.
	pr.Out.URL.RawQuery = pr.In.URL.RawQuery
	pr.Out.URL.ForceQuery = pr.In.URL.ForceQuery

	// ReverseProxy strips client-provided forwarding headers to prevent
	// spoofing. Forward them unchanged when the client sent them; never add
	// any that were absent.
	for _, name := range forwardingHeaders {
		if values, ok := pr.In.Header[name]; ok {
			pr.Out.Header[name] = append([]string(nil), values...)
		}
	}

	// ReverseProxy removes hop-by-hop headers, but re-adds Te: trailers and
	// the upgrade headers in some cases. The brief requires all of them
	// dropped, so strip once more.
	stripHopByHopHeaders(pr.Out.Header)
	// ReverseProxy also removed the headers named in the inbound Connection
	// header before Rewrite; restoring a forwarding header can bring one back.
	// Drop those again so a client cannot mark any header hop-by-hop and have
	// it forwarded anyway.
	stripConnectionHeaders(pr.Out.Header, pr.In.Header.Values("Connection"))

	// The gateway records the reply on the side by decoding it with the
	// standard library, which handles gzip, deflate and identity but not br or
	// zstd. Ask upstream for only what it can decode instead of forwarding the
	// client's preference. The response still reaches the client unchanged,
	// still compressed if upstream chooses gzip. Set this after stripping
	// connection-named headers so the request cannot drop it.
	pr.Out.Header.Set("Accept-Encoding", "gzip, identity")

	// The machine token authenticates the relay to this gateway only; it must
	// never reach Anthropic, whether it was valid, missing or spoofed.
	pr.Out.Header.Del(MachineTokenHeader)
}

// authenticateRecording resolves the machine token that authorizes side
// recording. An empty cause means the token belongs to a live non-internal
// machine. Failures are returned as short fixed labels; the token is never
// logged or included in a cause. The store is consulted on every call and
// nothing is cached, so a revocation or removal takes effect on the next model
// call even when it happened in another process.
func (s *Server) authenticateRecording(ctx context.Context, token string) (store.Machine, recordingCause) {
	if token == "" {
		return store.Machine{}, RecordingCauseMissingToken
	}
	if s.tokens == nil {
		return store.Machine{}, RecordingCauseLookupError
	}
	m, err := s.tokens.MachineByTokenHash(ctx, store.HashToken(token))
	switch {
	case err == nil:
		cause := recordingCause("")
		if m.Internal {
			cause = RecordingCauseInternalToken
		}
		return m, cause
	case errors.Is(err, store.ErrMachineNotFound):
		return store.Machine{}, RecordingCauseInvalidToken
	case errors.Is(err, store.ErrMachineRevoked):
		// Keep whichever machine the lookup identified, if any; the real store
		// returns none for a revoked token.
		return m, RecordingCauseRevoked
	default:
		return store.Machine{}, RecordingCauseLookupError
	}
}

// newTransport returns the upstream transport. Compression is disabled so the
// gateway neither adds Accept-Encoding nor decompresses: a gzip response
// reaches the client byte for byte, and the request's explicit Accept-Encoding
// reaches upstream as set by rewrite. No proxy is used, so the sign-in token
// cannot be diverted through an environment-configured proxy. TLS verification
// stays at its default (on).
func newTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       idleConnTimeout,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ExpectContinueTimeout: expectContinueTimeout,
		DisableCompression:    true,
	}
}

// stripHopByHopHeaders removes the headers named in Connection and the known
// hop-by-hop headers. Connection is read before it is removed.
func stripHopByHopHeaders(h http.Header) {
	stripConnectionHeaders(h, h.Values("Connection"))
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}

// stripConnectionHeaders removes every header named in the given Connection
// values. Names are matched case-insensitively by Header.Del.
func stripConnectionHeaders(h http.Header, connectionValues []string) {
	for _, value := range connectionValues {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
}

// writeError writes one short fixed string. Request content is never echoed
// because it can hold private data.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message)
}

// sanitizeLogPath replaces control characters so one request can never write
// more than one log line. The query string is not part of URL.Path.
func sanitizeLogPath(path string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, path)
}

func (s *Server) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.log, "gw: "+format+"\n", args...)
}

func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		// The value is a compile-time constant, so this cannot happen.
		panic("gw: invalid upstream URL: " + raw)
	}
	return u
}

// countingWriter records the response status and body bytes for the one log
// line per request. It keeps the Flusher behaviour ReverseProxy needs to
// stream server-sent events promptly.
type countingWriter struct {
	http.ResponseWriter
	status       atomic.Int64
	n            atomic.Int64
	onWriteError func()
}

func (c *countingWriter) WriteHeader(code int) {
	if code >= 200 {
		c.status.CompareAndSwap(0, int64(code))
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.status.CompareAndSwap(0, int64(http.StatusOK))
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(int64(n))
	if err != nil && c.onWriteError != nil {
		c.onWriteError()
	}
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

// countingReadCloser counts the request body bytes read by the transport.
// Reads can happen on the transport's writer goroutine, so the counter is
// atomic.
type countingReadCloser struct {
	io.ReadCloser
	n atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// NewHTTPServer returns an http.Server for the gateway. Only ReadHeaderTimeout
// is set: a model call can take minutes before and while streaming, so there
// is no read, write or response-header timeout. errOut must not receive request
// content; net/http's error log carries only connection-level errors.
func NewHTTPServer(addr string, handler http.Handler, errOut io.Writer) *http.Server {
	if errOut == nil {
		errOut = io.Discard
	}
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          log.New(errOut, "crucible server gw: ", 0),
	}
}
