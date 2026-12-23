package termrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/session"
)

const (
	// DefaultPollInterval is how often the client checks the runtime folder for
	// session changes.
	DefaultPollInterval = time.Second
	// DefaultInitialBackoff is the first reconnect delay after the relay link
	// drops.
	DefaultInitialBackoff = 250 * time.Millisecond
	// DefaultMaxBackoff is the longest reconnect delay.
	DefaultMaxBackoff = 60 * time.Second
	// writeTimeout bounds one frame write.
	writeTimeout = 10 * time.Second
	// dialTimeout bounds the WebSocket handshake.
	dialTimeout = 10 * time.Second
	// tokenRetryInterval is how often an unpaired client asks its token source
	// again.
	tokenRetryInterval = 60 * time.Second
	// pingInterval is the application-level keepalive period.
	pingInterval = 20 * time.Second
	// inputQueueDepth bounds input frames buffered per view before the stream
	// is abandoned.
	inputQueueDepth = 64
	// resizeQueueDepth bounds queued resizes per view.
	resizeQueueDepth = 4
	// tokenPollInterval bounds how long a backoff sleep goes without re-reading
	// the token source, so a changed token file is noticed even without a
	// notification.
	tokenPollInterval = 2 * time.Second
)

// errUnauthorized marks a hub that refused the machine token.
var errUnauthorized = errors.New("termrelay: unauthorized")

// Config configures the relay client. HubURL and TokenSource are required.
type Config struct {
	// HubURL is the hub base address, for example http://127.0.0.1:8800.
	HubURL string
	// RuntimeDir is the session runtime folder. Empty means session.RuntimeDir().
	RuntimeDir string
	// TokenSource returns the machine token for HubURL. A missing token is
	// reported by returning "" and nil, and the client waits for pairing.
	TokenSource func() (string, error)
	// Access reports whether browser terminal access from the hub is allowed
	// right now. While it returns false the client does not dial, and any Open
	// frame on an existing link is refused with the protocol's "denied"
	// result. Nil means allowed.
	Access func() bool
	// Log receives one line per relay event. Nil discards them.
	Log io.Writer
	// PollInterval is how often sessions are checked. Zero means
	// DefaultPollInterval.
	PollInterval time.Duration
	// InitialBackoff and MaxBackoff configure reconnects. Zero values use the
	// defaults.
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

// Client keeps one outbound relay link to the hub and serves views on the local
// session holders.
type Client struct {
	hubURL         string
	runtimeDir     string
	tokenSource    func() (string, error)
	log            io.Writer
	pollInterval   time.Duration
	initialBackoff time.Duration
	maxBackoff     time.Duration
	// tokenChanged wakes a sleeping backoff or token wait after a re-pair.
	tokenChanged chan struct{}
	// access reports whether browser terminal access is currently allowed.
	access func() bool
	// accessChanged wakes a sleeping backoff or access wait after the setting
	// changed, and tells a live link to stop when access turns off.
	accessChanged chan struct{}
	// httpClient is used for the WebSocket dial. Proxy is nil so a local
	// HTTPS_PROXY cannot divert the machine token.
	httpClient *http.Client
}

// New returns a relay client. It does not connect; Run does.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.HubURL) == "" {
		return nil, errors.New("termrelay: hub address is required")
	}
	if cfg.TokenSource == nil {
		return nil, errors.New("termrelay: machine token source is required")
	}
	runtimeDir := cfg.RuntimeDir
	if runtimeDir == "" {
		var err error
		runtimeDir, err = session.RuntimeDir()
		if err != nil {
			return nil, err
		}
	}
	log := cfg.Log
	if log == nil {
		log = io.Discard
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	initial := cfg.InitialBackoff
	if initial <= 0 {
		initial = DefaultInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}
	if maxBackoff < initial {
		maxBackoff = initial
	}
	httpClient := &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   dialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout: dialTimeout,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &Client{
		hubURL:         strings.TrimRight(cfg.HubURL, "/"),
		runtimeDir:     runtimeDir,
		tokenSource:    cfg.TokenSource,
		log:            log,
		pollInterval:   poll,
		initialBackoff: initial,
		maxBackoff:     maxBackoff,
		tokenChanged:   make(chan struct{}, 1),
		access:         cfg.Access,
		accessChanged:  make(chan struct{}, 1),
		httpClient:     httpClient,
	}, nil
}

// NotifyTokenChanged tells a running client that the stored machine token may
// have changed. It wakes any backoff or token wait so a re-pair reconnects
// immediately with the new token, and it never blocks.
func (c *Client) NotifyTokenChanged() {
	select {
	case c.tokenChanged <- struct{}{}:
	default:
	}
}

// NotifyAccessChanged tells a running client that the browser terminal access
// setting may have changed. It wakes any access wait or backoff and makes a
// live link close promptly when access turned off. It never blocks.
func (c *Client) NotifyAccessChanged() {
	select {
	case c.accessChanged <- struct{}{}:
	default:
	}
}

// accessAllowed reports whether browser terminal access is currently allowed.
func (c *Client) accessAllowed() bool {
	return c.access == nil || c.access()
}

// waitAccess blocks while browser terminal access is off. It reports false
// only when ctx ends. With no access gate it returns immediately.
func (c *Client) waitAccess(ctx context.Context) bool {
	if c.access == nil {
		return true
	}
	logged := false
	for {
		if c.access() {
			return true
		}
		if !logged {
			c.logf("browser terminal access is off; waiting")
			logged = true
		}
		timer := time.NewTimer(tokenPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-c.accessChanged:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Run keeps a relay link open until ctx is cancelled. A dropped link is
// retried with exponential backoff from the initial delay to the maximum. Run
// never panics out; a panic is logged and the relay stops.
func (c *Client) Run(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			// The panic value is not logged: it could in principle carry
			// terminal content.
			c.logf("stopped after panic")
		}
	}()

	backoff := c.initialBackoff
	unauthorizedLogged := false
	for {
		if ctx.Err() != nil {
			return
		}
		if !c.waitAccess(ctx) {
			return
		}
		token, ok := c.waitToken(ctx)
		if !ok {
			return
		}
		if !c.accessAllowed() {
			backoff = c.initialBackoff
			continue
		}
		started := time.Now()
		connected, err := c.runLink(ctx, token)
		if ctx.Err() != nil {
			return
		}
		if !c.accessAllowed() {
			// Access was turned off while the link was up. Do not treat the
			// close as a failure or back off; wait for access to return.
			backoff = c.initialBackoff
			unauthorizedLogged = false
			continue
		}
		if connected {
			unauthorizedLogged = false
		}
		if err != nil {
			if errors.Is(err, errUnauthorized) {
				if !unauthorizedLogged {
					c.logf("%s", clientcfg.RevokedTokenMessage)
					unauthorizedLogged = true
				}
			} else {
				c.logf("link closed: %v", session.Sanitize(err.Error()))
			}
		}
		if time.Since(started) >= time.Second {
			backoff = c.initialBackoff
		}
		woken, ok := c.sleepBackoff(ctx, backoff, token)
		if !ok {
			return
		}
		if woken {
			// A re-pair or access notification: retry immediately.
			backoff = c.initialBackoff
			unauthorizedLogged = false
			continue
		}
		backoff *= 2
		if backoff > c.maxBackoff {
			backoff = c.maxBackoff
		}
	}
}

// waitToken blocks until the token source yields a non-empty token. It logs the
// unpaired state once per wait. A re-pair notification wakes the wait at once.
func (c *Client) waitToken(ctx context.Context) (string, bool) {
	logged := false
	for {
		token, err := c.tokenSource()
		if err == nil && token != "" {
			return token, true
		}
		if !logged {
			c.logf("waiting for a machine token; run crucible pair")
			logged = true
		}
		timer := time.NewTimer(tokenRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false
		case <-c.tokenChanged:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// runLink dials the hub, announces the current sessions, and serves opens
// until the connection ends. connected reports whether a link was established.
func (c *Client) runLink(ctx context.Context, token string) (bool, error) {
	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	conn, resp, err := websocket.Dial(dialCtx, c.hubURL+"/v1/relay", &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the response body.
		HTTPClient: c.httpClient,
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	cancelDial()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return false, errUnauthorized
		}
		return false, err
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(int64(MaxFramePayload + 5))

	linkCtx, linkCancel := context.WithCancel(ctx)
	defer linkCancel()
	l := &link{
		client:   c,
		conn:     conn,
		ctx:      linkCtx,
		cancel:   linkCancel,
		sessions: c.listSessions(),
		streams:  make(map[uint32]*clientStream),
	}

	if err := l.send(TypeHello, 0, mustJSON(Hello{Version: Version, Sessions: l.sessionsSnapshot()})); err != nil {
		return false, err
	}
	c.logf("connected; announcing %d session(s)", len(l.sessionsSnapshot()))

	go l.watchSessions()
	go l.pingLoop()
	if c.access != nil {
		go l.watchAccess()
	}

	err = l.readLoop()
	linkCancel()
	l.closeAllStreams()
	return true, err
}

// link is one live relay connection.
type link struct {
	client *Client
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	writeMu sync.Mutex
	mu      sync.Mutex
	// sessions is the announced list, guarded by mu.
	sessions []SessionInfo
	// streams maps hub-chosen stream ids to views, guarded by mu.
	streams map[uint32]*clientStream
}

// send writes one binary frame to the hub.
func (l *link) send(typ byte, stream uint32, payload []byte) error {
	data, err := EncodeFrame(Frame{Type: typ, Stream: stream, Payload: payload})
	if err != nil {
		return err
	}
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(l.ctx, writeTimeout)
	defer cancel()
	return l.conn.Write(ctx, websocket.MessageBinary, data)
}

// readLoop dispatches hub frames until the connection ends.
func (l *link) readLoop() error {
	for {
		typ, data, err := l.conn.Read(l.ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageBinary {
			return errors.New("termrelay: non-binary frame")
		}
		fr, err := DecodeFrame(data)
		if err != nil {
			return err
		}
		switch fr.Type {
		case TypeOpen:
			l.handleOpen(fr)
		case TypeData:
			l.handleData(fr)
		case TypeResize:
			l.handleResize(fr)
		case TypeClose:
			l.handleClose(fr)
		case TypePing:
			_ = l.send(TypePong, fr.Stream, nil)
		case TypePong:
			// Keepalive acknowledgement.
		default:
			return fmt.Errorf("termrelay: unexpected frame type 0x%02x", fr.Type)
		}
	}
}

// watchAccess closes the link when browser terminal access turns off while it
// is connected. It also polls, so a setting changed without a notification is
// still noticed.
func (l *link) watchAccess() {
	if l.client.access == nil {
		return
	}
	check := func() bool {
		if l.client.access != nil && !l.client.access() {
			l.cancel()
			return false
		}
		return true
	}
	if !check() {
		return
	}
	ticker := time.NewTicker(tokenPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-l.client.accessChanged:
			if !check() {
				return
			}
		case <-ticker.C:
			if !check() {
				return
			}
		}
	}
}

// watchSessions polls the runtime folder and announces changes.
func (l *link) watchSessions() {
	ticker := time.NewTicker(l.client.pollInterval)
	defer ticker.Stop()
	last := fingerprint(l.sessionsSnapshot())
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
		}
		sessions := l.client.listSessions()
		fp := fingerprint(sessions)
		if fp == last {
			continue
		}
		l.mu.Lock()
		l.sessions = sessions
		l.mu.Unlock()
		last = fp
		if err := l.send(TypeSessions, 0, mustJSON(Sessions{Sessions: sessions})); err != nil {
			l.cancel()
			return
		}
	}
}

// pingLoop keeps the application-level keepalive going.
func (l *link) pingLoop() {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			if err := l.send(TypePing, 0, nil); err != nil {
				l.cancel()
				return
			}
		}
	}
}

// handleOpen opens a normal view on the session holder.
func (l *link) handleOpen(fr Frame) {
	var req Open
	if fr.Stream == 0 || json.Unmarshal(fr.Payload, &req) != nil || req.Session == "" {
		_ = l.send(TypeOpenFailed, fr.Stream, mustJSON(OpenFailed{Error: "failed"}))
		return
	}
	if !l.client.accessAllowed() {
		_ = l.send(TypeOpenFailed, fr.Stream, mustJSON(OpenFailed{Error: "denied"}))
		return
	}

	l.mu.Lock()
	if _, exists := l.streams[fr.Stream]; exists {
		l.mu.Unlock()
		_ = l.send(TypeOpenFailed, fr.Stream, mustJSON(OpenFailed{Error: "failed"}))
		return
	}
	meta, ok := findSessionLocked(l.sessions, req.Session)
	l.mu.Unlock()
	if !ok {
		_ = l.send(TypeOpenFailed, fr.Stream, mustJSON(OpenFailed{Error: "not_found"}))
		return
	}
	sockPath := session.SocketPath(l.client.runtimeDir, meta.ID)
	if _, err := os.Lstat(sockPath); err != nil {
		_ = l.send(TypeOpenFailed, fr.Stream, mustJSON(OpenFailed{Error: "not_found"}))
		return
	}

	l.newStream(fr.Stream, req.Session, sockPath, req.Cols, req.Rows)
}

// handleData queues browser input for a view.
func (l *link) handleData(fr Frame) {
	st := l.stream(fr.Stream)
	if st == nil {
		return
	}
	select {
	case st.input <- append([]byte(nil), fr.Payload...):
	default:
		// The view is not consuming input; end it rather than block the link.
		_ = l.send(TypeClose, st.id, nil)
		l.removeStream(st)
	}
}

// handleResize queues a resize for a view, replacing a stale queued size.
func (l *link) handleResize(fr Frame) {
	st := l.stream(fr.Stream)
	if st == nil {
		return
	}
	var rz Resize
	if err := json.Unmarshal(fr.Payload, &rz); err != nil {
		return
	}
	sendLatestSize(st.resize, session.Size{Cols: rz.Cols, Rows: rz.Rows})
}

// handleClose detaches a view; the session keeps running.
func (l *link) handleClose(fr Frame) {
	if st := l.stream(fr.Stream); st != nil {
		l.removeStream(st)
	}
}

// stream returns a registered view.
func (l *link) stream(id uint32) *clientStream {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.streams[id]
}

// newStream registers a view and starts serving it.
func (l *link) newStream(id uint32, sessionID, sockPath string, cols, rows uint16) {
	ctx, cancel := context.WithCancel(l.ctx)
	pr, pw := io.Pipe()
	st := &clientStream{
		id:      id,
		session: sessionID,
		sock:    sockPath,
		link:    l,
		ctx:     ctx,
		cancel:  cancel,
		pr:      pr,
		pw:      pw,
		input:   make(chan []byte, inputQueueDepth),
		resize:  make(chan session.Size, resizeQueueDepth),
	}
	l.mu.Lock()
	l.streams[id] = st
	l.mu.Unlock()

	go st.inputLoop()
	go l.runView(st, cols, rows)
	l.broadcastViews(sessionID)
}

// runView attaches the view and reports its outcome. A panic in one view is
// recovered so it cannot take down the relay or the service.
func (l *link) runView(st *clientStream, cols, rows uint16) {
	defer func() {
		if r := recover(); r != nil {
			l.client.logf("view %d panicked", st.id)
			_ = l.send(TypeClose, st.id, nil)
			l.removeStream(st)
		}
	}()

	hello := &helloReader{r: st.pr, signal: func() { _ = st.sendOpened() }}
	out := &streamWriter{link: l, stream: st}
	code, err := session.Attach(st.ctx, st.sock, hello, out, session.Size{Cols: cols, Rows: rows}, st.resize)

	preHello := errors.Is(err, session.ErrConnect) || errors.Is(err, session.ErrBeforeHello)
	if preHello {
		reason := "failed"
		if _, statErr := os.Lstat(st.sock); statErr != nil {
			reason = "not_found"
		}
		_ = l.send(TypeOpenFailed, st.id, mustJSON(OpenFailed{Error: reason}))
		l.removeStream(st)
		return
	}

	// The hello was written unless Attach failed before it. Ensure the hub has
	// seen "opened" even when the harness produced no output and no input.
	_ = st.sendOpened()
	switch {
	case err == nil:
		l.sendExit(st.id, &code)
	case errors.Is(err, session.ErrDetached), st.ctx.Err() != nil:
		// The hub closed the view, or the input ended; the session keeps
		// running and no further frame is needed.
	default:
		var startErr *session.StartError
		if errors.As(err, &startErr) {
			exit := startErr.Code
			l.sendExit(st.id, &exit)
		} else {
			_ = l.send(TypeClose, st.id, nil)
		}
	}
	l.removeStream(st)
}

// sendExit reports the harness exit code.
func (l *link) sendExit(id uint32, code *int) {
	_ = l.send(TypeExit, id, mustJSON(Exit{Code: code}))
}

// removeStream detaches one view and reports the new view count.
func (l *link) removeStream(st *clientStream) {
	l.mu.Lock()
	if cur, ok := l.streams[st.id]; ok && cur == st {
		delete(l.streams, st.id)
	}
	l.mu.Unlock()
	st.doneOnce.Do(func() {
		st.cancel()
		_ = st.pr.Close()
		_ = st.pw.Close()
	})
	l.broadcastViews(st.session)
}

// closeAllStreams detaches every view after the link ends.
func (l *link) closeAllStreams() {
	l.mu.Lock()
	streams := make([]*clientStream, 0, len(l.streams))
	for _, st := range l.streams {
		streams = append(streams, st)
	}
	l.streams = make(map[uint32]*clientStream)
	l.mu.Unlock()
	for _, st := range streams {
		st.doneOnce.Do(func() {
			st.cancel()
			_ = st.pr.Close()
			_ = st.pw.Close()
		})
	}
}

// broadcastViews tells every view of a session how many views are attached.
func (l *link) broadcastViews(sessionID string) {
	l.mu.Lock()
	targets := make([]*clientStream, 0)
	count := 0
	for _, st := range l.streams {
		if st.session == sessionID {
			targets = append(targets, st)
			count++
		}
	}
	l.mu.Unlock()
	payload := mustJSON(Views{Views: count})
	for _, st := range targets {
		_ = l.send(TypeViews, st.id, payload)
	}
}

// sessionsSnapshot returns the announced sessions under the lock.
func (l *link) sessionsSnapshot() []SessionInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]SessionInfo{}, l.sessions...)
}

// findSessionLocked finds an announced session. The caller holds l.mu.
func findSessionLocked(sessions []SessionInfo, id string) (SessionInfo, bool) {
	for _, info := range sessions {
		if info.ID == id {
			return info, true
		}
	}
	return SessionInfo{}, false
}

// clientStream is one view opened by the hub.
type clientStream struct {
	id      uint32
	session string
	sock    string
	link    *link
	ctx     context.Context
	cancel  context.CancelFunc
	pr      *io.PipeReader
	pw      *io.PipeWriter
	input   chan []byte
	resize  chan session.Size

	opened   sync.Once
	doneOnce sync.Once
}

// sendOpened reports the view as attached exactly once.
func (st *clientStream) sendOpened() error {
	var err error
	st.opened.Do(func() {
		err = st.link.send(TypeOpened, st.id, nil)
	})
	return err
}

// inputLoop feeds queued input to the holder.
func (st *clientStream) inputLoop() {
	for {
		select {
		case <-st.ctx.Done():
			return
		case p := <-st.input:
			if _, err := st.pw.Write(p); err != nil {
				return
			}
		}
	}
}

// helloReader signals when the holder connection's input is first read. Attach
// starts reading input only after its hello frame was written, so the first
// Read means the view is attached.
type helloReader struct {
	r      io.Reader
	signal func()
	once   sync.Once
}

func (h *helloReader) Read(p []byte) (int, error) {
	h.once.Do(h.signal)
	return h.r.Read(p)
}

// streamWriter sends harness output to the hub.
type streamWriter struct {
	link   *link
	stream *clientStream
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if err := w.stream.sendOpened(); err != nil {
		return 0, err
	}
	if err := w.link.send(TypeData, w.stream.id, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// listSessions reads the runtime folder and converts it to the announced form.
func (c *Client) listSessions() []SessionInfo {
	metas, err := session.List(c.runtimeDir)
	if err != nil {
		c.logf("cannot list sessions: %v", session.Sanitize(err.Error()))
		return []SessionInfo{}
	}
	infos := make([]SessionInfo, 0, len(metas))
	for _, meta := range metas {
		harness := ""
		if len(meta.Argv) > 0 {
			harness = filepath.Base(meta.Argv[0])
		}
		cols, rows := meta.Cols, meta.Rows
		if cols == 0 || rows == 0 {
			cols, rows = 80, 24
		}
		infos = append(infos, SessionInfo{
			ID:        meta.ID,
			Name:      meta.Name,
			Harness:   harness,
			Cwd:       meta.Dir,
			StartedAt: meta.Started,
			Cols:      cols,
			Rows:      rows,
		})
	}
	return infos
}

// fingerprint renders a session list for change detection.
func fingerprint(sessions []SessionInfo) string {
	data, err := json.Marshal(sessions)
	if err != nil {
		return ""
	}
	return string(data)
}

// mustJSON marshals a payload. The payload types are simple and cannot fail.
func mustJSON(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return data
}

// sendLatestSize hands sz to ch without blocking, replacing a queued stale size
// when ch is full.
func sendLatestSize(ch chan session.Size, sz session.Size) {
	for {
		select {
		case ch <- sz:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
	}
}

// sleepBackoff waits for d, until ctx is cancelled, or until a re-pair
// notification arrives. woken reports that the loop should retry immediately
// (a notification or a changed token source); ok reports whether the loop
// should continue.
func (c *Client) sleepBackoff(ctx context.Context, d time.Duration, token string) (woken, ok bool) {
	if d <= 0 {
		d = time.Millisecond
	}
	deadline := time.Now().Add(d)
	for {
		wait := time.Until(deadline)
		if wait <= 0 {
			return false, true
		}
		if wait > tokenPollInterval {
			wait = tokenPollInterval
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, false
		case <-c.tokenChanged:
			timer.Stop()
			return true, true
		case <-c.accessChanged:
			timer.Stop()
			return true, true
		case <-timer.C:
			if !time.Now().Before(deadline) {
				return false, true
			}
			if c.tokenChanged != nil {
				if next, err := c.tokenSource(); err == nil && next != "" && next != token {
					return true, true
				}
			}
		}
	}
}

// sleep waits for d or until ctx is cancelled. It reports false when ctx ended.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// logf writes one relay event line. It never receives terminal content.
func (c *Client) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(c.log, "termrelay: "+format+"\n", args...)
}
