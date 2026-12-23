package termrelay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/session"
)

const (
	sessionFrameHello  byte = 1
	sessionFrameInput  byte = 2
	sessionFrameResize byte = 3
	sessionFrameOutput byte = 4
	sessionFrameExit   byte = 5
)

func testToken() string {
	return "relay-" + strconv.FormatInt(time.Now().UnixNano(), 16)
}

func writeSessionFrame(w io.Writer, typ byte, payload []byte) error {
	buf := make([]byte, 5+len(payload))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload))) // #nosec G115 -- test payload
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

func readSessionFrame(r io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(header[1:5])
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return header[0], payload, nil
}

func sessionExitPayload(code int) []byte {
	p := make([]byte, 4)
	binary.BigEndian.PutUint32(p, uint32(code)) // #nosec G115 -- test exit code
	return p
}

// writeMeta writes one session metadata file.
func writeMeta(t *testing.T, runtimeDir, id string) {
	t.Helper()
	dir := filepath.Join(runtimeDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create sessions folder: %v", err)
	}
	meta := session.Meta{
		ID:         id,
		Name:       "claude",
		Argv:       []string{"/bin/cat"},
		Dir:        "/tmp/project",
		Started:    time.Now(),
		HolderPID:  os.Getpid(),
		HarnessPID: os.Getpid(),
		Cols:       80,
		Rows:       24,
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		t.Fatalf("write meta: %v", err)
	}
}

// fakeHolder accepts one session view and speaks the holder protocol.
type fakeHolder struct {
	input  chan []byte
	resize chan session.Size
}

func startFakeHolder(t *testing.T, sockPath string) *fakeHolder {
	t.Helper()
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	h := &fakeHolder{
		input:  make(chan []byte, 4),
		resize: make(chan session.Size, 4),
	}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		typ, payload, err := readSessionFrame(conn)
		if err != nil || typ != sessionFrameHello || len(payload) != 4 {
			return
		}
		_ = writeSessionFrame(conn, sessionFrameOutput, []byte("ready\r\n"))
		for {
			typ, payload, err := readSessionFrame(conn)
			if err != nil {
				return
			}
			switch typ {
			case sessionFrameInput:
				h.input <- append([]byte(nil), payload...)
				_ = writeSessionFrame(conn, sessionFrameExit, sessionExitPayload(7))
				return
			case sessionFrameResize:
				if len(payload) == 4 {
					h.resize <- session.Size{
						Cols: binary.BigEndian.Uint16(payload[0:2]),
						Rows: binary.BigEndian.Uint16(payload[2:4]),
					}
				}
			}
		}
	}()
	return h
}

// sendRelay writes one relay frame. It is safe to call from a server handler.
func sendRelay(conn *websocket.Conn, typ byte, stream uint32, payload []byte) error {
	data, err := EncodeFrame(Frame{Type: typ, Stream: stream, Payload: payload})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageBinary, data)
}

// readRelay reads one relay frame. It is safe to call from a server handler.
func readRelay(conn *websocket.Conn) (Frame, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		return Frame{}, err
	}
	if typ != websocket.MessageBinary {
		return Frame{}, io.ErrUnexpectedEOF
	}
	return DecodeFrame(data)
}

// TestClientServesViewAgainstFakeHolder runs the real relay client against a
// fake hub and a fake session holder. It checks hello, open, opened, data both
// ways, resize, views and exit propagation.
func TestClientServesViewAgainstFakeHolder(t *testing.T) {
	const sessionID = "0123456789abcdef"
	runtimeDir := t.TempDir()
	writeMeta(t, runtimeDir, sessionID)
	holder := startFakeHolder(t, session.SocketPath(runtimeDir, sessionID))

	type observations struct {
		hello   Hello
		opened  bool
		views   []int
		output  []byte
		resize  session.Size
		exit    *int
		hasAuth bool
	}
	seen := make(chan observations, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/relay" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "no auth", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		obs := observations{hasAuth: true}
		fr, err := readRelay(conn)
		if err != nil {
			t.Errorf("read hello: %v", err)
			return
		}
		if fr.Type != TypeHello {
			t.Errorf("first frame type = 0x%02x, want hello", fr.Type)
			return
		}
		if err := json.Unmarshal(fr.Payload, &obs.hello); err != nil {
			t.Errorf("decode hello: %v", err)
			return
		}

		if err := sendRelay(conn, TypeOpen, 1, mustJSON(Open{
			Session: sessionID, Cols: 100, Rows: 30, Term: "xterm-256color",
		})); err != nil {
			t.Errorf("send open: %v", err)
			return
		}
		resizeSent := false
		for {
			fr, err := readRelay(conn)
			if err != nil {
				t.Errorf("read frame: %v", err)
				return
			}
			switch fr.Type {
			case TypeOpened:
				obs.opened = true
			case TypeViews:
				var v Views
				if err := json.Unmarshal(fr.Payload, &v); err != nil {
					t.Errorf("decode views: %v", err)
					return
				}
				obs.views = append(obs.views, v.Views)
			case TypeData:
				obs.output = append(obs.output, fr.Payload...)
				if !resizeSent {
					resizeSent = true
					if err := sendRelay(conn, TypeResize, 1, mustJSON(Resize{Cols: 120, Rows: 40})); err != nil {
						t.Errorf("send resize: %v", err)
						return
					}
					select {
					case obs.resize = <-holder.resize:
					case <-time.After(5 * time.Second):
						t.Error("holder did not receive the resize")
						return
					}
					if err := sendRelay(conn, TypeData, 1, []byte("ls\n")); err != nil {
						t.Errorf("send input: %v", err)
						return
					}
				}
			case TypeExit:
				var exit Exit
				if err := json.Unmarshal(fr.Payload, &exit); err != nil {
					t.Errorf("decode exit: %v", err)
					return
				}
				obs.exit = exit.Code
				seen <- obs
				return
			}
		}
	})

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Config{
		HubURL:         srv.URL,
		RuntimeDir:     runtimeDir,
		TokenSource:    func() (string, error) { return testToken(), nil },
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		PollInterval:   20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	done := make(chan struct{})
	go func() {
		client.Run(ctx)
		close(done)
	}()

	var obs observations
	select {
	case obs = <-seen:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the relay exchange")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("client did not stop")
	}

	if !obs.hasAuth {
		t.Error("client sent no Authorization header")
	}
	if obs.hello.Version != Version || len(obs.hello.Sessions) != 1 {
		t.Fatalf("hello = %+v, want version %d and one session", obs.hello, Version)
	}
	info := obs.hello.Sessions[0]
	if info.ID != sessionID || info.Name != "claude" || info.Harness != "cat" || info.Cwd != "/tmp/project" || info.Cols != 80 || info.Rows != 24 {
		t.Errorf("session = %+v", info)
	}
	if !obs.opened {
		t.Error("client never sent opened")
	}
	if len(obs.views) == 0 || obs.views[len(obs.views)-1] != 1 {
		t.Errorf("views = %v, want a final count of 1", obs.views)
	}
	if string(obs.output) != "ready\r\n" {
		t.Errorf("output = %q, want %q", obs.output, "ready\r\n")
	}
	if obs.resize != (session.Size{Cols: 120, Rows: 40}) {
		t.Errorf("resize = %+v, want 120x40", obs.resize)
	}
	select {
	case input := <-holder.input:
		if string(input) != "ls\n" {
			t.Errorf("holder input = %q, want %q", input, "ls\n")
		}
	default:
		t.Error("holder received no input")
	}
	if obs.exit == nil || *obs.exit != 7 {
		t.Errorf("exit = %v, want 7", obs.exit)
	}
}

// TestClientReconnectsAndReannounces checks that a dropped link is retried and
// the session list is announced again.
func TestClientReconnectsAndReannounces(t *testing.T) {
	const sessionID = "fedcba9876543210"
	runtimeDir := t.TempDir()
	writeMeta(t, runtimeDir, sessionID)
	startFakeHolder(t, session.SocketPath(runtimeDir, sessionID))

	hellos := make(chan Hello, 4)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		fr, err := readRelay(conn)
		if err != nil || fr.Type != TypeHello {
			_ = conn.CloseNow()
			return
		}
		var hello Hello
		if err := json.Unmarshal(fr.Payload, &hello); err != nil {
			_ = conn.CloseNow()
			return
		}
		hellos <- hello
		// Drop every link shortly after hello; the client reconnects.
		<-time.After(50 * time.Millisecond)
		_ = conn.CloseNow()
	})

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Config{
		HubURL:         srv.URL,
		RuntimeDir:     runtimeDir,
		TokenSource:    func() (string, error) { return testToken(), nil },
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	go client.Run(ctx)

	first := waitHello(t, hellos, 5*time.Second)
	second := waitHello(t, hellos, 5*time.Second)
	for i, hello := range []Hello{first, second} {
		if len(hello.Sessions) != 1 || hello.Sessions[0].ID != sessionID {
			t.Errorf("hello %d = %+v, want the session %s", i, hello, sessionID)
		}
	}
	cancel()
}

func waitHello(t *testing.T, ch <-chan Hello, timeout time.Duration) Hello {
	t.Helper()
	select {
	case hello := <-ch:
		return hello
	case <-time.After(timeout):
		t.Fatal("timed out waiting for a hello")
		return Hello{}
	}
}

// TestClientMalformedFrameDoesNotPanic checks that a malformed hub frame ends
// the link without a panic.
func TestClientMalformedFrameDoesNotPanic(t *testing.T) {
	runtimeDir := t.TempDir()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		// A frame with an unknown type.
		_ = conn.Write(ctx, websocket.MessageBinary, []byte{0x7f, 0, 0, 0, 0})
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Config{
		HubURL:         srv.URL,
		RuntimeDir:     runtimeDir,
		TokenSource:    func() (string, error) { return testToken(), nil },
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	done := make(chan struct{})
	go func() {
		client.Run(ctx)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("client did not stop")
	}
}
