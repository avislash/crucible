package relay

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"
)

// mitmConn identifies one decrypted CONNECT connection so shutdown and idle
// handling can close it.
type mitmConn struct {
	conn net.Conn
	once sync.Once
}

func (c *mitmConn) closeConn() {
	if c == nil || c.conn == nil {
		return
	}
	c.once.Do(func() { _ = c.conn.Close() })
}

type mitmConnKey struct{}

func mitmConnFromContext(ctx context.Context) *mitmConn {
	c, _ := ctx.Value(mitmConnKey{}).(*mitmConn)
	return c
}

// mitmRequestState carries the facts the response classifier and shutdown
// drain need for one decrypted request.
type mitmRequestState struct {
	method string
	cancel context.CancelFunc
	conn   *mitmConn
	entry  *activeRequest
}

type mitmRequestKey struct{}

func mitmRequestFromContext(ctx context.Context) *mitmRequestState {
	s, _ := ctx.Value(mitmRequestKey{}).(*mitmRequestState)
	return s
}

// activeRequest is a closable long-lived request (an upgrade or a GET event
// stream). close cancels the request and closes its decrypted connection.
type activeRequest struct {
	cancel    context.CancelFunc
	closeConn func()
	once      sync.Once
}

func newActiveRequest(cancel context.CancelFunc, conn *mitmConn) *activeRequest {
	r := &activeRequest{cancel: cancel}
	if conn != nil {
		r.closeConn = conn.closeConn
	}
	return r
}

func (r *activeRequest) close() {
	r.once.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
		if r.closeConn != nil {
			r.closeConn()
		}
	})
}

// modelCall is one in-flight POST /v1/messages response. cut is guarded by
// lifecycle.mu.
type modelCall struct {
	*activeRequest
	cut bool
}

// tunnelEntry is a blind CONNECT tunnel. Closing it ends both sides.
type tunnelEntry struct {
	client   net.Conn
	upstream net.Conn
	once     sync.Once
}

func (e *tunnelEntry) close() {
	e.once.Do(func() {
		if e.client != nil {
			_ = e.client.Close()
		}
		if e.upstream != nil {
			_ = e.upstream.Close()
		}
	})
}

// lifecycle tracks in-flight long-lived things so Serve can drain restarts
// without waiting for tunnels, upgrades and event streams, while still letting
// recorded model calls finish up to the drain limit.
type lifecycle struct {
	mu         sync.Mutex
	draining   bool
	tunnels    map[*tunnelEntry]struct{}
	upgrades   map[*activeRequest]struct{}
	streams    map[*activeRequest]struct{}
	modelCalls map[*modelCall]struct{}
	servers    map[*http.Server]struct{}
	completed  int64
	cut        int64
}

func newLifecycle() *lifecycle {
	return &lifecycle{
		tunnels:    map[*tunnelEntry]struct{}{},
		upgrades:   map[*activeRequest]struct{}{},
		streams:    map[*activeRequest]struct{}{},
		modelCalls: map[*modelCall]struct{}{},
		servers:    map[*http.Server]struct{}{},
	}
}

func (l *lifecycle) beginShutdown() {
	l.mu.Lock()
	l.draining = true
	l.completed = 0
	l.cut = 0
	l.mu.Unlock()
}

func (l *lifecycle) addTunnel(e *tunnelEntry) {
	l.mu.Lock()
	l.tunnels[e] = struct{}{}
	l.mu.Unlock()
}

func (l *lifecycle) removeTunnel(e *tunnelEntry) {
	l.mu.Lock()
	delete(l.tunnels, e)
	l.mu.Unlock()
}

func (l *lifecycle) closeTunnels() int {
	l.mu.Lock()
	list := make([]*tunnelEntry, 0, len(l.tunnels))
	for e := range l.tunnels {
		list = append(list, e)
		delete(l.tunnels, e)
	}
	l.mu.Unlock()
	for _, e := range list {
		e.close()
	}
	return len(list)
}

func (l *lifecycle) addUpgrade(r *activeRequest) *activeRequest {
	l.mu.Lock()
	l.upgrades[r] = struct{}{}
	l.mu.Unlock()
	return r
}

func (l *lifecycle) addEventStream(r *activeRequest) *activeRequest {
	l.mu.Lock()
	l.streams[r] = struct{}{}
	l.mu.Unlock()
	return r
}

func (l *lifecycle) removeEntry(r *activeRequest) {
	l.mu.Lock()
	delete(l.upgrades, r)
	delete(l.streams, r)
	l.mu.Unlock()
}

func (l *lifecycle) closeRequests(set map[*activeRequest]struct{}) int {
	l.mu.Lock()
	list := make([]*activeRequest, 0, len(set))
	for r := range set {
		list = append(list, r)
	}
	for _, r := range list {
		delete(set, r)
	}
	l.mu.Unlock()
	for _, r := range list {
		r.close()
	}
	return len(list)
}

func (l *lifecycle) closeUpgrades() int { return l.closeRequests(l.upgrades) }
func (l *lifecycle) closeEventStreams() int {
	return l.closeRequests(l.streams)
}

func (l *lifecycle) beginModelCall(cancel context.CancelFunc, closeConn func()) *modelCall {
	mc := &modelCall{activeRequest: &activeRequest{cancel: cancel, closeConn: closeConn}}
	l.mu.Lock()
	l.modelCalls[mc] = struct{}{}
	l.mu.Unlock()
	return mc
}

func (l *lifecycle) endModelCall(mc *modelCall) {
	if mc == nil {
		return
	}
	l.mu.Lock()
	if mc.cut {
		l.mu.Unlock()
		return
	}
	if _, ok := l.modelCalls[mc]; ok {
		delete(l.modelCalls, mc)
		if l.draining {
			l.completed++
		}
	}
	l.mu.Unlock()
}

func (l *lifecycle) cutModelCalls() int {
	l.mu.Lock()
	list := make([]*modelCall, 0, len(l.modelCalls))
	for mc := range l.modelCalls {
		mc.cut = true
		list = append(list, mc)
		delete(l.modelCalls, mc)
	}
	l.cut += int64(len(list))
	l.mu.Unlock()
	for _, mc := range list {
		mc.close()
	}
	return len(list)
}

func (l *lifecycle) counts() (completed, cut int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.completed, l.cut
}

func (l *lifecycle) activeModelCalls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.modelCalls)
}

func (l *lifecycle) addServer(srv *http.Server) {
	l.mu.Lock()
	l.servers[srv] = struct{}{}
	l.mu.Unlock()
}

func (l *lifecycle) removeServer(srv *http.Server) {
	l.mu.Lock()
	delete(l.servers, srv)
	l.mu.Unlock()
}

// shutdownServers gracefully stops every inner MITM http.Server, closing idle
// connections only after any final response bytes have been flushed.
func (l *lifecycle) shutdownServers(ctx context.Context) {
	l.mu.Lock()
	list := make([]*http.Server, 0, len(l.servers))
	for srv := range l.servers {
		list = append(list, srv)
	}
	l.mu.Unlock()
	var wg sync.WaitGroup
	for _, srv := range list {
		wg.Add(1)
		go func(srv *http.Server) {
			defer wg.Done()
			_ = srv.Shutdown(ctx)
		}(srv)
	}
	wg.Wait()
}

// tunnelIdleTimer resets on activity and fires once after timeout with none.
type tunnelIdleTimer struct {
	timeout time.Duration
	onIdle  func()
	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

func newTunnelIdleTimer(timeout time.Duration, onIdle func()) *tunnelIdleTimer {
	t := &tunnelIdleTimer{timeout: timeout, onIdle: onIdle}
	t.timer = time.AfterFunc(timeout, t.fire)
	return t
}

func (t *tunnelIdleTimer) fire() {
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return
	}
	t.stopped = true
	onIdle := t.onIdle
	t.mu.Unlock()
	if onIdle != nil {
		onIdle()
	}
}

func (t *tunnelIdleTimer) touch() {
	t.mu.Lock()
	if !t.stopped && t.timer != nil {
		t.timer.Reset(t.timeout)
	}
	t.mu.Unlock()
}

func (t *tunnelIdleTimer) stop() {
	t.mu.Lock()
	t.stopped = true
	if t.timer != nil {
		t.timer.Stop()
	}
	t.mu.Unlock()
}

// activityConn resets the idle timer when bytes arrive in either direction.
// Both sides of a tunnel are read by io.Copy, so a read on either side means
// traffic in that direction.
type activityConn struct {
	net.Conn
	idle *tunnelIdleTimer
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.idle != nil {
		c.idle.touch()
	}
	return n, err
}

func (c *activityConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}
