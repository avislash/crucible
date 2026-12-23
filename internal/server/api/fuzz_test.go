package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/termrelay"
)

// maxFuzzInput caps a fuzz input at a few MiB so a target cannot allocate
// without bound.
const maxFuzzInput = 2 << 20

// FuzzRelayFrameHandling feeds arbitrary bytes through the hub side of the
// terminal relay: DecodeFrame first, then the same payload parsing and
// delivery paths machineLink.readLoop uses. Malformed frames are refused
// without a panic, and a valid frame never panics while being dispatched.
func FuzzRelayFrameHandling(f *testing.F) {
	hello, err := json.Marshal(termrelay.Hello{Version: termrelay.Version})
	if err != nil {
		f.Fatalf("marshal hello: %v", err)
	}
	sessions, err := json.Marshal(termrelay.Sessions{})
	if err != nil {
		f.Fatalf("marshal sessions: %v", err)
	}
	openFailed, err := json.Marshal(termrelay.OpenFailed{Error: "not_found"})
	if err != nil {
		f.Fatalf("marshal open failed: %v", err)
	}
	views, err := json.Marshal(termrelay.Views{Views: 1})
	if err != nil {
		f.Fatalf("marshal views: %v", err)
	}
	exit, err := json.Marshal(termrelay.Exit{Code: nil})
	if err != nil {
		f.Fatalf("marshal exit: %v", err)
	}
	seeds := []termrelay.Frame{
		{Type: termrelay.TypeHello, Stream: 1, Payload: hello},
		{Type: termrelay.TypeSessions, Stream: 2, Payload: sessions},
		{Type: termrelay.TypeOpened, Stream: 3, Payload: nil},
		{Type: termrelay.TypeOpenFailed, Stream: 4, Payload: openFailed},
		{Type: termrelay.TypeData, Stream: 5, Payload: []byte("output")},
		{Type: termrelay.TypeViews, Stream: 6, Payload: views},
		{Type: termrelay.TypeExit, Stream: 7, Payload: exit},
		{Type: termrelay.TypeClose, Stream: 8, Payload: nil},
		{Type: termrelay.TypePing, Stream: 9, Payload: nil},
		{Type: termrelay.TypePong, Stream: 10, Payload: nil},
	}
	for _, fr := range seeds {
		encoded, err := termrelay.EncodeFrame(fr)
		if err != nil {
			f.Fatalf("encode seed 0x%02x: %v", fr.Type, err)
		}
		f.Add(encoded)
	}
	f.Add([]byte{})
	f.Add([]byte{termrelay.TypeData, 0, 0, 0})
	f.Add([]byte{0x7f, 0, 0, 0, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}

		fr, err := termrelay.DecodeFrame(data)
		if err != nil {
			return
		}

		// An empty stream map exercises every delivery path without creating a
		// browser view; a frame naming an unknown stream is ignored.
		link := &machineLink{streams: make(map[uint32]*relayStream)}
		switch fr.Type {
		case termrelay.TypeHello:
			var hello termrelay.Hello
			if json.Unmarshal(fr.Payload, &hello) == nil && hello.Version == termrelay.Version {
				link.setSessions(hello.Sessions)
			}
		case termrelay.TypeSessions:
			var sessions termrelay.Sessions
			if json.Unmarshal(fr.Payload, &sessions) == nil {
				link.setSessions(sessions.Sessions)
			}
		case termrelay.TypeOpened:
			link.signalOpen(fr.Stream, "")
		case termrelay.TypeOpenFailed:
			var failed termrelay.OpenFailed
			if json.Unmarshal(fr.Payload, &failed) == nil {
				link.signalOpen(fr.Stream, normalizeOpenError(failed.Error))
			}
		case termrelay.TypeData:
			link.deliverData(fr)
		case termrelay.TypeViews:
			link.deliverViews(fr)
		case termrelay.TypeExit:
			link.deliverExit(fr)
		case termrelay.TypeClose:
			link.closeStream(fr.Stream)
		case termrelay.TypePing, termrelay.TypePong:
			// Keepalive; readLoop acknowledges a ping and ignores a pong.
		default:
			// The hub refuses browser-only frame types from a machine link.
		}
	})
}

// FuzzAPIJSONBodies sends arbitrary bodies to the three unauthenticated or
// token-authenticated JSON endpoints through the real handler with an
// in-memory store. A malformed body must be answered with a 4xx, never a 5xx
// (the fake store does not fail) and never a panic.
func FuzzAPIJSONBodies(f *testing.F) {
	validEvent := event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(time.Now()),
		Machine: testMachineHost,
		Session: testSession,
		Harness: "claude-code",
		Kind:    event.KindPrompt,
		Source:  "claude",
		Data:    map[string]any{"origin": "user"},
	}
	batch, err := json.Marshal(eventsRequest{Events: []event.Event{validEvent}})
	if err != nil {
		f.Fatalf("marshal event batch: %v", err)
	}
	f.Add(uint8(0), batch)
	f.Add(uint8(0), []byte(`{"events":[]}`))
	f.Add(uint8(0), []byte(`not json`))
	f.Add(uint8(1), []byte(`{"name":"laptop","machine":"laptop"}`))
	f.Add(uint8(1), []byte(`{}`))
	f.Add(uint8(2), []byte(`{"username":"admin","password":"wrong"}`))
	f.Add(uint8(2), []byte(`{"username":"unknown","password":"x"}`))
	f.Add(uint8(2), []byte(`not json`))

	f.Fuzz(func(t *testing.T, endpoint uint8, body []byte) {
		if len(body) > maxFuzzInput {
			t.Skip()
		}

		fake := newFakeStore()
		srv := New(Config{Store: fake, Key: testAPIKey, Log: io.Discard})
		// Password verification is a slow PBKDF2; replace it so the fuzzer
		// spends its time on parsing, not on hashing.
		srv.verifyPassword = func(_, _ string) (bool, error) { return false, nil }

		var path string
		switch endpoint % 3 {
		case 0:
			path = "/v1/events"
		case 1:
			path = "/v1/pair"
		default:
			path = "/v1/auth/login"
		}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, bytes.NewReader(body))
		req.Host = "localhost"
		if path == "/v1/events" {
			req.Header.Set("Authorization", "Bearer "+testMachineToken)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code >= http.StatusInternalServerError {
			t.Fatalf("POST %s returned %d: %s", path, rec.Code, rec.Body.String())
		}
	})
}
