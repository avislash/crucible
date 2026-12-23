package termrelay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/session"
)

// sessionFrameError is the holder frame that reports a failed harness start.
const sessionFrameError byte = 6

// newManualLink dials a throwaway WebSocket server and builds a link around the
// connection. Frames the client writes are delivered on the returned channel.
func newManualLink(t *testing.T, runtimeDir string, sessions []SessionInfo) (*link, chan Frame) {
	t.Helper()
	frames := make(chan Frame, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			typ, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				return
			}
			fr, err := DecodeFrame(data)
			if err != nil {
				return
			}
			select {
			case frames <- fr:
			default:
			}
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	conn, _, err := websocket.Dial(ctx, srv.URL, &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the response body.
		HTTPClient: &http.Client{Transport: &http.Transport{Proxy: nil}},
	})
	if err != nil {
		cancel()
		t.Fatalf("dial test link: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = conn.CloseNow()
	})
	client := &Client{
		runtimeDir:   runtimeDir,
		log:          io.Discard,
		pollInterval: 10 * time.Millisecond,
	}
	l := &link{
		client:   client,
		conn:     conn,
		ctx:      ctx,
		cancel:   cancel,
		sessions: append([]SessionInfo(nil), sessions...),
		streams:  make(map[uint32]*clientStream),
	}
	return l, frames
}

func waitFrame(t *testing.T, frames <-chan Frame, want byte) Frame {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case fr := <-frames:
			if fr.Type == want {
				return fr
			}
		case <-deadline:
			t.Fatalf("timed out waiting for frame 0x%02x", want)
		}
	}
}

// ensureSessionsDir creates the sessions folder and an empty socket file so
// session.List sees a live session.
func ensureSessionsDir(t *testing.T, runtimeDir, id string) {
	t.Helper()
	dir := filepath.Join(runtimeDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create sessions folder: %v", err)
	}
	sock := session.SocketPath(runtimeDir, id)
	if _, err := os.Lstat(sock); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(sock, nil, 0o600); err != nil {
			t.Fatalf("create session socket placeholder: %v", err)
		}
	}
}

func newStubStream(l *link, id uint32, sessionID string) *clientStream {
	ctx, cancel := context.WithCancel(l.ctx)
	pr, pw := io.Pipe()
	return &clientStream{
		id:      id,
		session: sessionID,
		link:    l,
		ctx:     ctx,
		cancel:  cancel,
		pr:      pr,
		pw:      pw,
		input:   make(chan []byte, 1),
		resize:  make(chan session.Size, 1),
	}
}

// TestCoverageNew covers New's validation and defaulting.
func TestCoverageNew(t *testing.T) {
	if _, err := New(Config{HubURL: " ", TokenSource: func() (string, error) { return "", nil }}); err == nil {
		t.Error("New() accepted an empty hub address")
	}
	if _, err := New(Config{HubURL: "http://127.0.0.1:8800"}); err == nil {
		t.Error("New() accepted a nil token source")
	}

	// Default runtime folder. Point XDG_RUNTIME_DIR at a private temp folder.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	c, err := New(Config{HubURL: "http://127.0.0.1:8800/", TokenSource: func() (string, error) { return "synthetic", nil }})
	if err != nil {
		t.Fatalf("New(defaults) error = %v", err)
	}
	if c.hubURL != "http://127.0.0.1:8800" {
		t.Errorf("hubURL = %q, want the trailing slash trimmed", c.hubURL)
	}
	if c.runtimeDir == "" || c.log != io.Discard || c.pollInterval != DefaultPollInterval ||
		c.initialBackoff != DefaultInitialBackoff || c.maxBackoff != DefaultMaxBackoff {
		t.Errorf("New(defaults) = %+v, want the documented defaults", c)
	}

	// A too-small maximum is raised to the initial backoff.
	c, err = New(Config{
		HubURL:         "http://127.0.0.1:8800",
		RuntimeDir:     t.TempDir(),
		TokenSource:    func() (string, error) { return "synthetic", nil },
		InitialBackoff: time.Second,
		MaxBackoff:     time.Millisecond,
		PollInterval:   time.Minute,
	})
	if err != nil {
		t.Fatalf("New(custom) error = %v", err)
	}
	if c.maxBackoff != c.initialBackoff {
		t.Errorf("maxBackoff = %v, want the initial backoff %v", c.maxBackoff, c.initialBackoff)
	}

	// A runtime folder that cannot be created is reported.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	t.Setenv("XDG_RUNTIME_DIR", blocker)
	if _, err := New(Config{HubURL: "http://127.0.0.1:8800", TokenSource: func() (string, error) { return "", nil }}); err == nil {
		t.Error("New() with an unusable runtime folder returned no error")
	}
}

func TestCoverageWaitToken(t *testing.T) {
	c := &Client{log: io.Discard}

	// A token is returned immediately.
	c.tokenSource = func() (string, error) { return "synthetic-token", nil }
	if token, ok := c.waitToken(context.Background()); !ok || token != "synthetic-token" {
		t.Errorf("waitToken(token) = (%q, %v)", token, ok)
	}

	// A cancelled context with a failing source stops the wait.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.tokenSource = func() (string, error) { return "", errors.New("synthetic source failure") }
	if token, ok := c.waitToken(ctx); ok || token != "" {
		t.Errorf("waitToken(cancelled, error) = (%q, %v), want stopped", token, ok)
	}

	// A cancelled context with an empty token also stops the wait.
	c.tokenSource = func() (string, error) { return "", nil }
	if token, ok := c.waitToken(ctx); ok || token != "" {
		t.Errorf("waitToken(cancelled, empty) = (%q, %v), want stopped", token, ok)
	}
}

func TestCoverageWatchSessionsAnnouncesChanges(t *testing.T) {
	runtimeDir := t.TempDir()
	l, frames := newManualLink(t, runtimeDir, nil)
	go l.watchSessions()

	// Add a session metadata file; the fingerprint changes and the client must
	// announce the new list.
	writeMeta(t, runtimeDir, "0123456789abcdef")
	ensureSessionsDir(t, runtimeDir, "0123456789abcdef")
	fr := waitFrame(t, frames, TypeSessions)
	var sessions Sessions
	if err := json.Unmarshal(fr.Payload, &sessions); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(sessions.Sessions) != 1 || sessions.Sessions[0].ID != "0123456789abcdef" {
		t.Errorf("sessions = %+v, want the added session", sessions)
	}
	l.cancel()
}

func TestCoverageWatchSessionsSendFailureCancels(t *testing.T) {
	l, _ := newManualLink(t, t.TempDir(), nil)
	_ = l.conn.CloseNow()
	go l.watchSessions()

	// Wait for the link context to be cancelled by the failed send. The poll
	// ticker fires every 10ms; the first change is the initial empty list, so
	// make sure the fingerprint starts empty and add a session after a tick.
	writeMeta(t, l.client.runtimeDir, "fedcba9876543210")
	ensureSessionsDir(t, l.client.runtimeDir, "fedcba9876543210")
	select {
	case <-l.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("watchSessions did not cancel the link after a send failure")
	}
}

func TestCoveragePingLoopContext(t *testing.T) {
	l, _ := newManualLink(t, t.TempDir(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l.ctx, l.cancel = ctx, cancel
	done := make(chan struct{})
	go func() {
		l.pingLoop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pingLoop did not stop on a cancelled context")
	}
}

// TestCoveragePingLoopWriteFailure covers the ticker branch. pingInterval is a
// package constant of 20 seconds, so this test waits one interval. The
// connection is closed first, which makes the first ping write fail and cancel
// the link.
func TestCoveragePingLoopWriteFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("waits one 20-second ping interval")
	}
	l, _ := newManualLink(t, t.TempDir(), nil)
	_ = l.conn.CloseNow()
	done := make(chan struct{})
	go func() {
		l.pingLoop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(pingInterval + 10*time.Second):
		t.Fatal("pingLoop did not stop after a failed ping")
	}
}

func TestCoverageHandleOpenErrors(t *testing.T) {
	runtimeDir := t.TempDir()
	l, frames := newManualLink(t, runtimeDir, []SessionInfo{{ID: "sess"}})

	// Stream id zero.
	l.handleOpen(Frame{Type: TypeOpen, Stream: 0, Payload: []byte(`{"session":"sess"}`)})
	if fr := waitFrame(t, frames, TypeOpenFailed); string(fr.Payload) != `{"error":"failed"}` {
		t.Errorf("open stream 0 = %s", fr.Payload)
	}

	// Invalid payload.
	l.handleOpen(Frame{Type: TypeOpen, Stream: 1, Payload: []byte("not json")})
	if fr := waitFrame(t, frames, TypeOpenFailed); string(fr.Payload) != `{"error":"failed"}` {
		t.Errorf("open bad payload = %s", fr.Payload)
	}

	// Empty session name.
	l.handleOpen(Frame{Type: TypeOpen, Stream: 2, Payload: []byte(`{"session":""}`)})
	if fr := waitFrame(t, frames, TypeOpenFailed); string(fr.Payload) != `{"error":"failed"}` {
		t.Errorf("open empty session = %s", fr.Payload)
	}

	// Duplicate stream id.
	l.streams[3] = newStubStream(l, 3, "sess")
	l.handleOpen(Frame{Type: TypeOpen, Stream: 3, Payload: []byte(`{"session":"sess"}`)})
	if fr := waitFrame(t, frames, TypeOpenFailed); string(fr.Payload) != `{"error":"failed"}` {
		t.Errorf("open duplicate = %s", fr.Payload)
	}

	// Unknown session.
	l.handleOpen(Frame{Type: TypeOpen, Stream: 4, Payload: []byte(`{"session":"missing"}`)})
	if fr := waitFrame(t, frames, TypeOpenFailed); string(fr.Payload) != `{"error":"not_found"}` {
		t.Errorf("open unknown session = %s", fr.Payload)
	}

	// Known session with no holder socket.
	l.handleOpen(Frame{Type: TypeOpen, Stream: 5, Payload: []byte(`{"session":"sess"}`)})
	if fr := waitFrame(t, frames, TypeOpenFailed); string(fr.Payload) != `{"error":"not_found"}` {
		t.Errorf("open missing socket = %s", fr.Payload)
	}

	// A regular file at the socket path passes Lstat; Attach then fails with
	// ErrConnect and runView reports "failed".
	ensureSessionsDir(t, runtimeDir, "sess")
	sock := session.SocketPath(runtimeDir, "sess")
	if err := os.WriteFile(sock, []byte("not a socket"), 0o600); err != nil {
		t.Fatalf("write fake socket: %v", err)
	}
	l.handleOpen(Frame{Type: TypeOpen, Stream: 6, Payload: []byte(`{"session":"sess","cols":80,"rows":24}`)})
	if fr := waitFrame(t, frames, TypeOpenFailed); string(fr.Payload) != `{"error":"failed"}` {
		t.Errorf("open regular-file socket = %s", fr.Payload)
	}
}

func TestCoverageHandleDataResizeClose(t *testing.T) {
	l, frames := newManualLink(t, t.TempDir(), nil)

	// Data for an unknown stream is ignored.
	l.handleData(Frame{Type: TypeData, Stream: 9, Payload: []byte("ignored")})

	// A stream whose input queue is full is closed and removed.
	full := newStubStream(l, 1, "sess")
	full.input <- []byte("already queued")
	l.streams[1] = full
	l.handleData(Frame{Type: TypeData, Stream: 1, Payload: []byte("more")})
	if fr := waitFrame(t, frames, TypeClose); fr.Stream != 1 {
		t.Errorf("close frame stream = %d, want 1", fr.Stream)
	}
	if l.stream(1) != nil {
		t.Error("full stream was not removed")
	}

	// Resize with invalid JSON is ignored; a valid one is queued.
	st := newStubStream(l, 2, "sess")
	l.streams[2] = st
	l.handleResize(Frame{Type: TypeResize, Stream: 2, Payload: []byte("not json")})
	l.handleResize(Frame{Type: TypeResize, Stream: 2, Payload: []byte(`{"cols":100,"rows":40}`)})
	select {
	case sz := <-st.resize:
		if sz != (session.Size{Cols: 100, Rows: 40}) {
			t.Errorf("resize = %+v, want 100x40", sz)
		}
	case <-time.After(time.Second):
		t.Error("resize was not queued")
	}

	// Close detaches a view and leaves the session running.
	l.handleClose(Frame{Type: TypeClose, Stream: 2})
	if l.stream(2) != nil {
		t.Error("closed stream was not removed")
	}
	// Closing an unknown stream is harmless.
	l.handleClose(Frame{Type: TypeClose, Stream: 99})
}

// startModeHolder starts a unix listener that speaks the holder protocol and
// behaves according to mode.
func startModeHolder(t *testing.T, sockPath, mode string) <-chan struct{} {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		t.Fatalf("create holder folder: %v", err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		typ, _, err := readSessionFrame(conn)
		if err != nil || typ != sessionFrameHello {
			return
		}
		accepted <- struct{}{}
		switch mode {
		case "detach":
			// Stay connected until the client cancels.
			_, _ = io.Copy(io.Discard, conn)
		case "starterr":
			payload := make([]byte, 4+len("synthetic start failure"))
			binary.BigEndian.PutUint32(payload[0:4], uint32(42))
			copy(payload[4:], "synthetic start failure")
			_ = writeSessionFrame(conn, sessionFrameError, payload)
			time.Sleep(50 * time.Millisecond)
		case "close":
			// Closing without a frame makes Attach report a read error.
		}
	}()
	return accepted
}

func TestCoverageRunViewBranches(t *testing.T) {
	t.Run("missing socket", func(t *testing.T) {
		runtimeDir := t.TempDir()
		l, frames := newManualLink(t, runtimeDir, nil)
		st := newStubStream(l, 1, "sess")
		st.sock = filepath.Join(runtimeDir, "missing.sock")
		l.runView(st, 80, 24)
		fr := waitFrame(t, frames, TypeOpenFailed)
		if string(fr.Payload) != `{"error":"not_found"}` {
			t.Errorf("missing socket = %s", fr.Payload)
		}
	})

	t.Run("regular file socket", func(t *testing.T) {
		runtimeDir := t.TempDir()
		l, frames := newManualLink(t, runtimeDir, nil)
		st := newStubStream(l, 1, "sess")
		st.sock = filepath.Join(runtimeDir, "regular.sock")
		if err := os.WriteFile(st.sock, []byte("x"), 0o600); err != nil {
			t.Fatalf("write socket: %v", err)
		}
		l.runView(st, 80, 24)
		fr := waitFrame(t, frames, TypeOpenFailed)
		if string(fr.Payload) != `{"error":"failed"}` {
			t.Errorf("regular file socket = %s", fr.Payload)
		}
	})

	t.Run("detach on cancel", func(t *testing.T) {
		runtimeDir := t.TempDir()
		l, frames := newManualLink(t, runtimeDir, nil)
		sock := session.SocketPath(runtimeDir, "sess")
		accepted := startModeHolder(t, sock, "detach")
		st := newStubStream(l, 1, "sess")
		st.sock = sock
		go l.runView(st, 80, 24)
		<-accepted
		waitFrame(t, frames, TypeOpened)
		st.cancel()
		// No exit or close frame is expected after a detach.
	})

	t.Run("start error", func(t *testing.T) {
		runtimeDir := t.TempDir()
		l, frames := newManualLink(t, runtimeDir, nil)
		sock := session.SocketPath(runtimeDir, "sess")
		startModeHolder(t, sock, "starterr")
		st := newStubStream(l, 1, "sess")
		st.sock = sock
		l.runView(st, 80, 24)
		fr := waitFrame(t, frames, TypeExit)
		var exit Exit
		if err := json.Unmarshal(fr.Payload, &exit); err != nil {
			t.Fatalf("decode exit: %v", err)
		}
		if exit.Code == nil || *exit.Code != 42 {
			t.Errorf("exit = %+v, want 42", exit)
		}
	})

	t.Run("read error closes", func(t *testing.T) {
		runtimeDir := t.TempDir()
		l, frames := newManualLink(t, runtimeDir, nil)
		sock := session.SocketPath(runtimeDir, "sess")
		startModeHolder(t, sock, "close")
		st := newStubStream(l, 1, "sess")
		st.sock = sock
		l.runView(st, 80, 24)
		waitFrame(t, frames, TypeClose)
	})

	// The panic-recovery branch requires session.Attach to panic; there is no
	// seam to inject that, so it is left uncovered.
}

func TestCoverageCloseAllStreams(t *testing.T) {
	l, _ := newManualLink(t, t.TempDir(), nil)
	first := newStubStream(l, 1, "sess")
	second := newStubStream(l, 2, "sess")
	l.streams[1] = first
	l.streams[2] = second
	l.closeAllStreams()
	if len(l.streams) != 0 {
		t.Errorf("streams left = %d, want 0", len(l.streams))
	}
	for _, st := range []*clientStream{first, second} {
		select {
		case <-st.ctx.Done():
		default:
			t.Error("closeAllStreams did not cancel a stream")
		}
	}
}

func TestCoverageStreamWriter(t *testing.T) {
	l, frames := newManualLink(t, t.TempDir(), nil)
	st := newStubStream(l, 1, "sess")
	l.streams[1] = st

	w := &streamWriter{link: l, stream: st}
	n, err := w.Write([]byte("hello"))
	if err != nil || n != 5 {
		t.Fatalf("Write() = (%d, %v)", n, err)
	}
	waitFrame(t, frames, TypeOpened)
	if fr := waitFrame(t, frames, TypeData); string(fr.Payload) != "hello" {
		t.Errorf("data = %q, want hello", fr.Payload)
	}
	// A second sendOpened is a no-op.
	if err := st.sendOpened(); err != nil {
		t.Errorf("second sendOpened() = %v", err)
	}

	// A closed connection makes Write fail.
	_ = l.conn.CloseNow()
	if _, err := w.Write([]byte("again")); err == nil {
		t.Error("Write() on a closed connection returned no error")
	}
}

func TestCoverageListSessionsAndHelpers(t *testing.T) {
	c := &Client{runtimeDir: t.TempDir(), log: io.Discard}

	// A runtime folder that does not exist returns an empty list.
	c.runtimeDir = filepath.Join(t.TempDir(), "missing")
	if got := c.listSessions(); len(got) != 0 {
		t.Errorf("listSessions(missing) = %+v, want empty", got)
	}

	// A metadata file with zero size falls back to 80x24, and a nil Argv
	// leaves the harness empty.
	c.runtimeDir = t.TempDir()
	dir := filepath.Join(c.runtimeDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	meta := session.Meta{ID: "abc", Name: "claude", Dir: "/tmp/project", Started: time.Now(), HolderPID: os.Getpid()}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "abc.json"), data, 0o600); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	if err := os.WriteFile(session.SocketPath(c.runtimeDir, "abc"), nil, 0o600); err != nil {
		t.Fatalf("write socket placeholder: %v", err)
	}
	infos := c.listSessions()
	if len(infos) != 1 || infos[0].ID != "abc" || infos[0].Harness != "" || infos[0].Cols != 80 || infos[0].Rows != 24 {
		t.Errorf("listSessions() = %+v", infos)
	}

	if fingerprint(infos) == fingerprint(nil) {
		t.Error("fingerprint did not change with the session list")
	}

	// sendLatestSize replaces a stale queued size.
	ch := make(chan session.Size, 1)
	ch <- session.Size{Cols: 1, Rows: 1}
	sendLatestSize(ch, session.Size{Cols: 2, Rows: 2})
	if got := <-ch; got != (session.Size{Cols: 2, Rows: 2}) {
		t.Errorf("sendLatestSize queued %+v, want the latest size", got)
	}

	// sleep reports false when the context is cancelled and true otherwise.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if sleep(cancelled, time.Second) {
		t.Error("sleep(cancelled) = true")
	}
	if !sleep(context.Background(), time.Millisecond) {
		t.Error("sleep(timer) = false")
	}

	// logf writes one line.
	var buf logBuffer
	c.log = &buf
	c.logf("event %d", 1)
	if buf.String() != "termrelay: event 1\n" {
		t.Errorf("logf = %q", buf.String())
	}
}

type logBuffer struct {
	data []byte
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *logBuffer) String() string { return string(b.data) }
