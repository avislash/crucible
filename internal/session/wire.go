package session

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// maxPayload bounds a single frame payload. A larger length is a protocol
// error and the connection is closed.
const maxPayload = 1 << 20

// Frame types. A frame is one type byte, a 4-byte big-endian payload length,
// then the payload.
const (
	// frameHello is the first frame from a view: cols and rows, both u16
	// big-endian.
	frameHello byte = 1
	// frameInput carries raw bytes typed in a view.
	frameInput byte = 2
	// frameResize carries cols and rows, both u16 big-endian.
	frameResize byte = 3
	// frameOutput carries raw bytes produced by the harness.
	frameOutput byte = 4
	// frameExit carries the harness exit code as int32 big-endian.
	frameExit byte = 5
	// frameError reports that the harness could not be started: an int32 exit
	// code followed by a UTF-8 message.
	frameError byte = 6
)

var (
	errPayloadTooLarge = errors.New("session: frame payload too large")
	errUnknownFrame    = errors.New("session: unknown frame type")
)

// writeFrame writes one frame to w.
func writeFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > maxPayload {
		return fmt.Errorf("%w: %d bytes", errPayloadTooLarge, len(payload))
	}
	buf := make([]byte, 5+len(payload))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload))) // #nosec G115 -- bounded by maxPayload above
	copy(buf[5:], payload)
	return writeAll(w, buf)
}

// readFrame reads one frame from r, enforcing the payload limit.
func readFrame(r io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	typ := header[0]
	n := binary.BigEndian.Uint32(header[1:5])
	if n > maxPayload {
		return 0, nil, fmt.Errorf("%w: %d bytes", errPayloadTooLarge, n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return typ, payload, nil
}

// writeAll writes all of p, retrying short writes.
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

func encodeSize(s Size) []byte {
	p := make([]byte, 4)
	binary.BigEndian.PutUint16(p[0:2], s.Cols)
	binary.BigEndian.PutUint16(p[2:4], s.Rows)
	return p
}

func decodeSize(p []byte) (Size, bool) {
	if len(p) != 4 {
		return Size{}, false
	}
	return Size{
		Cols: binary.BigEndian.Uint16(p[0:2]),
		Rows: binary.BigEndian.Uint16(p[2:4]),
	}, true
}

func encodeExit(code int) []byte {
	p := make([]byte, 4)
	binary.BigEndian.PutUint32(p, uint32(code)) // #nosec G115 -- exit codes are small non-negative values
	return p
}

func decodeExit(p []byte) (int, bool) {
	if len(p) != 4 {
		return 0, false
	}
	return int(int32(binary.BigEndian.Uint32(p))), true // #nosec G115 -- exit codes are small
}

// encodeError builds an error frame payload: an int32 exit code followed by a
// UTF-8 message.
func encodeError(code int, message string) []byte {
	p := make([]byte, 4+len(message))
	binary.BigEndian.PutUint32(p[0:4], uint32(code)) // #nosec G115 -- exit codes are small
	copy(p[4:], message)
	return p
}

// decodeError parses an error frame payload.
func decodeError(p []byte) (int, string, bool) {
	if len(p) < 4 {
		return 0, "", false
	}
	return int(int32(binary.BigEndian.Uint32(p[0:4]))), string(p[4:]), true // #nosec G115 -- exit codes are small
}
