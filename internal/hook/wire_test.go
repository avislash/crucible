package hook

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/avislash/crucible/internal/ancestry"
)

func TestEventsSocketPath(t *testing.T) {
	if got := EventsSocketPath("/run/crucible"); got != "/run/crucible/events.sock" {
		t.Errorf("EventsSocketPath = %q", got)
	}
}

func TestHookPayloadRoundTrip(t *testing.T) {
	meta := Payload{
		CrucibleSessionID: "0123456789abcdef",
		Ancestors: []ancestry.Ancestor{
			{PID: 42, Command: "bash"},
			{PID: 7, Command: "claude"},
		},
		Time:      "2026-11-24T14:02:12.345Z",
		Truncated: true,
	}
	raw := []byte(`{"session_id":"00000000-0000-4000-8000-000000000000"}`)

	payload, err := EncodeHookPayload(meta, raw)
	if err != nil {
		t.Fatalf("EncodeHookPayload: %v", err)
	}
	gotMeta, gotRaw, err := DecodeHookPayload(payload)
	if err != nil {
		t.Fatalf("DecodeHookPayload: %v", err)
	}
	if gotMeta.CrucibleSessionID != meta.CrucibleSessionID {
		t.Errorf("session id = %q, want %q", gotMeta.CrucibleSessionID, meta.CrucibleSessionID)
	}
	if len(gotMeta.Ancestors) != len(meta.Ancestors) {
		t.Fatalf("ancestors = %v, want %v", gotMeta.Ancestors, meta.Ancestors)
	}
	for i := range meta.Ancestors {
		if gotMeta.Ancestors[i] != meta.Ancestors[i] {
			t.Errorf("ancestor %d = %+v, want %+v", i, gotMeta.Ancestors[i], meta.Ancestors[i])
		}
	}
	if gotMeta.Time != meta.Time {
		t.Errorf("time = %q, want %q", gotMeta.Time, meta.Time)
	}
	if !gotMeta.Truncated {
		t.Error("truncated flag was lost")
	}
	if !bytes.Equal(gotRaw, raw) {
		t.Errorf("raw = %q, want %q", gotRaw, raw)
	}
}

func TestEncodeHookPayloadRejectsOversizedRaw(t *testing.T) {
	raw := bytes.Repeat([]byte("x"), MaxInput+1)
	if _, err := EncodeHookPayload(Payload{}, raw); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("EncodeHookPayload error = %v, want ErrFrameTooLarge", err)
	}
}

func TestDecodeHookPayloadRejectsMalformedInput(t *testing.T) {
	cases := [][]byte{
		nil,
		{1, 2, 3},
		{0, 1, 0, 1},             // metadata length over the limit
		{0, 0, 0, 100, 'a', 'b'}, // metadata length past the payload
		{0, 0, 0, 1, '{'},        // invalid metadata JSON
	}
	for _, payload := range cases {
		if _, _, err := DecodeHookPayload(payload); err == nil {
			t.Errorf("DecodeHookPayload(%v) accepted malformed input", payload)
		}
	}
}

func TestFrameRoundTrip(t *testing.T) {
	for _, op := range []byte{FrameHook, FrameFollow, FrameEvent, FrameNotice} {
		var buf bytes.Buffer
		payload := []byte("payload")
		if err := WriteFrame(&buf, op, payload); err != nil {
			t.Fatalf("WriteFrame(%d): %v", op, err)
		}
		gotOp, gotPayload, err := ReadFrame(&buf, MaxHookPayload)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if gotOp != op || !bytes.Equal(gotPayload, payload) {
			t.Errorf("frame = (%d, %q), want (%d, %q)", gotOp, gotPayload, op, payload)
		}
	}
}

func TestFrameRejectsOversizedPayload(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte(strings.Repeat("x", 128))
	if err := WriteFrame(&buf, FrameEvent, payload); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	if _, _, err := ReadFrame(&buf, 64); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("ReadFrame error = %v, want ErrFrameTooLarge", err)
	}
}

func TestWriteFrameRejectsOversizedPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, FrameHook, bytes.Repeat([]byte("x"), MaxHookPayload+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("WriteFrame error = %v, want ErrFrameTooLarge", err)
	}
}

func TestLateNoteRoundTrip(t *testing.T) {
	note := LateNote{
		Time:              "2026-11-24T14:02:12.345Z",
		CrucibleSessionID: "0123456789abcdef",
		Stage:             LateStageDial,
	}
	payload, err := EncodeLateNote(note)
	if err != nil {
		t.Fatalf("EncodeLateNote: %v", err)
	}
	if len(payload) > MaxLatePayload {
		t.Fatalf("late note is %d bytes, want at most %d", len(payload), MaxLatePayload)
	}
	got, err := DecodeLateNote(payload)
	if err != nil {
		t.Fatalf("DecodeLateNote: %v", err)
	}
	if got != note {
		t.Errorf("round trip = %+v, want %+v", got, note)
	}
}

func TestEncodeLateNoteRejectsUnknownStage(t *testing.T) {
	if _, err := EncodeLateNote(LateNote{Stage: "other"}); !errors.Is(err, ErrMalformedLateNote) {
		t.Fatalf("EncodeLateNote error = %v, want ErrMalformedLateNote", err)
	}
}

func TestEncodeLateNoteRejectsOversizedPayload(t *testing.T) {
	note := LateNote{
		Time:              "2026-11-24T14:02:12.345Z",
		CrucibleSessionID: strings.Repeat("a", MaxLatePayload),
		Stage:             LateStageStdin,
	}
	if _, err := EncodeLateNote(note); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("EncodeLateNote error = %v, want ErrFrameTooLarge", err)
	}
}

func TestDecodeLateNoteRejectsMalformedInput(t *testing.T) {
	cases := [][]byte{
		nil,
		[]byte("{"),
		[]byte(`{"stage":"other"}`),
		[]byte(`{"stage":1}`),
		bytes.Repeat([]byte("x"), MaxLatePayload+1),
	}
	for _, payload := range cases {
		if _, err := DecodeLateNote(payload); err == nil {
			t.Errorf("DecodeLateNote(%q) accepted malformed input", payload)
		}
	}
}

type zeroWriter struct{}

func (zeroWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

type partialWriter struct {
	limit int
	n     int
}

func (p *partialWriter) Write(b []byte) (int, error) {
	if p.n >= p.limit {
		return 0, errors.New("write failed")
	}
	n := len(b)
	if p.n+n > p.limit {
		n = p.limit - p.n
	}
	p.n += n
	return n, errors.New("write failed")
}

func TestWriteHookFrameStartedReportsBytes(t *testing.T) {
	if written, err := WriteHookFrameStarted(zeroWriter{}, Payload{}, []byte("x")); written || err == nil {
		t.Errorf("zero-byte write: written=%t err=%v, want written false and an error", written, err)
	}

	w := &partialWriter{limit: 2}
	if written, err := WriteHookFrameStarted(w, Payload{}, []byte("x")); !written || err == nil {
		t.Errorf("partial write: written=%t err=%v, want written true and an error", written, err)
	}
}

func TestReadFrameChunkedStarted(t *testing.T) {
	// Zero bytes: a clean EOF, no frame started.
	op, _, _, started, err := ReadFrameChunked(bytes.NewReader(nil), MaxHookPayload, 0, 0, nil)
	if started || op != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("zero bytes: op=%d started=%t err=%v, want no frame and EOF", op, started, err)
	}

	// A partial header still names the operation.
	op, _, _, started, err = ReadFrameChunked(bytes.NewReader([]byte{FrameHook}), MaxHookPayload, 0, 0, nil)
	if !started || op != FrameHook || err == nil {
		t.Errorf("partial header: op=%d started=%t err=%v, want started hook frame and an error", op, started, err)
	}

	// A complete header with a short payload is a cut-off hook frame.
	frame := []byte{FrameHook, 0, 0, 0, 10, 'a', 'b', 'c'}
	op, _, _, started, err = ReadFrameChunked(bytes.NewReader(frame), MaxHookPayload, 0, 0, nil)
	if !started || op != FrameHook || err == nil {
		t.Errorf("partial payload: op=%d started=%t err=%v, want started hook frame and an error", op, started, err)
	}

	// A complete frame is started and succeeds.
	frame = []byte{FrameHook, 0, 0, 0, 3, 'a', 'b', 'c'}
	op, payload, _, started, err := ReadFrameChunked(bytes.NewReader(frame), MaxHookPayload, 0, 0, nil)
	if !started || op != FrameHook || err != nil || string(payload) != "abc" {
		t.Errorf("complete frame: op=%d payload=%q started=%t err=%v, want complete hook frame", op, payload, started, err)
	}
}
