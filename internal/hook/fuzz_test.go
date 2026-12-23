package hook

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// maxFuzzInput caps a fuzz input at a few MiB so a target cannot allocate
// without bound.
const maxFuzzInput = 2 << 20

// FuzzHookWireParsers feeds arbitrary bytes to the events-socket frame reader
// and to the two payload decoders. A frame that declares more bytes than its
// limit is refused before its body is read, a malformed frame is refused
// without a panic, and a decoded frame matches its header.
func FuzzHookWireParsers(f *testing.F) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "hooks", "claude", "pre_tool_use.json"))
	if err != nil {
		f.Fatalf("read hook fixture: %v", err)
	}
	meta := Payload{CrucibleSessionID: "0123456789abcdef", Time: "2026-12-12T00:00:00Z"}
	payload, err := EncodeHookPayload(meta, raw)
	if err != nil {
		f.Fatalf("EncodeHookPayload: %v", err)
	}
	f.Add(payload)
	for _, op := range []byte{FrameHook, FrameFollow} {
		var frame bytes.Buffer
		if err := WriteFrame(&frame, op, payload); err != nil {
			f.Fatalf("WriteFrame(%d): %v", op, err)
		}
		f.Add(frame.Bytes())
	}
	late, err := EncodeLateNote(LateNote{Time: "2026-12-12T00:00:00Z", CrucibleSessionID: "0123456789abcdef", Stage: LateStageDial})
	if err != nil {
		f.Fatalf("EncodeLateNote: %v", err)
	}
	f.Add(late)
	var lateFrame bytes.Buffer
	if err := WriteFrame(&lateFrame, FrameLate, late); err != nil {
		f.Fatalf("WriteFrame(late): %v", err)
	}
	f.Add(lateFrame.Bytes())

	f.Add([]byte{})
	f.Add([]byte{FrameHook, 0, 0, 0})
	f.Add([]byte{FrameHook, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{FrameLate, 0, 0, 2, 1})
	f.Add([]byte{FrameHook, 0, 0, 4, 0, 0, 0, 0, 100})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}

		// ReadFrame and ReadFrameLimited use the flat hook limit.
		op, got, err := ReadFrame(bytes.NewReader(data), MaxHookPayload)
		checkHookFrame(t, data, op, got, err, MaxHookPayload)

		op, got, err = ReadFrameLimited(bytes.NewReader(data), MaxHookPayload, nil)
		checkHookFrame(t, data, op, got, err, MaxHookPayload)

		// The chunked reader grows its buffer as bytes arrive.
		op, got, _, _, err = ReadFrameChunked(bytes.NewReader(data), MaxHookPayload, 0, 0, nil)
		checkHookFrame(t, data, op, got, err, MaxHookPayload)

		// The per-op reader applies a late note's small cap from the header.
		op, got, _, _, err = ReadFrameChunkedByOp(bytes.NewReader(data), func(op byte) uint32 {
			if op == FrameLate {
				return MaxLatePayload
			}
			return MaxHookPayload
		}, 0, 0, nil)
		checkHookFrame(t, data, op, got, err, func() uint32 {
			if len(data) > 0 && data[0] == FrameLate {
				return MaxLatePayload
			}
			return MaxHookPayload
		}())

		// DecodeHookPayload splits a 4-byte metadata length, the metadata JSON
		// and the raw hook JSON.
		meta, raw, err := DecodeHookPayload(data)
		if err == nil {
			if len(data) < 4 {
				t.Fatalf("DecodeHookPayload accepted a payload shorter than its length prefix")
			}
			metaLen := binary.BigEndian.Uint32(data[:4])
			if int(metaLen) > len(data)-4 {
				t.Fatalf("DecodeHookPayload accepted metadata length %d in %d bytes", metaLen, len(data))
			}
			if len(raw) != len(data)-4-int(metaLen) {
				t.Fatalf("raw length = %d, want %d", len(raw), len(data)-4-int(metaLen))
			}
			_ = meta
		}

		// DecodeLateNote refuses an oversized note from its length and rejects
		// an unknown stage.
		note, err := DecodeLateNote(data)
		if len(data) > MaxLatePayload {
			if !errors.Is(err, ErrFrameTooLarge) {
				t.Fatalf("DecodeLateNote(%d bytes) error = %v, want ErrFrameTooLarge", len(data), err)
			}
		}
		if err == nil && !ValidLateStage(note.Stage) {
			t.Fatalf("DecodeLateNote accepted unknown stage %q", note.Stage)
		}
	})
}

// checkHookFrame checks one frame read: a successful read matches the declared
// length and the frame's operation byte, and an oversized declaration is
// refused with ErrFrameTooLarge.
func checkHookFrame(t *testing.T, data []byte, op byte, payload []byte, err error, limit uint32) {
	t.Helper()
	if err != nil {
		if len(data) >= 5 {
			declared := binary.BigEndian.Uint32(data[1:5])
			if declared > limit && !errors.Is(err, ErrFrameTooLarge) {
				t.Fatalf("frame declaring %d bytes (limit %d): error = %v, want ErrFrameTooLarge", declared, limit, err)
			}
		}
		return
	}
	if len(data) < 5 {
		t.Fatalf("frame read succeeded on %d bytes", len(data))
	}
	if op != data[0] {
		t.Fatalf("op = %d, want %d", op, data[0])
	}
	declared := binary.BigEndian.Uint32(data[1:5])
	if declared > limit {
		t.Fatalf("frame declaring %d bytes over limit %d was accepted", declared, limit)
	}
	if uint64(len(payload)) != uint64(declared) {
		t.Fatalf("payload length = %d, want %d", len(payload), declared)
	}
}
