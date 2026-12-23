//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/session"
	"github.com/avislash/crucible/internal/termrelay"
)

// TestTerminalRelay hosts a real PTY session, checks that it is listed for a
// signed-in browser once terminal access is allowed, attaches a browser-side
// WebSocket, types into it, and checks that denying access closes the view.
func TestTerminalRelay(t *testing.T) {
	s := newStack(t)

	sessionID, err := session.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	// A tiny shell that says it is ready and echoes every line it reads.
	const script = `printf 'ready\n'; while IFS= read -r line; do printf 'got:%s\n' "$line"; done`

	hostCtx, hostCancel := context.WithCancel(context.Background())
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		_, err := session.Host(hostCtx, s.runtimeDir, session.Spec{
			ID:   sessionID,
			Name: "e2e-shell",
			Argv: []string{"/bin/sh", "-c", script},
			Dir:  s.runtimeDir,
			Env:  os.Environ(),
			Size: session.Size{Cols: 80, Rows: 24},
		})
		if err != nil && hostCtx.Err() == nil {
			t.Errorf("session.Host: %v", err)
		}
	}()
	t.Cleanup(func() {
		hostCancel()
		select {
		case <-hostDone:
		case <-time.After(10 * time.Second):
			t.Errorf("session.Host did not stop")
		}
	})

	// The session must be listed, and allowed, once the hub owner grants
	// terminal access.
	s.setTerminalAllowed(t, true)
	var listed terminalEntry
	waitFor(t, setupTimeout, "the hosted session to appear on /v1/terminals", func() bool {
		for _, entry := range s.listTerminals(t) {
			if entry.Machine == s.clientName && entry.Session == sessionID {
				listed = entry
				return entry.Allowed
			}
		}
		return false
	})
	if listed.Name != "e2e-shell" {
		t.Errorf("terminal name = %q, want e2e-shell", listed.Name)
	}

	// Attach a browser view with the standard WebSocket client the project
	// uses (coder/websocket). The dial context is not cancelled after the
	// handshake, so the upgraded connection stays usable for the whole test.
	path := "/v1/terminal/" + s.clientName + "/" + sessionID + "?cols=80&rows=24&term=xterm"
	wsURL := "ws" + strings.TrimPrefix(s.apiURL, "http") + path
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPClient: noProxyHTTPClient(), //nolint:bodyclose // websocket.Dial owns the response body.
		HTTPHeader: http.Header{
			"Cookie": []string{s.cookieHeader()},
			"Origin": []string{s.apiURL},
		},
	})
	if err != nil {
		t.Fatalf("dial terminal: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	// A full terminal output chunk is outputChunkSize (32 KiB) plus the 5-byte
	// relay header. coder/websocket's default client read limit is 32 KiB, so
	// without this the client closes the connection on the first full chunk and
	// every later frame is lost. This was the "dropped frames" seen earlier.
	conn.SetReadLimit(int64(termrelay.MaxFramePayload + 5))

	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	readFrame := func(ctx context.Context) (termrelay.Frame, error) {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return termrelay.Frame{}, err
		}
		if typ != websocket.MessageBinary {
			t.Fatalf("message type = %v, want binary", typ)
		}
		return termrelay.DecodeFrame(data)
	}

	// Wait for the session's opening output.
	var output []byte
	for !bytes.Contains(output, []byte("ready")) {
		frame, err := readFrame(ctx)
		if err != nil {
			t.Fatalf("read terminal before opening: %v", err)
		}
		switch frame.Type {
		case termrelay.TypeData:
			output = append(output, frame.Payload...)
		case termrelay.TypeError:
			t.Fatalf("terminal error: %s", frame.Payload)
		}
	}

	// Type into the session and check the output comes back.
	input, err := termrelay.EncodeFrame(termrelay.Frame{Type: termrelay.TypeData, Payload: []byte("ping\n")})
	if err != nil {
		t.Fatalf("encode terminal input: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, input); err != nil {
		t.Fatalf("write terminal input: %v", err)
	}
	for !bytes.Contains(output, []byte("got:ping")) {
		frame, err := readFrame(ctx)
		if err != nil {
			t.Fatalf("read terminal after input: %v; output so far:\n%s", err, output)
		}
		switch frame.Type {
		case termrelay.TypeData:
			output = append(output, frame.Payload...)
		case termrelay.TypeError:
			t.Fatalf("terminal error: %s", frame.Payload)
		}
	}

	// Denying access must close the browser view.
	s.setTerminalAllowed(t, false)
	denyCtx, denyCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer denyCancel()
	for {
		frame, err := readFrame(denyCtx)
		if err != nil {
			if denyCtx.Err() != nil {
				t.Fatalf("denying access did not close the view")
			}
			return
		}
		if frame.Type == termrelay.TypeError || frame.Type == termrelay.TypeClose {
			return
		}
	}
}
