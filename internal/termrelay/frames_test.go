package termrelay

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestFrameRoundTrip(t *testing.T) {
	payloads := map[byte][]byte{
		TypeHello:      []byte(`{"version":1,"sessions":[]}`),
		TypeSessions:   []byte(`{"sessions":[]}`),
		TypeOpen:       []byte(`{"session":"0123456789abcdef","cols":80,"rows":24,"term":"xterm-256color"}`),
		TypeOpened:     nil,
		TypeOpenFailed: []byte(`{"error":"not_found"}`),
		TypeData:       []byte("hello\x1b[31mworld"),
		TypeResize:     []byte(`{"cols":120,"rows":40}`),
		TypeViews:      []byte(`{"views":2}`),
		TypeExit:       []byte(`{"code":0}`),
		TypeClose:      nil,
		TypePing:       nil,
		TypePong:       nil,
		TypeError:      []byte(`{"error":"too_slow"}`),
	}
	for typ, payload := range payloads {
		encoded, err := EncodeFrame(Frame{Type: typ, Stream: 7, Payload: payload})
		if err != nil {
			t.Fatalf("EncodeFrame(0x%02x): %v", typ, err)
		}
		got, err := DecodeFrame(encoded)
		if err != nil {
			t.Fatalf("DecodeFrame(0x%02x): %v", typ, err)
		}
		if got.Type != typ || got.Stream != 7 || !bytes.Equal(got.Payload, payload) {
			t.Errorf("round trip 0x%02x = %+v, want type 0x%02x stream 7 payload %q", typ, got, typ, payload)
		}
	}
}

func TestDecodeFrameMalformed(t *testing.T) {
	cases := map[string]struct {
		data []byte
		want error
	}{
		"empty":        {nil, ErrFrameTooShort},
		"short header": {[]byte{TypeData, 0, 0, 0}, ErrFrameTooShort},
		"unknown type": {[]byte{0x7f, 0, 0, 0, 0}, ErrFrameType},
		"oversized":    {append([]byte{TypeData, 0, 0, 0, 0}, make([]byte, MaxFramePayload+1)...), ErrFrameTooLarge},
	}
	for name, tc := range cases {
		_, err := DecodeFrame(tc.data)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: DecodeFrame error = %v, want %v", name, err, tc.want)
		}
	}
}

func TestEncodeFrameRejects(t *testing.T) {
	if _, err := EncodeFrame(Frame{Type: 0x7f}); !errors.Is(err, ErrFrameType) {
		t.Errorf("unknown type error = %v, want ErrFrameType", err)
	}
	if _, err := EncodeFrame(Frame{Type: TypeData, Payload: make([]byte, MaxFramePayload+1)}); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("oversized payload error = %v, want ErrFrameTooLarge", err)
	}
}

func TestPayloadJSON(t *testing.T) {
	started := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	hello, err := json.Marshal(Hello{
		Version: Version,
		Sessions: []SessionInfo{{
			ID:        "0123456789abcdef",
			Name:      "claude",
			Harness:   "claude",
			Cwd:       "/tmp/project",
			StartedAt: started,
			Cols:      80,
			Rows:      24,
		}},
	})
	if err != nil {
		t.Fatalf("marshal hello: %v", err)
	}
	var decoded Hello
	if err := json.Unmarshal(hello, &decoded); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	if decoded.Version != Version || len(decoded.Sessions) != 1 || decoded.Sessions[0].ID != "0123456789abcdef" {
		t.Errorf("hello = %+v", decoded)
	}

	code := 3
	exit, err := json.Marshal(Exit{Code: &code})
	if err != nil {
		t.Fatalf("marshal exit: %v", err)
	}
	if string(exit) != `{"code":3}` {
		t.Errorf("exit = %s", exit)
	}
	nullExit, err := json.Marshal(Exit{})
	if err != nil {
		t.Fatalf("marshal null exit: %v", err)
	}
	if string(nullExit) != `{"code":null}` {
		t.Errorf("null exit = %s", nullExit)
	}
}
