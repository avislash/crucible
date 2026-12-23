package service

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/avislash/crucible/internal/hook"
)

// maxFuzzInput caps a fuzz input at a few MiB so a target cannot allocate
// without bound.
const maxFuzzInput = 2 << 20

// FuzzServiceFrameHandling feeds arbitrary bytes through the service side of
// the events socket: the same per-op frame reader handleEventsConn uses, then
// the hook, late-note and follow handlers. An oversized frame is refused from
// its header before its body is read, and no input panics the handlers that do
// not already recover.
func FuzzServiceFrameHandling(f *testing.F) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "hooks", "claude", "pre_tool_use.json"))
	if err != nil {
		f.Fatalf("read hook fixture: %v", err)
	}
	meta := hook.Payload{CrucibleSessionID: "0123456789abcdef"}
	payload, err := hook.EncodeHookPayload(meta, raw)
	if err != nil {
		f.Fatalf("EncodeHookPayload: %v", err)
	}
	var hookFrame bytes.Buffer
	if err := hook.WriteFrame(&hookFrame, hook.FrameHook, payload); err != nil {
		f.Fatalf("WriteFrame(hook): %v", err)
	}
	f.Add(hookFrame.Bytes())
	f.Add(payload)

	late, err := hook.EncodeLateNote(hook.LateNote{
		Time:              "2026-12-12T00:00:00Z",
		CrucibleSessionID: "0123456789abcdef",
		Stage:             hook.LateStageDial,
	})
	if err != nil {
		f.Fatalf("EncodeLateNote: %v", err)
	}
	var lateFrame bytes.Buffer
	if err := hook.WriteFrame(&lateFrame, hook.FrameLate, late); err != nil {
		f.Fatalf("WriteFrame(late): %v", err)
	}
	f.Add(lateFrame.Bytes())

	var followFrame bytes.Buffer
	if err := hook.WriteFrame(&followFrame, hook.FrameFollow, nil); err != nil {
		f.Fatalf("WriteFrame(follow): %v", err)
	}
	f.Add(followFrame.Bytes())

	f.Add([]byte{})
	f.Add([]byte{hook.FrameHook, 0, 0, 0})
	f.Add([]byte{hook.FrameHook, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{hook.FrameLate, 0, 0, 2, 1})
	f.Add([]byte{hook.FrameLate, 0, 0, 0, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}

		op, payload, _, _, err := hook.ReadFrameChunkedByOp(
			bytes.NewReader(data), eventsMaxPayload, requestLimitThreshold, requestChunkSize, nil)
		if err != nil {
			if len(data) >= 5 {
				declared := binary.BigEndian.Uint32(data[1:5])
				if declared > eventsMaxPayload(data[0]) && !errors.Is(err, hook.ErrFrameTooLarge) {
					t.Fatalf("frame declaring %d bytes (limit %d): error = %v, want ErrFrameTooLarge",
						declared, eventsMaxPayload(data[0]), err)
				}
			}
			return
		}

		s := New(Config{Log: io.Discard, Machine: "test-machine"})
		q := newEventQueue(io.Discard, discardSink{}, 0, 0)
		switch op {
		case hook.FrameHook:
			// processHookFrame recovers a panic and records it as a rejection.
			s.processHookFrame(payload, q)
		case hook.FrameLate:
			s.handleLate(payload, q)
		case hook.FrameFollow:
			// A follow frame carries no payload; the connection is what matters.
		default:
			// An unknown op is logged and ignored.
		}

		// The truncated-payload scan reads only top-level fields from the raw
		// hook JSON. Exercise it directly, without the recover in
		// processHookFrame.
		if _, raw, err := hook.DecodeHookPayload(payload); err == nil {
			extractTruncatedFields(raw)
		}
	})
}
