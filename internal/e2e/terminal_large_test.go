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

// TestTerminalRelayLargeOutput is the regression test for the "dropped frames"
// seen when the browser side used coder/websocket. The holder sends output in
// chunks of outputChunkSize (32 KiB) and the relay adds a 5-byte header, so one
// full chunk is a 32773-byte WebSocket message. coder/websocket's client
// enforces a 32769-byte default read limit, closes the connection with
// ErrMessageTooBig on the first full chunk, and every later frame is lost.
// Calling SetReadLimit on the client (as TestTerminalRelay does) fixes it.
//
// This test reads 100000 bytes of output through the real stack with a
// standard client and asserts every byte arrives. Remove the SetReadLimit call
// and it fails on the first frame.
func TestTerminalRelayLargeOutput(t *testing.T) {
	s := newStack(t)

	sessionID, err := session.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	// 100000 bytes of 'x', then a marker, then stay alive until cancelled.
	const script = `head -c 100000 /dev/zero | tr '\0' 'x'; printf '\nBIGDONE\n'; while :; do sleep 1; done`
	const wantX = 100000

	hostCtx, hostCancel := context.WithCancel(context.Background())
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		_, err := session.Host(hostCtx, s.runtimeDir, session.Spec{
			ID:   sessionID,
			Name: "e2e-large",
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

	s.setTerminalAllowed(t, true)
	waitFor(t, setupTimeout, "the hosted session to appear on /v1/terminals", func() bool {
		for _, entry := range s.listTerminals(t) {
			if entry.Machine == s.clientName && entry.Session == sessionID {
				return entry.Allowed
			}
		}
		return false
	})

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
	conn.SetReadLimit(int64(termrelay.MaxFramePayload + 5))

	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	var output []byte
	for !bytes.Contains(output, []byte("BIGDONE")) {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read after %d bytes: %v (a client read limit below %d closes the connection on a full chunk)",
				len(output), err, termrelay.MaxFramePayload+5)
		}
		if typ != websocket.MessageBinary {
			t.Fatalf("message type = %v, want binary", typ)
		}
		frame, err := termrelay.DecodeFrame(data)
		if err != nil {
			t.Fatalf("decode terminal frame: %v", err)
		}
		switch frame.Type {
		case termrelay.TypeData:
			output = append(output, frame.Payload...)
		case termrelay.TypeError:
			t.Fatalf("terminal error: %s", frame.Payload)
		}
	}
	if got := bytes.Count(output, []byte("x")); got != wantX {
		t.Fatalf("received %d of %d output bytes; frames were dropped", got, wantX)
	}
}
