package api

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/session"
	"github.com/avislash/crucible/internal/termrelay"
)

// Session-holder protocol frames used by the fake holder.
const (
	holderFrameHello  byte = 1
	holderFrameInput  byte = 2
	holderFrameResize byte = 3
	holderFrameOutput byte = 4
	holderFrameExit   byte = 5
)

func writeHolderFrame(w io.Writer, typ byte, payload []byte) error {
	buf := make([]byte, 5+len(payload))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload))) // #nosec G115 -- test payload
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

func readHolderFrame(r io.Reader) (byte, []byte, error) {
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

// startFakeHolder creates the metadata and socket for one session and serves a
// single view. It writes "hello from holder" and reports typed input.
func startFakeHolder(t *testing.T, runtimeDir, id string) <-chan []byte {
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

	sockPath := session.SocketPath(runtimeDir, id)
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	input := make(chan []byte, 4)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		typ, payload, err := readHolderFrame(conn)
		if err != nil || typ != holderFrameHello || len(payload) != 4 {
			return
		}
		_ = writeHolderFrame(conn, holderFrameOutput, []byte("hello from holder\r\n"))
		for {
			typ, payload, err := readHolderFrame(conn)
			if err != nil {
				return
			}
			switch typ {
			case holderFrameInput:
				input <- append([]byte(nil), payload...)
				_ = writeHolderFrame(conn, holderFrameExit, []byte{0, 0, 0, 0})
				return
			case holderFrameResize:
				// Ignore; the client sends resizes but the fake holder only
				// needs to keep reading.
			}
		}
	}()
	return input
}

// readBrowserUntil reads frames until one of the wanted type arrives, skipping
// view-count frames the client may interleave.
func readBrowserUntil(t *testing.T, conn *websocket.Conn, want byte) termrelay.Frame {
	t.Helper()
	for i := 0; i < 10; i++ {
		fr := readBrowser(t, conn)
		if fr.Type == want {
			return fr
		}
		if fr.Type == termrelay.TypeViews {
			continue
		}
		t.Fatalf("browser frame = 0x%02x, want 0x%02x", fr.Type, want)
	}
	t.Fatalf("never received frame 0x%02x", want)
	return termrelay.Frame{}
}

// TestRealClientAgainstRealAPIAndFakeHolder wires the real relay client to the
// real API server and a fake session holder: the browser attaches, receives
// holder output, and its input reaches the holder.
func TestRealClientAgainstRealAPIAndFakeHolder(t *testing.T) {
	const sessionID = "aaaabbbbccccdddd"
	srv, st := newRelayTestServer(t, nil)
	st.allowTerminal(testMachineName)

	runtimeDir := t.TempDir()
	input := startFakeHolder(t, runtimeDir, sessionID)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := termrelay.New(termrelay.Config{
		HubURL:         srv.URL,
		RuntimeDir:     runtimeDir,
		TokenSource:    func() (string, error) { return testMachineToken, nil },
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		PollInterval:   20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("termrelay.New: %v", err)
	}
	done := make(chan struct{})
	go func() {
		client.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("relay client did not stop")
		}
	})

	waitForTerminals(t, srv, sessionID, 0)

	browser, resp, err := dialBrowser(t, srv, testMachineName, sessionID, relayTestCookie(), relayTestOrigin(srv)) //nolint:bodyclose // websocket.Dial owns the response body.
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial browser: %v (status %d)", err, status)
	}

	// The holder's output reaches the browser. The real client also reports a
	// view count, which may arrive first.
	out := readBrowserUntil(t, browser, termrelay.TypeData)
	if string(out.Payload) != "hello from holder\r\n" {
		t.Fatalf("browser output = %+v", out)
	}

	// Browser input reaches the holder.
	sendBrowser(t, browser, termrelay.TypeData, []byte("typed\n"))
	select {
	case got := <-input:
		if string(got) != "typed\n" {
			t.Errorf("holder input = %q, want %q", got, "typed\n")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("holder received no input")
	}

	// The holder exits; the browser gets the exit and close.
	exit := readBrowserUntil(t, browser, termrelay.TypeExit)
	var code termrelay.Exit
	if err := json.Unmarshal(exit.Payload, &code); err != nil || code.Code == nil || *code.Code != 0 {
		t.Fatalf("exit payload = %s (%v)", exit.Payload, err)
	}
	closeFrame := readBrowserUntil(t, browser, termrelay.TypeClose)
	_ = closeFrame

	_ = browser.CloseNow()
	waitForTerminals(t, srv, sessionID, 0)
}
