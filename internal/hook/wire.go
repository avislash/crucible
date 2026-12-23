package hook

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/avislash/crucible/internal/ancestry"
)

// Frame operations on the events socket. A frame is one operation byte, a
// 4-byte big-endian payload length, then the payload.
//
//	op 1  hook    client -> service: a hook report (metadata and raw hook JSON)
//	op 2  follow  client -> service: request a live event stream
//	op 3  event   service -> client: one event as JSON
//	op 4  notice  service -> client: the stream is ending, with a reason
//	op 5  late    client -> service: a hook that gave up before sending its frame
//
// The hook sends a frame and waits for one ack byte; a follow client sends its
// frame and then reads event frames until the connection closes. A late note is
// fire-and-forget: it is never acked.
const (
	FrameHook   byte = 1
	FrameFollow byte = 2
	FrameEvent  byte = 3
	FrameNotice byte = 4
	FrameLate   byte = 5
)

// Ack is the byte the service writes after it has processed a hook frame.
const Ack byte = 1

const (
	// MaxInput is the most hook input read from stdin. Anything beyond it is
	// dropped and marked truncated. It is deliberately small: the hook has a
	// 25 ms budget and must not let a huge payload dominate its memory use.
	MaxInput = 16 << 20
	// maxMetaSize bounds the JSON metadata that precedes the raw hook JSON.
	maxMetaSize = 64 << 10
	// MaxHookPayload bounds one hook frame payload: the 4-byte metadata length,
	// the metadata JSON and the raw hook JSON. It is 16 MiB plus a small
	// metadata allowance.
	MaxHookPayload = 4 + MaxInput + maxMetaSize
	// MaxFrameSize is the largest wire frame: the header plus the payload.
	MaxFrameSize = frameHeaderSize + MaxHookPayload
	// frameHeaderSize is the operation byte plus the 4-byte length.
	frameHeaderSize = 5
	// MaxLatePayload bounds a late note: the hook's start time, an optional
	// crucible session ID and the stage it gave up at. Anything larger is
	// refused by the service.
	MaxLatePayload = 512
)

var (
	// ErrFrameTooLarge is returned when a frame payload exceeds the limit.
	ErrFrameTooLarge = errors.New("hook: frame payload too large")
	// ErrMalformedHookPayload is returned when a hook payload's metadata
	// section cannot be read.
	ErrMalformedHookPayload = errors.New("hook: malformed hook payload")
	// ErrMalformedLateNote is returned when a late note is not valid JSON or
	// names an unknown stage.
	ErrMalformedLateNote = errors.New("hook: malformed late note")
)

// Late stages name where a hook gave up before writing any byte of its frame.
const (
	LateStageStdin    = "stdin"
	LateStageAncestry = "ancestry"
	LateStageDial     = "dial"
	LateStageWrite    = "write"
)

// ValidLateStage reports whether stage is one of the known late stages.
func ValidLateStage(stage string) bool {
	switch stage {
	case LateStageStdin, LateStageAncestry, LateStageDial, LateStageWrite:
		return true
	default:
		return false
	}
}

// LateNote is the payload of a FrameLate. It carries only the hook's start time
// in RFC 3339 with nanoseconds, its crucible session ID when it is valid, and
// the stage it gave up at. It never carries hook input.
type LateNote struct {
	Time              string `json:"time,omitempty"`
	CrucibleSessionID string `json:"crucible_session_id,omitempty"`
	Stage             string `json:"stage"`
}

// EncodeLateNote builds one late note payload, rejecting an unknown stage or a
// payload over MaxLatePayload.
func EncodeLateNote(note LateNote) ([]byte, error) {
	if !ValidLateStage(note.Stage) {
		return nil, ErrMalformedLateNote
	}
	payload, err := json.Marshal(note)
	if err != nil {
		return nil, fmt.Errorf("hook: encode late note: %w", err)
	}
	if len(payload) > MaxLatePayload {
		return nil, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, len(payload))
	}
	return payload, nil
}

// DecodeLateNote parses one late note payload. An unknown stage is rejected.
func DecodeLateNote(payload []byte) (LateNote, error) {
	if len(payload) > MaxLatePayload {
		return LateNote{}, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, len(payload))
	}
	var note LateNote
	if err := json.Unmarshal(payload, &note); err != nil {
		return LateNote{}, ErrMalformedLateNote
	}
	if !ValidLateStage(note.Stage) {
		return LateNote{}, ErrMalformedLateNote
	}
	return note, nil
}

// Payload is the metadata the hook sends ahead of the raw hook JSON.
type Payload struct {
	CrucibleSessionID string              `json:"crucible_session_id,omitempty"`
	Ancestors         []ancestry.Ancestor `json:"ancestors,omitempty"`
	Time              string              `json:"time,omitempty"`
	Truncated         bool                `json:"truncated,omitempty"`
}

// EventsSocketPath returns the path of the events socket in runtimeDir.
func EventsSocketPath(runtimeDir string) string {
	return filepath.Join(runtimeDir, "events.sock")
}

// EncodeHookPayload builds one hook frame payload: a 4-byte big-endian
// metadata length, the metadata JSON, then the raw hook JSON.
func EncodeHookPayload(meta Payload, raw []byte) ([]byte, error) {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("hook: encode metadata: %w", err)
	}
	if len(metaJSON) > maxMetaSize {
		return nil, errors.New("hook: hook metadata is too large")
	}
	if len(raw) > MaxInput {
		return nil, ErrFrameTooLarge
	}
	total := 4 + len(metaJSON) + len(raw)
	if total > MaxHookPayload {
		return nil, ErrFrameTooLarge
	}

	payload := make([]byte, total)
	binary.BigEndian.PutUint32(payload[:4], uint32(len(metaJSON))) // #nosec G115 -- bounded by maxMetaSize
	copy(payload[4:], metaJSON)
	copy(payload[4+len(metaJSON):], raw)
	return payload, nil
}

// DecodeHookPayload splits one hook frame payload into its metadata and the
// raw hook JSON.
func DecodeHookPayload(payload []byte) (Payload, []byte, error) {
	if len(payload) < 4 {
		return Payload{}, nil, ErrMalformedHookPayload
	}
	metaLen := binary.BigEndian.Uint32(payload[:4])
	if metaLen > maxMetaSize || int(metaLen) > len(payload)-4 {
		return Payload{}, nil, ErrMalformedHookPayload
	}
	metaBytes := payload[4 : 4+int(metaLen)]
	raw := payload[4+int(metaLen):]

	var meta Payload
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return Payload{}, nil, fmt.Errorf("hook: decode metadata: %w", err)
	}
	return meta, raw, nil
}

// WriteHookFrame writes one hook frame to w without copying the raw hook JSON
// into a second buffer. The wire layout is identical to WriteFrame with a
// payload built by EncodeHookPayload.
func WriteHookFrame(w io.Writer, meta Payload, raw []byte) error {
	_, err := WriteHookFrameStarted(w, meta, raw)
	return err
}

// WriteHookFrameStarted writes one hook frame and reports whether any byte of
// it reached w. A caller can use that to tell a frame that was cut off
// mid-write from one that never started.
func WriteHookFrameStarted(w io.Writer, meta Payload, raw []byte) (bool, error) {
	cw := &countingWriter{w: w}
	err := writeHookFrameTo(cw, meta, raw)
	return cw.n > 0, err
}

func writeHookFrameTo(w io.Writer, meta Payload, raw []byte) error {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("hook: encode metadata: %w", err)
	}
	if len(metaJSON) > maxMetaSize {
		return errors.New("hook: hook metadata is too large")
	}
	if len(raw) > MaxInput {
		return ErrFrameTooLarge
	}
	total := 4 + len(metaJSON) + len(raw)
	if total > MaxHookPayload {
		return fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, total)
	}

	header := make([]byte, frameHeaderSize)
	header[0] = FrameHook
	binary.BigEndian.PutUint32(header[1:], uint32(total)) // #nosec G115 -- bounded above
	if err := writeAll(w, header); err != nil {
		return err
	}

	var metaLen [4]byte
	binary.BigEndian.PutUint32(metaLen[:], uint32(len(metaJSON))) // #nosec G115 -- bounded by maxMetaSize
	if err := writeAll(w, metaLen[:]); err != nil {
		return err
	}
	if err := writeAll(w, metaJSON); err != nil {
		return err
	}
	return writeAll(w, raw)
}

// countingWriter records how many bytes reached the wrapped writer, including
// a write that returned both bytes and an error.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// WriteFrame writes one frame to w.
func WriteFrame(w io.Writer, op byte, payload []byte) error {
	if len(payload) > MaxHookPayload {
		return fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, len(payload))
	}
	header := make([]byte, frameHeaderSize)
	header[0] = op
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload))) // #nosec G115 -- bounded above
	if err := writeAll(w, header); err != nil {
		return err
	}
	return writeAll(w, payload)
}

// ReadFrame reads one frame from r, rejecting payloads larger than maxPayload.
func ReadFrame(r io.Reader, maxPayload uint32) (byte, []byte, error) {
	return ReadFrameLimited(r, maxPayload, nil)
}

// ReadFrameChunked reads one frame from r, rejecting payloads larger than
// maxPayload. Frames smaller than limitThreshold are exempt from reserve.
// Otherwise reserve is called with the size of each chunk immediately before
// that chunk is read, and reserved reports how many bytes were reserved. The
// payload is grown as it is read, so a stalled client only holds the bytes it
// actually sent. The caller must release reserved bytes after processing, or
// on error.
//
// started reports whether any byte of the frame was read. It is true for a
// partial header (at least one byte), a complete header with a partial
// payload, and a complete frame; false only for a clean EOF before the first
// byte. A caller can use it to record a cut-off frame without treating a
// connection that sent nothing as a loss.
func ReadFrameChunked(r io.Reader, maxPayload uint32, limitThreshold int64, chunkSize int, reserve func(int64) error) (op byte, payload []byte, reserved int64, started bool, err error) {
	return readFrameChunked(r, func(byte) uint32 { return maxPayload }, limitThreshold, chunkSize, reserve)
}

// ReadFrameChunkedByOp is like ReadFrameChunked, but chooses the payload limit
// from the frame's operation byte once the header has been read. A frame type
// with a small limit (a late note) is therefore refused before its body is
// read, rather than after it has been buffered.
func ReadFrameChunkedByOp(r io.Reader, maxPayload func(op byte) uint32, limitThreshold int64, chunkSize int, reserve func(int64) error) (op byte, payload []byte, reserved int64, started bool, err error) {
	return readFrameChunked(r, maxPayload, limitThreshold, chunkSize, reserve)
}

func readFrameChunked(r io.Reader, maxPayload func(op byte) uint32, limitThreshold int64, chunkSize int, reserve func(int64) error) (op byte, payload []byte, reserved int64, started bool, err error) {
	if chunkSize <= 0 {
		chunkSize = 64 << 10
	}
	var header [frameHeaderSize]byte
	n, err := io.ReadFull(r, header[:])
	if err != nil {
		if n > 0 {
			// A partial header still names the operation in its first byte.
			return header[0], nil, 0, true, err
		}
		return 0, nil, 0, false, err
	}
	op = header[0]
	size := binary.BigEndian.Uint32(header[1:])
	if limit := maxPayload(op); size > limit {
		return op, nil, 0, true, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, size)
	}
	if int64(size) < limitThreshold {
		reserve = nil
	}
	if size == 0 {
		return op, nil, 0, true, nil
	}

	buf := bytes.NewBuffer(make([]byte, 0, min(int(size), chunkSize)))
	for remaining := int(size); remaining > 0; {
		n := remaining
		if n > chunkSize {
			n = chunkSize
		}
		if reserve != nil {
			if err := reserve(int64(n)); err != nil {
				return op, nil, reserved, true, err
			}
			reserved += int64(n)
		}
		if _, err := io.CopyN(buf, r, int64(n)); err != nil {
			return op, nil, reserved, true, err
		}
		remaining -= n
	}
	return op, buf.Bytes(), reserved, true, nil
}

// ReadFrameLimited reads one frame from r, rejecting payloads larger than
// maxPayload. beforePayload is called with the payload size after the header is
// read and before the payload is allocated or read; returning an error from it
// aborts the read, so the caller can refuse an oversized in-flight request
// without reading its body.
func ReadFrameLimited(r io.Reader, maxPayload uint32, beforePayload func(size uint32) error) (byte, []byte, error) {
	var header [frameHeaderSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	op := header[0]
	size := binary.BigEndian.Uint32(header[1:])
	if size > maxPayload {
		return 0, nil, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, size)
	}
	if beforePayload != nil {
		if err := beforePayload(size); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return op, payload, nil
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}
