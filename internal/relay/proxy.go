package relay

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// handleConnect handles a CONNECT forward-proxy request. api.anthropic.com:443
// is decrypted with the constrained CA; every other host and port is a blind
// byte tunnel.
func (s *Server) handleConnect(w *countingWriter, r *http.Request, tracker *routeTracker) {
	authority := r.Host
	if authority == "" && r.URL != nil {
		authority = r.URL.Host
	}
	host, port, err := parseConnectAuthority(authority)
	if err != nil {
		tracker.set(RouteRefused)
		writeError(w, http.StatusBadRequest, "bad connect target")
		return
	}
	if s.isLoopbackTarget(host, port) {
		tracker.set(RouteRefused)
		writeError(w, http.StatusForbidden, "proxy loop refused: loopback targets are not allowed")
		return
	}
	if !s.reserveConnection() {
		tracker.set(RouteRefused)
		writeError(w, http.StatusServiceUnavailable, "too many connections")
		return
	}
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { s.activeConns.Add(-1) })
	}
	if isAnthropicHost(host) && port == 443 {
		tracker.set(RouteMITM)
		s.handleMITM(w, r, PermittedCAHost, release)
		return
	}
	tracker.set(RouteTunnel)
	s.handleTunnel(w, host, port, release)
}

// reserveConnection claims one slot in the concurrent tunnel + decrypted
// connection cap.
func (s *Server) reserveConnection() bool {
	for {
		cur := s.activeConns.Load()
		if s.maxConns > 0 && cur >= int64(s.maxConns) {
			return false
		}
		if s.activeConns.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// isAnthropicHost reports whether host is api.anthropic.com (case and trailing
// dot insensitive).
func isAnthropicHost(host string) bool {
	return strings.EqualFold(strings.TrimSuffix(host, "."), PermittedCAHost)
}

// parseConnectAuthority parses a CONNECT authority into a host and port. It
// rejects anything that is not host:port with a numeric port in 1-65535.
func parseConnectAuthority(authority string) (string, int, error) {
	authority = strings.TrimSpace(authority)
	if authority == "" || strings.ContainsAny(authority, " \t\r\n/@\\") {
		return "", 0, errors.New("relay: invalid CONNECT authority")
	}
	host, portText, err := net.SplitHostPort(authority)
	if err != nil {
		return "", 0, err
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/@\\") {
		return "", 0, errors.New("relay: invalid CONNECT host")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, errors.New("relay: invalid CONNECT port")
	}
	return host, port, nil
}

// isLoopbackTarget reports whether target is the relay itself through a
// loopback name. Refusing this prevents a CONNECT loop back into the relay.
// Besides literal loopback names and IPs it resolves other host names with
// net.DefaultResolver under a short timeout, so a DNS name for 127.0.0.1 or
// ::1 cannot be used to loop back either.
func (s *Server) isLoopbackTarget(host string, port int) bool {
	if int64(port) != s.port.Load() {
		return false
	}
	normalized := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if normalized == "" {
		return false
	}
	if normalized == "localhost" || strings.HasSuffix(normalized, ".localhost") {
		return true
	}
	if ip := net.ParseIP(normalized); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	ctx, cancel := context.WithTimeout(context.Background(), loopbackResolveTimeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, normalized)
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		if addr.IP != nil && (addr.IP.IsLoopback() || addr.IP.IsUnspecified()) {
			return true
		}
	}
	return false
}

// handleMITM accepts the CONNECT, performs the TLS server handshake presenting
// an in-memory leaf certificate for the requested host, and serves HTTP/1.1
// requests over the decrypted connection.
func (s *Server) handleMITM(w *countingWriter, r *http.Request, host string, release func()) {
	ca, err := s.ensureCA()
	if err != nil {
		release()
		writeError(w, http.StatusBadGateway, "proxy unavailable")
		return
	}
	tlsCfg, err := ca.TLSConfig(host)
	if err != nil {
		release()
		writeError(w, http.StatusBadGateway, "proxy unavailable")
		return
	}

	conn, rw, err := hijackResponse(w)
	if err != nil {
		release()
		writeError(w, http.StatusBadGateway, "bad gateway")
		return
	}
	tracked := s.reg.trackWithClose(conn, release)
	if _, err := tracked.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = tracked.Close()
		return
	}
	w.status.Store(http.StatusOK)
	w.wroteHeader.Store(true)

	var reader *bufio.Reader
	if rw != nil && rw.Reader != nil && rw.Reader.Buffered() > 0 {
		reader = rw.Reader
	}
	client := newBufferedConn(tracked, reader)
	tlsConn := tls.Server(client, tlsCfg)
	if err := tlsConn.SetDeadline(time.Now().Add(s.tlsFor)); err != nil {
		_ = tlsConn.Close()
		return
	}
	if err := tlsConn.HandshakeContext(r.Context()); err != nil {
		_ = tlsConn.Close()
		return
	}
	if err := tlsConn.SetDeadline(time.Time{}); err != nil {
		_ = tlsConn.Close()
		return
	}

	s.serveMITMConn(tlsConn)
}

// serveMITMConn feeds one decrypted connection to an http.Server so HTTP/1.1
// keep-alive, streaming, request parsing and WebSocket upgrades work normally.
func (s *Server) serveMITMConn(conn net.Conn) {
	mc := &mitmConn{conn: conn}
	ln := &singleConnListener{conn: conn}
	srv := &http.Server{
		Handler:           http.HandlerFunc(s.serveMITMRequest),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0),
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return context.WithValue(ctx, mitmConnKey{}, mc)
		},
	}
	srv.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateClosed, http.StateHijacked:
			s.life.removeServer(srv)
		}
	}
	s.life.addServer(srv)
	go func() {
		_ = srv.Serve(ln)
	}()
}

func isMessagesRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/v1/messages"
}

// isRecordingRequest reports whether r is the gateway's recording self-check,
// in either its proxied (/v1/crucible/recording) or legacy (/anthropic/...)
// form. It is routed to the hub like a recorded model call and never to
// Anthropic directly.
func isRecordingRequest(r *http.Request) bool {
	return r.URL.Path == "/v1/crucible/recording" || r.URL.Path == RecordingPath
}

func isEventStreamResponse(res *http.Response) bool {
	if res == nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(res.Header.Get("Content-Type"))), "text/event-stream")
}

// modifyMITMResponse classifies long-lived decrypted responses so shutdown can
// close them at the grace deadline and later log them by kind.
func (s *Server) modifyMITMResponse(res *http.Response) error {
	if res == nil || res.Request == nil {
		return nil
	}
	state := mitmRequestFromContext(res.Request.Context())
	if state == nil || state.entry != nil {
		return nil
	}
	if res.StatusCode == http.StatusSwitchingProtocols {
		state.entry = s.life.addUpgrade(newActiveRequest(state.cancel, state.conn))
		return nil
	}
	if state.method == http.MethodGet && isEventStreamResponse(res) {
		state.entry = s.life.addEventStream(newActiveRequest(state.cancel, state.conn))
	}
	return nil
}

// serveMITMRequest routes one decrypted request. POST /v1/messages and the
// recording self-check go to the hub gateway with the existing dial fallback;
// everything else goes direct to Anthropic.
func (s *Server) serveMITMRequest(w http.ResponseWriter, r *http.Request) {
	s.inflight.Add(1)
	defer s.inflight.Add(-1)
	start := s.now()
	cw := &countingWriter{ResponseWriter: w}
	tracker := &routeTracker{}
	isMessages := isMessagesRequest(r)
	isRecording := isRecordingRequest(r)
	routesHub := isMessages || isRecording
	if routesHub {
		tracker.set(s.health.route())
	} else {
		tracker.set(RouteDirect)
	}
	logPath := r.URL.Path

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	mc := mitmConnFromContext(r.Context())
	var closeConn func()
	if mc != nil {
		closeConn = mc.closeConn
	}
	state := &mitmRequestState{method: r.Method, cancel: cancel, conn: mc}
	ctx = context.WithValue(ctx, mitmRequestKey{}, state)
	if isMessages {
		modelCall := s.life.beginModelCall(cancel, closeConn)
		defer s.life.endModelCall(modelCall)
	}
	defer func() {
		if state.entry != nil {
			s.life.removeEntry(state.entry)
		}
	}()
	if routesHub {
		ctx = context.WithValue(ctx, trackerKey{}, tracker)
	}
	r = r.WithContext(ctx)

	defer func() {
		rec := recover()
		status := int(cw.status.Load())
		if status == 0 {
			status = http.StatusOK
		}
		if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
			s.logf("%s %s %s %d aborted %s",
				r.Method, sanitizeLogPath(logPath), tracker.routeValue(), status,
				time.Since(start).Round(time.Millisecond))
			panic(http.ErrAbortHandler)
		}
		if rec != nil {
			if !cw.wroteHeader.Load() {
				writeError(cw, http.StatusBadGateway, "bad gateway")
				status = http.StatusBadGateway
			}
		}
		s.logf("%s %s %s %d %s",
			r.Method, sanitizeLogPath(logPath), tracker.routeValue(), status,
			time.Since(start).Round(time.Millisecond))
	}()

	if routesHub {
		if s.health.route() == RouteDirect {
			tracker.set(RouteDirect)
			s.mitmDirectProxy.ServeHTTP(cw, r)
			return
		}
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = newRetryableBody(r.Body)
		}
		s.mitmHubProxy.ServeHTTP(cw, r)
		return
	}
	s.mitmDirectProxy.ServeHTTP(cw, r)
}

// handleTunnel opens a blind TCP tunnel to host:port and pipes bytes in both
// directions until either side closes or the tunnel is idle past its timeout.
func (s *Server) handleTunnel(w *countingWriter, host string, port int, release func()) {
	defer release()
	dialCtx, cancel := context.WithTimeout(context.Background(), s.dialFor)
	defer cancel()
	dialer := &net.Dialer{Timeout: s.dialFor, KeepAlive: 30 * time.Second}
	upstream, err := dialer.DialContext(dialCtx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		writeError(w, http.StatusBadGateway, "bad gateway")
		return
	}
	trackedUpstream := s.reg.track(upstream)
	defer func() { _ = trackedUpstream.Close() }()

	conn, rw, err := hijackResponse(w)
	if err != nil {
		writeError(w, http.StatusBadGateway, "bad gateway")
		return
	}
	trackedClient := s.reg.track(conn)
	defer func() { _ = trackedClient.Close() }()
	if _, err := trackedClient.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	w.status.Store(http.StatusOK)
	w.wroteHeader.Store(true)

	var reader *bufio.Reader
	if rw != nil && rw.Reader != nil && rw.Reader.Buffered() > 0 {
		reader = rw.Reader
	}
	client := newBufferedConn(trackedClient, reader)
	entry := &tunnelEntry{client: trackedClient, upstream: trackedUpstream}
	s.life.addTunnel(entry)
	idle := newTunnelIdleTimer(s.idleFor, entry.close)
	defer func() {
		idle.stop()
		s.life.removeTunnel(entry)
	}()
	pipeTunnel(&activityConn{Conn: client, idle: idle}, &activityConn{Conn: trackedUpstream, idle: idle})
}

func pipeTunnel(client, upstream net.Conn) {
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(upstream, client)
		closeWrite(upstream)
		done <- err
	}()
	go func() {
		_, err := io.Copy(client, upstream)
		closeWrite(client)
		done <- err
	}()
	first := <-done
	if first != nil {
		_ = client.Close()
		_ = upstream.Close()
	}
	second := <-done
	if second != nil {
		_ = client.Close()
		_ = upstream.Close()
	}
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

func hijackResponse(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w).Hijack()
}

// connRegistry tracks hijacked client connections, tunnels and upstream dialled
// connections so a drain timeout can cut them immediately.
type connRegistry struct {
	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

func newConnRegistry() *connRegistry {
	return &connRegistry{conns: map[*trackedConn]struct{}{}}
}

func (r *connRegistry) track(conn net.Conn) *trackedConn {
	return r.trackWithClose(conn, nil)
}

func (r *connRegistry) trackWithClose(conn net.Conn, onClose func()) *trackedConn {
	tc := &trackedConn{Conn: conn, reg: r, onClose: onClose}
	if r == nil {
		return tc
	}
	r.mu.Lock()
	if r.conns == nil {
		r.conns = map[*trackedConn]struct{}{}
	}
	r.conns[tc] = struct{}{}
	r.mu.Unlock()
	return tc
}

func (r *connRegistry) remove(tc *trackedConn) {
	if r == nil {
		return
	}
	r.mu.Lock()
	delete(r.conns, tc)
	r.mu.Unlock()
}

// closeAll closes every tracked connection and returns how many there were.
func (r *connRegistry) closeAll() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	list := make([]*trackedConn, 0, len(r.conns))
	for tc := range r.conns {
		list = append(list, tc)
	}
	r.mu.Unlock()
	for _, tc := range list {
		_ = tc.Close()
	}
	return len(list)
}

type trackedConn struct {
	net.Conn
	reg     *connRegistry
	onClose func()
	once    sync.Once
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		c.reg.remove(c)
		if c.onClose != nil {
			c.onClose()
		}
	})
	return err
}

func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

// bufferedConn preserves bytes net/http buffered after the CONNECT request
// headers before handing the connection to TLS or the tunnel.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func newBufferedConn(conn net.Conn, reader *bufio.Reader) *bufferedConn {
	return &bufferedConn{Conn: conn, reader: reader}
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	if c.reader != nil {
		if c.reader.Buffered() > 0 {
			return c.reader.Read(p)
		}
		c.reader = nil
	}
	return c.Conn.Read(p)
}

func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

// singleConnListener hands one connection to http.Server.Serve and then
// reports the listener closed, so the server handles just this connection
// while keep-alive, streaming and upgrades behave normally.
type singleConnListener struct {
	conn net.Conn
	mu   sync.Mutex
	sent bool
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.sent {
		l.sent = true
		return l.conn, nil
	}
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error   { return nil }
func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

// ProbeCONNECT is the self-check shared by the CLI gate, doctor and the service
// status reporter: it opens a loopback CONNECT to the relay for
// api.anthropic.com:443 and completes a TLS handshake verified against the
// crucible CA, requiring ALPN http/1.1.
func ProbeCONNECT(ctx context.Context, proxyAddr string, ca *CA) error {
	if ca == nil {
		return errors.New("relay: probe has no CA")
	}
	return probeCONNECTWithPool(ctx, proxyAddr, ca.Pool())
}

// ProbeCONNECTWithCertFile is ProbeCONNECT verified against the exact CA
// certificate PEM file named by NODE_EXTRA_CA_CERTS.
func ProbeCONNECTWithCertFile(ctx context.Context, proxyAddr, certFile string) error {
	pemData, err := os.ReadFile(certFile) // #nosec G304 -- path is the configured CA certificate.
	if err != nil {
		return fmt.Errorf("relay probe: read CA certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		return errors.New("relay probe: CA certificate is not valid PEM")
	}
	return probeCONNECTWithPool(ctx, proxyAddr, pool)
}

func probeCONNECTWithPool(ctx context.Context, proxyAddr string, pool *x509.CertPool) error {
	if pool == nil {
		return errors.New("relay probe: no root pool")
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return fmt.Errorf("relay probe: dial relay: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	if _, err := io.WriteString(conn, "CONNECT "+PermittedCAHost+":443 HTTP/1.1\r\nHost: "+PermittedCAHost+":443\r\n\r\n"); err != nil {
		return fmt.Errorf("relay probe: send CONNECT: %w", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("relay probe: read CONNECT reply: %w", err)
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 2 || fields[1] != "200" {
		return fmt.Errorf("relay probe: CONNECT answered %q", sanitizeStatusLine(statusLine))
	}
	for {
		line, readErr := br.ReadString('\n')
		if readErr != nil {
			return fmt.Errorf("relay probe: read CONNECT headers: %w", readErr)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	tlsConn := tls.Client(conn, &tls.Config{
		RootCAs:    pool,
		ServerName: PermittedCAHost,
		NextProtos: []string{"http/1.1"},
		MinVersion: tls.VersionTLS12,
	})
	defer func() { _ = tlsConn.Close() }()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("relay probe: TLS handshake: %w", err)
	}
	state := tlsConn.ConnectionState()
	if state.NegotiatedProtocol != "http/1.1" {
		return fmt.Errorf("relay probe: ALPN protocol %q, want http/1.1", state.NegotiatedProtocol)
	}
	if len(state.PeerCertificates) == 0 {
		return errors.New("relay probe: no peer certificate")
	}
	leaf := state.PeerCertificates[0]
	if len(leaf.IPAddresses) != 0 {
		return errors.New("relay probe: leaf certificate has an IP address SAN")
	}
	found := false
	for _, name := range leaf.DNSNames {
		if strings.EqualFold(name, PermittedCAHost) {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("relay probe: leaf certificate is not valid for %s", PermittedCAHost)
	}
	return nil
}

func sanitizeStatusLine(line string) string {
	return sanitizeLogPath(strings.TrimSpace(line))
}
