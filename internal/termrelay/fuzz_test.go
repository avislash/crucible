package termrelay

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// maxFuzzInput caps a fuzz input at a few MiB so a target cannot allocate
// without bound. DecodeFrame itself refuses a payload over MaxFramePayload;
// this only bounds the raw message the fuzzer hands us.
const maxFuzzInput = 2 << 20

// FuzzFrameDecode feeds arbitrary bytes to DecodeFrame and checks the
// documented invariants: a malformed frame is refused with one of the protocol
// errors and never panics, and a valid frame decodes to the type, stream id and
// payload it encoded, surviving an encode/decode round trip.
func FuzzFrameDecode(f *testing.F) {
	seeds := []Frame{
		{Type: TypeHello, Stream: 1, Payload: []byte(`{"version":1,"sessions":[]}`)},
		{Type: TypeSessions, Stream: 2, Payload: []byte(`{"sessions":[]}`)},
		{Type: TypeOpen, Stream: 3, Payload: []byte(`{"session":"0123456789abcdef","cols":80,"rows":24,"term":"xterm-256color"}`)},
		{Type: TypeOpened, Stream: 4, Payload: nil},
		{Type: TypeOpenFailed, Stream: 5, Payload: []byte(`{"error":"not_found"}`)},
		{Type: TypeData, Stream: 6, Payload: []byte("hello\x1b[31mworld")},
		{Type: TypeResize, Stream: 7, Payload: []byte(`{"cols":120,"rows":40}`)},
		{Type: TypeViews, Stream: 8, Payload: []byte(`{"views":2}`)},
		{Type: TypeExit, Stream: 9, Payload: []byte(`{"code":0}`)},
		{Type: TypeClose, Stream: 10, Payload: nil},
		{Type: TypePing, Stream: 11, Payload: nil},
		{Type: TypePong, Stream: 12, Payload: nil},
		{Type: TypeError, Stream: 13, Payload: []byte(`{"error":"too_slow"}`)},
	}
	for _, fr := range seeds {
		encoded, err := EncodeFrame(fr)
		if err != nil {
			f.Fatalf("encode seed 0x%02x: %v", fr.Type, err)
		}
		f.Add(encoded)
	}
	f.Add([]byte{})
	f.Add([]byte{TypeData, 0, 0, 0})
	f.Add([]byte{0x7f, 0, 0, 0, 0})
	f.Add([]byte{TypeData, 0, 0, 0, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}

		fr, err := DecodeFrame(data)
		if err != nil {
			switch {
			case errors.Is(err, ErrFrameTooShort),
				errors.Is(err, ErrFrameTooLarge),
				errors.Is(err, ErrFrameType):
			default:
				t.Fatalf("DecodeFrame(%d bytes) returned an undocumented error: %v", len(data), err)
			}
			if len(data) >= 5 && len(data)-5 > MaxFramePayload && !errors.Is(err, ErrFrameTooLarge) {
				t.Fatalf("frame with %d payload bytes: error = %v, want ErrFrameTooLarge", len(data)-5, err)
			}
			return
		}

		if !KnownType(fr.Type) {
			t.Fatalf("DecodeFrame accepted unknown type 0x%02x", fr.Type)
		}
		if fr.Type != data[0] {
			t.Fatalf("type = 0x%02x, want 0x%02x", fr.Type, data[0])
		}
		if fr.Stream != binary.BigEndian.Uint32(data[1:5]) {
			t.Fatalf("stream = %d, want %d", fr.Stream, binary.BigEndian.Uint32(data[1:5]))
		}
		if len(fr.Payload) != len(data)-5 {
			t.Fatalf("payload length = %d, want %d", len(fr.Payload), len(data)-5)
		}
		if len(fr.Payload) > MaxFramePayload {
			t.Fatalf("accepted payload over MaxFramePayload: %d bytes", len(fr.Payload))
		}

		encoded, err := EncodeFrame(fr)
		if err != nil {
			t.Fatalf("EncodeFrame(decoded frame): %v", err)
		}
		back, err := DecodeFrame(encoded)
		if err != nil {
			t.Fatalf("DecodeFrame(re-encoded frame): %v", err)
		}
		if back.Type != fr.Type || back.Stream != fr.Stream || !bytes.Equal(back.Payload, fr.Payload) {
			t.Fatalf("round trip mismatch: got %+v, want %+v", back, fr)
		}

		// EncodeFrame must refuse a type the protocol does not define.
		if !KnownType(data[0]) {
			if _, err := EncodeFrame(Frame{Type: data[0]}); !errors.Is(err, ErrFrameType) {
				t.Fatalf("EncodeFrame(0x%02x) error = %v, want ErrFrameType", data[0], err)
			}
		}
	})
}
