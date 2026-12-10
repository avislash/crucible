package service

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type fakeAccept struct {
	conn net.Conn
	err  error
}

// fakeListener lets a test decide what Accept returns.
type fakeListener struct {
	ctx       context.Context
	accepts   chan fakeAccept
	closed    chan struct{}
	closeOnce sync.Once
}

func newFakeListener(ctx context.Context) *fakeListener {
	return &fakeListener{
		ctx:     ctx,
		accepts: make(chan fakeAccept),
		closed:  make(chan struct{}),
	}
}

func (l *fakeListener) Accept() (net.Conn, error) {
	select {
	case result := <-l.accepts:
		return result.conn, result.err
	case <-l.closed:
		return nil, net.ErrClosed
	case <-l.ctx.Done():
		return nil, l.ctx.Err()
	}
}

func (l *fakeListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *fakeListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "fake", Net: "unix"}
}

func TestAcceptLoopRetriesTemporaryErrors(t *testing.T) {
	log := &safeBuffer{}
	svc := New(Config{Log: log, Machine: "laptop"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln := newFakeListener(ctx)

	handled := make(chan net.Conn, 1)
	done := make(chan struct{})
	go func() {
		svc.acceptLoop(ctx, ln, "events: ", func(conn net.Conn) {
			handled <- conn
			_ = conn.Close()
		}, nil)
		close(done)
	}()

	temporary := &net.OpError{Op: "accept", Net: "unix", Err: syscall.EMFILE}
	for i := 0; i < 3; i++ {
		ln.accepts <- fakeAccept{err: temporary}
	}
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	ln.accepts <- fakeAccept{conn: server}

	select {
	case conn := <-handled:
		_ = conn.Close()
	case <-time.After(testTimeout):
		t.Fatal("accept loop did not handle a connection after temporary errors")
	}

	// Three errors inside one second produce one log line.
	if got := strings.Count(log.String(), "accept:"); got != 1 {
		t.Errorf("logged %d accept errors, want 1 (rate-limited); log:\n%s", got, log.String())
	}

	_ = ln.Close()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("accept loop did not stop after the listener closed")
	}
}

func TestAcceptLoopStopsOnContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	svc := New(Config{Log: io.Discard, Machine: "laptop"})
	ln := newFakeListener(ctx)

	done := make(chan struct{})
	go func() {
		svc.acceptLoop(ctx, ln, "", func(net.Conn) {}, nil)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("accept loop did not stop when the context was cancelled")
	}
}
