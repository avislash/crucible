package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/server/store"
	"github.com/avislash/crucible/internal/termrelay"
)

const (
	// relayMaxViewsPerSession and relayMaxViewsTotal bound browser views. A
	// request over a limit is refused before the WebSocket upgrade.
	relayMaxViewsPerSession = 8
	relayMaxViewsTotal      = 64
	// relayMaxInputBytes caps one browser input message.
	relayMaxInputBytes = 64 << 10
	// relayWriteTimeout bounds one frame write.
	relayWriteTimeout = 10 * time.Second
	// relayDefaultCols and relayDefaultRows are the fallback view size.
	relayDefaultCols = 80
	relayDefaultRows = 24
	// relayDefaultTerm is the terminal type passed to the holder.
	relayDefaultTerm = "xterm-256color"
	// Defaults for the timing knobs below. Real relay links capture these
	// values so their long-lived goroutines never read the test knobs.
	relayDefaultPingInterval       = 20 * time.Second
	relayDefaultDeadAfter          = 30 * time.Second
	relayDefaultRevalidateInterval = time.Second
	relayDefaultOpenTimeout        = 10 * time.Second
	relayDefaultSessionRecheck     = 30 * time.Second
)

// Timing knobs are variables so tests can shorten them. Tests that change
// them must use links whose fields are zero (the fallback path).
var (
	relayPingInterval           = relayDefaultPingInterval
	relayDeadAfter              = relayDefaultDeadAfter
	relayRevalidateInterval     = relayDefaultRevalidateInterval
	relayOpenTimeout            = relayDefaultOpenTimeout
	relaySessionRecheckInterval = relayDefaultSessionRecheck
	relayViewBufferLimit        = 1 << 20
)

// relayHub holds the live machine links. It stores no terminal output.
type relayHub struct {
	srv *Server

	mu         sync.Mutex
	links      map[int64]*machineLink
	totalViews int
}

func newRelayHub(srv *Server) *relayHub {
	return &relayHub{
		srv:   srv,
		links: make(map[int64]*machineLink),
	}
}

// attach registers a machine link. A new link for the same paired machine
// replaces the old one, which is closed. Links are keyed by paired machine ID,
// never by display name: a revoked machine and a later live machine may share
// a name.
func (h *relayHub) attach(l *machineLink) {
	var old *machineLink
	h.mu.Lock()
	if existing, ok := h.links[l.id]; ok {
		old = existing
	}
	h.links[l.id] = l
	h.mu.Unlock()
	if old != nil && old != l {
		old.close("replaced")
	}
}

// detach removes a link if it is still the registered one.
func (h *relayHub) detach(l *machineLink) {
	h.mu.Lock()
	if cur, ok := h.links[l.id]; ok && cur == l {
		delete(h.links, l.id)
	}
	h.mu.Unlock()
}

// findByID returns the link for one paired machine ID.
func (h *relayHub) findByID(id int64) *machineLink {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.links[id]
}

// closeMachineByName closes every relay link for a machine name and every view
// on them.
func (h *relayHub) closeMachineByName(name string) {
	h.mu.Lock()
	var targets []*machineLink
	for _, l := range h.links {
		if l.name == name {
			targets = append(targets, l)
		}
	}
	h.mu.Unlock()
	for _, l := range targets {
		l.close("revoked")
	}
}

// closeMachine closes every relay link for a machine name.
func (h *relayHub) closeMachine(name string) {
	h.closeMachineByName(name)
}

// closeMachineByID closes one paired machine's relay link and every view on it.
func (h *relayHub) closeMachineByID(id int64) {
	if l := h.findByID(id); l != nil {
		l.close("revoked")
	}
}

// closeViewsByID closes every browser view on one paired machine but keeps its
// link open.
func (h *relayHub) closeViewsByID(id int64) {
	if l := h.findByID(id); l != nil {
		l.closeViews("denied")
	}
}

// canOpen reports whether another view may be opened. It is checked before the
// upgrade so a request over a limit gets a plain HTTP error.
func (h *relayHub) canOpen(l *machineLink, sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.totalViews >= relayMaxViewsTotal {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	count := 0
	for _, st := range l.streams {
		if st.session == sessionID {
			count++
		}
	}
	return count < relayMaxViewsPerSession
}

// removeStream forgets a view and decrements the total count.
func (h *relayHub) removeStream(st *relayStream) {
	removed := false
	st.link.mu.Lock()
	if cur, ok := st.link.streams[st.id]; ok && cur == st {
		delete(st.link.streams, st.id)
		removed = true
	}
	st.link.mu.Unlock()
	if removed {
		h.mu.Lock()
		if h.totalViews > 0 {
			h.totalViews--
		}
		h.mu.Unlock()
	}
}

// terminalEntry is one row of GET /v1/terminals.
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

// list returns every announced session of every live connected machine.
// allowedByID holds the live machines' terminal permission keyed by paired
// machine ID; links for revoked or removed machines are not listed.
func (h *relayHub) list(allowedByID map[int64]bool) []terminalEntry {
	h.mu.Lock()
	links := make([]*machineLink, 0, len(h.links))
	for _, l := range h.links {
		links = append(links, l)
	}
	h.mu.Unlock()

	entries := make([]terminalEntry, 0)
	for _, l := range links {
		allowed, live := allowedByID[l.id]
		if !live {
			continue
		}
		l.mu.Lock()
		sessions := append([]termrelay.SessionInfo(nil), l.sessions...)
		counts := make(map[string]int, len(l.streams))
		for _, st := range l.streams {
			counts[st.session]++
		}
		l.mu.Unlock()
		for _, info := range sessions {
			entries = append(entries, terminalEntry{
				Machine:   l.name,
				Session:   info.ID,
				Name:      info.Name,
				Harness:   info.Harness,
				Cwd:       info.Cwd,
				StartedAt: info.StartedAt.UTC().Format(time.RFC3339),
				Views:     counts[info.ID],
				Allowed:   allowed,
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Machine == entries[j].Machine {
			return entries[i].Session < entries[j].Session
		}
		return entries[i].Machine < entries[j].Machine
	})
	return entries
}

// machineLink is one live outbound connection from a paired machine.
type machineLink struct {
	srv *Server
	hub *relayHub

	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	id      int64
	name    string
	machine string

	writeMu sync.Mutex
	mu      sync.Mutex
	// sessions is the machine's announced list, guarded by mu.
	sessions []termrelay.SessionInfo
	// streams maps hub-chosen stream ids to browser views, guarded by mu.
	streams map[uint32]*relayStream
	nextID  uint32
	// lastRecv is the time of the last frame from the machine, guarded by mu.
	lastRecv time.Time

	// The keepalive and permission-recheck periods are captured when the link
	// is created, so their long-lived goroutines do not read the package-level
	// test knobs after another test has changed them.
	pingInterval       time.Duration
	deadAfter          time.Duration
	revalidateInterval time.Duration

	closeOnce sync.Once
}

// writeFrame writes one binary frame to the machine.
func (l *machineLink) writeFrame(typ byte, stream uint32, payload []byte) error {
	if l.conn == nil {
		return errors.New("api: machine link has no connection")
	}
	data, err := termrelay.EncodeFrame(termrelay.Frame{Type: typ, Stream: stream, Payload: payload})
	if err != nil {
		return err
	}
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	parent := l.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, relayWriteTimeout)
	defer cancel()
	return l.conn.Write(ctx, websocket.MessageBinary, data)
}

// readLoop dispatches machine frames until the connection ends.
func (l *machineLink) readLoop() error {
	for {
		typ, data, err := l.conn.Read(l.ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageBinary {
			return errors.New("api: non-binary relay frame")
		}
		l.mu.Lock()
		l.lastRecv = time.Now()
		l.mu.Unlock()

		fr, err := termrelay.DecodeFrame(data)
		if err != nil {
			return err
		}
		switch fr.Type {
		case termrelay.TypeHello:
			var hello termrelay.Hello
			if err := json.Unmarshal(fr.Payload, &hello); err != nil {
				return err
			}
			if hello.Version != termrelay.Version {
				return fmt.Errorf("api: unsupported relay version %d", hello.Version)
			}
			l.setSessions(hello.Sessions)
		case termrelay.TypeSessions:
			var sessions termrelay.Sessions
			if err := json.Unmarshal(fr.Payload, &sessions); err != nil {
				return err
			}
			l.setSessions(sessions.Sessions)
		case termrelay.TypeOpened:
			l.signalOpen(fr.Stream, "")
		case termrelay.TypeOpenFailed:
			var failed termrelay.OpenFailed
			if err := json.Unmarshal(fr.Payload, &failed); err != nil {
				return err
			}
			l.signalOpen(fr.Stream, normalizeOpenError(failed.Error))
		case termrelay.TypeData:
			l.deliverData(fr)
		case termrelay.TypeViews:
			l.deliverViews(fr)
		case termrelay.TypeExit:
			l.deliverExit(fr)
		case termrelay.TypeClose:
			l.closeStream(fr.Stream)
		case termrelay.TypePing:
			_ = l.writeFrame(termrelay.TypePong, fr.Stream, nil)
		case termrelay.TypePong:
			// Keepalive acknowledgement.
		default:
			return fmt.Errorf("api: unexpected relay frame 0x%02x", fr.Type)
		}
	}
}

// keepalive pings the machine and closes the link when it stops answering.
func (l *machineLink) keepalive() {
	interval := l.pingInterval
	if interval <= 0 {
		interval = relayPingInterval
	}
	dead := l.deadAfter
	if dead <= 0 {
		dead = relayDeadAfter
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
		}
		l.mu.Lock()
		last := l.lastRecv
		l.mu.Unlock()
		if time.Since(last) > dead {
			l.close("timeout")
			return
		}
		if err := l.writeFrame(termrelay.TypePing, 0, nil); err != nil {
			l.close("write failed")
			return
		}
	}
}

// monitor rechecks the machine's permission so a CLI revoke or deny-terminal
// takes effect without a restart.
func (l *machineLink) monitor() {
	interval := l.revalidateInterval
	if interval <= 0 {
		interval = relayRevalidateInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
		}
		machines, err := l.srv.store.ListMachines(l.ctx)
		if err != nil {
			continue
		}
		var found *store.Machine
		for i := range machines {
			if machines[i].ID == l.id {
				found = &machines[i]
				break
			}
		}
		if found == nil || found.RevokedAt != nil {
			l.close("revoked")
			return
		}
		if !found.AllowedTerminal {
			l.closeViews("denied")
		}
	}
}

// close ends the link and every view on it.
func (l *machineLink) close(_ string) {
	l.closeOnce.Do(func() {
		l.cancel()
		l.hub.detach(l)
		l.closeAllStreams()
		_ = l.conn.CloseNow()
	})
}

// closeViews ends every browser view but keeps the link open.
func (l *machineLink) closeViews(reason string) {
	l.mu.Lock()
	streams := make([]*relayStream, 0, len(l.streams))
	for _, st := range l.streams {
		streams = append(streams, st)
	}
	l.mu.Unlock()
	for _, st := range streams {
		l.hub.removeStream(st)
		st.endWithError(reason)
	}
}

// closeAllStreams ends every browser view after the link itself ended.
func (l *machineLink) closeAllStreams() {
	l.mu.Lock()
	streams := make([]*relayStream, 0, len(l.streams))
	for _, st := range l.streams {
		streams = append(streams, st)
	}
	l.mu.Unlock()
	for _, st := range streams {
		l.hub.removeStream(st)
		st.endWithError("machine_offline")
	}
}

// setSessions replaces the announced session list.
func (l *machineLink) setSessions(sessions []termrelay.SessionInfo) {
	l.mu.Lock()
	l.sessions = append([]termrelay.SessionInfo(nil), sessions...)
	l.mu.Unlock()
}

// sessionInfo finds an announced session.
func (l *machineLink) sessionInfo(id string) (termrelay.SessionInfo, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, info := range l.sessions {
		if info.ID == id {
			return info, true
		}
	}
	return termrelay.SessionInfo{}, false
}

// stream returns a registered view.
func (l *machineLink) stream(id uint32) *relayStream {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.streams[id]
}

// addStream registers a browser view, enforcing the view limits.
func (l *machineLink) addStream(sessionID string, browser *websocket.Conn) (*relayStream, bool) {
	h := l.hub
	h.mu.Lock()
	if h.totalViews >= relayMaxViewsTotal {
		h.mu.Unlock()
		return nil, false
	}
	l.mu.Lock()
	count := 0
	for _, st := range l.streams {
		if st.session == sessionID {
			count++
		}
	}
	if count >= relayMaxViewsPerSession {
		l.mu.Unlock()
		h.mu.Unlock()
		return nil, false
	}
	for {
		l.nextID++
		if l.nextID == 0 {
			l.nextID = 1
		}
		if _, ok := l.streams[l.nextID]; !ok {
			break
		}
	}
	st := newRelayStream(h, l, l.nextID, sessionID, browser)
	l.streams[st.id] = st
	h.totalViews++
	l.mu.Unlock()
	h.mu.Unlock()
	return st, true
}

// signalOpen delivers a machine's open answer to the waiting browser handler.
// If the stream is gone (its open timed out, or the browser or hub closed it
// while the answer was in flight), the machine is told to close its side.
func (l *machineLink) signalOpen(id uint32, result string) {
	l.mu.Lock()
	st := l.streams[id]
	l.mu.Unlock()
	if st == nil {
		_ = l.writeFrame(termrelay.TypeClose, id, nil)
		return
	}
	select {
	case st.openResult <- result:
	default:
	}
}

// deliverData queues harness output for a browser view. Data for a stream the
// hub does not know is answered with a close so the machine can drop its view.
func (l *machineLink) deliverData(fr termrelay.Frame) {
	st := l.stream(fr.Stream)
	if st == nil {
		_ = l.writeFrame(termrelay.TypeClose, fr.Stream, nil)
		return
	}
	if !st.enqueueData(fr.Payload) {
		st.fail("too_slow")
		l.hub.removeStream(st)
		_ = l.writeFrame(termrelay.TypeClose, st.id, nil)
	}
}

// deliverViews forwards a view count to the affected browser views.
func (l *machineLink) deliverViews(fr termrelay.Frame) {
	var views termrelay.Views
	if err := json.Unmarshal(fr.Payload, &views); err != nil {
		return
	}
	l.mu.Lock()
	if fr.Stream != 0 {
		st := l.streams[fr.Stream]
		l.mu.Unlock()
		if st != nil {
			st.enqueueControl(termrelay.TypeViews, fr.Payload, false)
		}
		return
	}
	targets := make([]*relayStream, 0, len(l.streams))
	for _, st := range l.streams {
		targets = append(targets, st)
	}
	l.mu.Unlock()
	for _, st := range targets {
		st.enqueueControl(termrelay.TypeViews, fr.Payload, false)
	}
}

// deliverExit forwards an exit and ends the browser view.
func (l *machineLink) deliverExit(fr termrelay.Frame) {
	var exit termrelay.Exit
	if err := json.Unmarshal(fr.Payload, &exit); err != nil {
		return
	}
	st := l.stream(fr.Stream)
	if st == nil {
		return
	}
	l.hub.removeStream(st)
	st.endWithExit(fr.Payload)
}

// closeStream ends one browser view after the machine closed it.
func (l *machineLink) closeStream(id uint32) {
	st := l.stream(id)
	if st == nil {
		return
	}
	l.hub.removeStream(st)
	st.endWithClose()
}

// relayStream is one browser view multiplexed over a machine link.
type relayStream struct {
	hub     *relayHub
	link    *machineLink
	id      uint32
	session string
	browser *websocket.Conn

	// openResult carries "" for opened or the machine's error string.
	openResult chan string

	mu          sync.Mutex
	cond        *sync.Cond
	queue       []browserFrame
	queuedBytes int
	ended       bool
	closed      bool

	closeOnce  sync.Once
	writerDone chan struct{}
}

// browserFrame is one queued frame for a browser view.
type browserFrame struct {
	typ        byte
	payload    []byte
	closeAfter bool
}

func newRelayStream(hub *relayHub, link *machineLink, id uint32, sessionID string, browser *websocket.Conn) *relayStream {
	st := &relayStream{
		hub:        hub,
		link:       link,
		id:         id,
		session:    sessionID,
		browser:    browser,
		openResult: make(chan string, 1),
		writerDone: make(chan struct{}),
	}
	st.cond = sync.NewCond(&st.mu)
	return st
}

// enqueueData queues harness output, reporting false when the view is over its
// unsent-output limit.
func (st *relayStream) enqueueData(p []byte) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.ended {
		return true
	}
	if st.queuedBytes+len(p) > relayViewBufferLimit {
		return false
	}
	st.queue = append(st.queue, browserFrame{typ: termrelay.TypeData, payload: append([]byte(nil), p...)})
	st.queuedBytes += len(p)
	st.cond.Signal()
	return true
}

// enqueueControl queues a control frame behind buffered output.
func (st *relayStream) enqueueControl(typ byte, payload []byte, closeAfter bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return
	}
	if closeAfter {
		st.ended = true
	}
	st.queue = append(st.queue, browserFrame{typ: typ, payload: append([]byte(nil), payload...), closeAfter: closeAfter})
	st.cond.Signal()
}

// endWithExit queues the exit frame and then a close.
func (st *relayStream) endWithExit(exitPayload []byte) {
	st.mu.Lock()
	if st.closed || st.ended {
		st.mu.Unlock()
		return
	}
	st.ended = true
	st.queue = append(st.queue,
		browserFrame{typ: termrelay.TypeExit, payload: append([]byte(nil), exitPayload...)},
		browserFrame{typ: termrelay.TypeClose, closeAfter: true},
	)
	st.cond.Signal()
	st.mu.Unlock()
	st.signalOpenResult("exit")
}

// endWithClose queues a close frame.
func (st *relayStream) endWithClose() {
	st.enqueueControl(termrelay.TypeClose, nil, true)
	st.signalOpenResult("closed")
}

// endWithError queues an error frame and then a close.
func (st *relayStream) endWithError(code string) {
	payload, err := json.Marshal(termrelay.Error{Error: code})
	if err != nil {
		st.endWithClose()
		return
	}
	st.mu.Lock()
	if st.closed || st.ended {
		st.mu.Unlock()
		return
	}
	st.ended = true
	st.queue = append(st.queue,
		browserFrame{typ: termrelay.TypeError, payload: payload},
		browserFrame{typ: termrelay.TypeClose, closeAfter: true},
	)
	st.cond.Signal()
	st.mu.Unlock()
	st.signalOpenResult(code)
}

// signalOpenResult wakes a handler still waiting for the machine's open answer.
// The channel is buffered, so this never blocks; a full channel means the
// handler already has an answer and will start the writer itself.
func (st *relayStream) signalOpenResult(result string) {
	select {
	case st.openResult <- result:
	default:
	}
}

// isEnded reports whether the stream has end frames queued.
func (st *relayStream) isEnded() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.ended
}

// fail sends an error frame and closes the view. It bypasses the queue so a
// full backlog cannot hide the reason.
func (st *relayStream) fail(code string) {
	payload, err := json.Marshal(termrelay.Error{Error: code})
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = st.writeBrowser(ctx, termrelay.TypeError, payload)
		cancel()
	}
	st.abort()
}

// abort closes the view and forgets it.
func (st *relayStream) abort() {
	st.closeOnce.Do(func() {
		st.mu.Lock()
		st.closed = true
		st.queue = nil
		st.queuedBytes = 0
		st.cond.Broadcast()
		st.mu.Unlock()
		st.hub.removeStream(st)
		_ = st.browser.CloseNow()
	})
	st.signalOpenResult("closed")
}

// writeBrowser writes one binary frame to the browser.
func (st *relayStream) writeBrowser(ctx context.Context, typ byte, payload []byte) error {
	data, err := termrelay.EncodeFrame(termrelay.Frame{Type: typ, Stream: 0, Payload: payload})
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, relayWriteTimeout)
	defer cancel()
	return st.browser.Write(wctx, websocket.MessageBinary, data)
}

// writeLoop drains queued frames to the browser in order.
func (st *relayStream) writeLoop(ctx context.Context) {
	defer close(st.writerDone)
	for {
		st.mu.Lock()
		for len(st.queue) == 0 && !st.closed {
			st.cond.Wait()
		}
		if st.closed {
			st.mu.Unlock()
			return
		}
		f := st.queue[0]
		st.queue = st.queue[1:]
		if f.typ == termrelay.TypeData {
			st.queuedBytes -= len(f.payload)
		}
		st.mu.Unlock()

		if err := st.writeBrowser(ctx, f.typ, f.payload); err != nil {
			st.abort()
			return
		}
		if f.closeAfter {
			st.abort()
			return
		}
	}
}

// handleRelay serves GET /v1/relay: the outbound machine link.
func (s *Server) handleRelay(w http.ResponseWriter, r *http.Request) {
	auth, err := s.authenticateRelay(r)
	if err != nil {
		if errors.Is(err, errAuthUnavailable) {
			s.logf("relay auth failed: database unavailable")
			writeError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		s.logf("relay rejected: unauthorized")
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		s.logf("relay rejected: handshake")
		return
	}
	conn.SetReadLimit(int64(termrelay.MaxFramePayload + 5))

	ctx, cancel := context.WithCancel(context.Background())
	link := &machineLink{
		srv:      s,
		hub:      s.relay,
		conn:     conn,
		ctx:      ctx,
		cancel:   cancel,
		id:       auth.ID,
		name:     auth.Name,
		machine:  auth.Machine,
		streams:  make(map[uint32]*relayStream),
		lastRecv: time.Now(),

		pingInterval:       relayDefaultPingInterval,
		deadAfter:          relayDefaultDeadAfter,
		revalidateInterval: relayDefaultRevalidateInterval,
	}
	s.relay.attach(link)
	s.logf("relay open: machine %s", link.name)

	go link.keepalive()
	go link.monitor()

	_ = link.readLoop()
	link.close("link ended")
	s.logf("relay close: machine %s", link.name)
}

// authenticateRelay checks the machine token for GET /v1/relay. It consults the
// store directly (no token cache) so a revoked machine cannot reconnect.
// Internal hub services (the gateway token) are refused, as on
// /v1/client/status.
func (s *Server) authenticateRelay(r *http.Request) (machineAuth, error) {
	token, ok := bearerToken(r)
	if !ok {
		return machineAuth{}, errUnauthorized
	}
	m, err := s.store.MachineByTokenHash(r.Context(), store.HashToken(token))
	if errors.Is(err, store.ErrMachineNotFound) || errors.Is(err, store.ErrMachineRevoked) {
		return machineAuth{}, errUnauthorized
	}
	if err != nil {
		return machineAuth{}, errAuthUnavailable
	}
	if m.Internal {
		return machineAuth{}, errUnauthorized
	}
	return machineAuth{ID: m.ID, Name: m.Name, Machine: m.Machine, Internal: m.Internal}, nil
}

// handleTerminals serves GET /v1/terminals: every connected machine's sessions.
func (s *Server) handleTerminals(w http.ResponseWriter, r *http.Request) {
	if _, err := s.sessionUser(r); err != nil {
		s.writeSessionError(w, err)
		return
	}
	machines, err := s.store.ListMachines(r.Context())
	if err != nil {
		s.logf("terminal list failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	allowed := make(map[int64]bool, len(machines))
	for _, m := range machines {
		if m.RevokedAt == nil {
			allowed[m.ID] = m.AllowedTerminal
		}
	}
	writeJSON(w, http.StatusOK, s.relay.list(allowed))
}

// handleTerminal serves GET /v1/terminal/{machine}/{session}. Login, Origin and
// permission are checked before the WebSocket upgrade.
func (s *Server) handleTerminal(w http.ResponseWriter, r *http.Request) {
	if _, err := s.sessionUser(r); err != nil {
		s.writeSessionError(w, err)
		return
	}
	if !terminalOriginAllowed(r) {
		s.logf("terminal rejected: origin")
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	machineName, sessionID, ok := parseTerminalPath(r.URL.Path)
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	logSession := sanitizeLogField(sessionID)

	machine, found, err := s.lookupMachine(r.Context(), machineName)
	if err != nil {
		s.logf("terminal permission check failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if machine.RevokedAt != nil || !machine.AllowedTerminal {
		s.logf("terminal rejected: not allowed on machine %s", sanitizeLogField(machineName))
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if link := s.relay.findByID(machine.ID); link != nil && !s.relay.canOpen(link, sessionID) {
		s.logf("terminal rejected: view limit on machine %s session %s",
			sanitizeLogField(machineName), logSession)
		writeError(w, http.StatusServiceUnavailable, "too many views")
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		s.logf("terminal rejected: handshake")
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	token, _ := sessionToken(r)
	tokenHash := store.HashSessionToken(token)
	recheck := relaySessionRecheckInterval
	if recheck <= 0 {
		recheck = relayDefaultSessionRecheck
	}
	go s.watchSession(ctx, tokenHash, recheck, cancel)

	link := s.relay.findByID(machine.ID)
	if link == nil {
		s.writeBrowserError(ctx, conn, "machine_offline")
		_ = conn.CloseNow()
		return
	}
	info, ok := link.sessionInfo(sessionID)
	if !ok {
		s.writeBrowserError(ctx, conn, "not_found")
		_ = conn.CloseNow()
		return
	}
	cols, rows := parseSizeQuery(r, info)
	term := r.URL.Query().Get("term")
	if term == "" {
		term = relayDefaultTerm
	}

	st, ok := link.addStream(sessionID, conn)
	if !ok {
		s.writeBrowserError(ctx, conn, "too_many")
		_ = conn.CloseNow()
		return
	}
	openPayload, err := json.Marshal(termrelay.Open{Session: sessionID, Cols: cols, Rows: rows, Term: term})
	if err != nil {
		st.abort()
		return
	}
	if err := link.writeFrame(termrelay.TypeOpen, st.id, openPayload); err != nil {
		st.abort()
		return
	}
	s.logf("terminal open: machine %s session %s stream %d",
		sanitizeLogField(machineName), logSession, st.id)

	openTimeout := relayOpenTimeout
	if openTimeout <= 0 {
		openTimeout = relayDefaultOpenTimeout
	}
	select {
	case result := <-st.openResult:
		if result != "" {
			// The machine refused the open, or the stream was ended while this
			// handler waited (deny, revoke, exit, close). In the latter case
			// the end frames are already queued; start the writer so they are
			// delivered instead of waiting for the open timeout.
			if st.isEnded() {
				go st.writeLoop(ctx)
				<-st.writerDone
				return
			}
			st.fail(result)
			return
		}
	case <-time.After(openTimeout):
		// The browser gave up waiting. Tell the machine to close any view it
		// attaches late, and answer a late open result the same way.
		_ = link.writeFrame(termrelay.TypeClose, st.id, nil)
		st.fail("failed")
		return
	case <-ctx.Done():
		_ = link.writeFrame(termrelay.TypeClose, st.id, nil)
		st.abort()
		return
	}

	go st.writeLoop(ctx)
	s.serveBrowser(ctx, st, link)
}

// serveBrowser relays browser frames until the view ends.
func (s *Server) serveBrowser(ctx context.Context, st *relayStream, link *machineLink) {
	defer func() {
		_ = link.writeFrame(termrelay.TypeClose, st.id, nil)
		st.abort()
		s.logf("terminal close: machine %s session %s stream %d",
			sanitizeLogField(link.name), sanitizeLogField(st.session), st.id)
	}()

	conn := st.browser
	conn.SetReadLimit(int64(relayMaxInputBytes + 5))
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary {
			return
		}
		fr, err := termrelay.DecodeFrame(data)
		if err != nil {
			return
		}
		if fr.Stream != 0 {
			return
		}
		switch fr.Type {
		case termrelay.TypeData:
			if len(fr.Payload) > relayMaxInputBytes {
				return
			}
			if err := link.writeFrame(termrelay.TypeData, st.id, fr.Payload); err != nil {
				return
			}
		case termrelay.TypeResize:
			var rz termrelay.Resize
			if err := json.Unmarshal(fr.Payload, &rz); err != nil {
				return
			}
			if err := link.writeFrame(termrelay.TypeResize, st.id, fr.Payload); err != nil {
				return
			}
		case termrelay.TypeClose:
			return
		case termrelay.TypePing:
			_ = st.writeBrowser(ctx, termrelay.TypePong, nil)
		default:
			return
		}
	}
}

// writeBrowserError sends one browser error frame.
func (s *Server) writeBrowserError(ctx context.Context, conn *websocket.Conn, code string) {
	payload, err := json.Marshal(termrelay.Error{Error: code})
	if err != nil {
		return
	}
	data, err := termrelay.EncodeFrame(termrelay.Frame{Type: termrelay.TypeError, Payload: payload})
	if err != nil {
		return
	}
	wctx, cancel := context.WithTimeout(ctx, relayWriteTimeout)
	defer cancel()
	_ = conn.Write(wctx, websocket.MessageBinary, data)
}

// lookupMachine resolves a machine name to its live row, or to a revoked row
// when no live machine has the name. found is false when the name is unknown.
func (s *Server) lookupMachine(ctx context.Context, name string) (store.Machine, bool, error) {
	m, err := s.machineByName(ctx, name)
	if errors.Is(err, store.ErrMachineNotFound) {
		return store.Machine{}, false, nil
	}
	if err != nil {
		return store.Machine{}, false, err
	}
	return m, true, nil
}

// machineTerminalAllowed reports whether browser terminal access is allowed for
// a paired machine name. The live machine with that name decides; a revoked
// row with the same name is ignored.
func (s *Server) machineTerminalAllowed(ctx context.Context, name string) (allowed, found bool, err error) {
	m, found, err := s.lookupMachine(ctx, name)
	if err != nil || !found {
		return false, found, err
	}
	if m.RevokedAt != nil {
		return false, true, nil
	}
	return m.AllowedTerminal, true, nil
}

// normalizeOpenError keeps the machine's open_failed reason within the
// protocol's vocabulary.
func normalizeOpenError(code string) string {
	switch code {
	case "not_found", "denied", "failed":
		return code
	default:
		return "failed"
	}
}

// parseTerminalPath splits /v1/terminal/{machine}/{session}.
func parseTerminalPath(path string) (machine, session string, ok bool) {
	rest := strings.TrimPrefix(path, "/v1/terminal/")
	if rest == path {
		return "", "", false
	}
	machine, session, found := strings.Cut(rest, "/")
	if !found || machine == "" || session == "" || strings.Contains(session, "/") {
		return "", "", false
	}
	return machine, session, true
}

// sanitizeLogField reduces a value that came from a URL path to a short
// printable token for logs: only ASCII letters, digits, dot, underscore and
// hyphen are kept, other runes become '?', and the result is capped.
func sanitizeLogField(s string) string {
	const maxLen = 64
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= maxLen {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

// parseSizeQuery reads optional cols/rows query parameters, falling back to the
// session's announced size and then the defaults.
func parseSizeQuery(r *http.Request, info termrelay.SessionInfo) (cols, rows uint16) {
	cols, rows = info.Cols, info.Rows
	if cols == 0 {
		cols = relayDefaultCols
	}
	if rows == 0 {
		rows = relayDefaultRows
	}
	q := r.URL.Query()
	if v := q.Get("cols"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 65535 {
			cols = uint16(n) // #nosec G115 -- bounded above
		}
	}
	if v := q.Get("rows"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 65535 {
			rows = uint16(n) // #nosec G115 -- bounded above
		}
	}
	return cols, rows
}

// terminalOriginAllowed requires a present same-origin Origin. Browsers send it
// on WebSocket requests, which is what replaces the CSRF header.
func terminalOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}
