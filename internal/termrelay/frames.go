// Package termrelay implements the terminal relay protocol and the client side
// of the relay: one outbound WebSocket from a work machine to the hub, over
// which the machine announces its hosted sessions and serves browser views.
package termrelay

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// Frame types for the machine link (/v1/relay) and the browser link
// (/v1/terminal/...). A frame is one type byte, a 4-byte big-endian stream id,
// then the payload.
const (
	// TypeHello is the first frame from a machine: its protocol version and
	// hosted sessions.
	TypeHello byte = 0x01
	// TypeSessions replaces a machine's session list whenever it changes.
	TypeSessions byte = 0x02
	// TypeOpen asks a machine to open a view on a session. The stream id is
	// chosen by the hub.
	TypeOpen byte = 0x10
	// TypeOpened confirms that a view is attached.
	TypeOpened byte = 0x11
	// TypeOpenFailed reports that a view could not be opened.
	TypeOpenFailed byte = 0x12
	// TypeData carries terminal output (machine to hub) or input (hub to
	// machine).
	TypeData byte = 0x20
	// TypeResize changes a view's size.
	TypeResize byte = 0x21
	// TypeViews reports a session's attached view count.
	TypeViews byte = 0x22
	// TypeExit reports that the harness exited.
	TypeExit byte = 0x23
	// TypeClose ends one stream; the view detaches and the session keeps
	// running.
	TypeClose byte = 0x24
	// TypePing and TypePong are the application-level keepalive.
	TypePing byte = 0x30
	TypePong byte = 0x31
	// TypeError is the browser-side error frame.
	TypeError byte = 0x40
)

// MaxFramePayload is the largest payload a frame may carry. A larger declared
// length is a protocol error.
const MaxFramePayload = 1 << 20

var (
	// ErrFrameTooShort means a frame does not have the 5-byte header.
	ErrFrameTooShort = errors.New("termrelay: frame too short")
	// ErrFrameTooLarge means the payload exceeds MaxFramePayload.
	ErrFrameTooLarge = errors.New("termrelay: frame payload too large")
	// ErrFrameType means the type byte is not one the protocol defines.
	ErrFrameType = errors.New("termrelay: unknown frame type")
)

// Frame is one relay frame.
type Frame struct {
	Type    byte
	Stream  uint32
	Payload []byte
}

// KnownType reports whether t is a frame type this protocol defines.
func KnownType(t byte) bool {
	switch t {
	case TypeHello, TypeSessions, TypeOpen, TypeOpened, TypeOpenFailed,
		TypeData, TypeResize, TypeViews, TypeExit, TypeClose,
		TypePing, TypePong, TypeError:
		return true
	default:
		return false
	}
}

// EncodeFrame encodes f as one binary WebSocket message.
func EncodeFrame(f Frame) ([]byte, error) {
	if !KnownType(f.Type) {
		return nil, fmt.Errorf("%w: 0x%02x", ErrFrameType, f.Type)
	}
	if len(f.Payload) > MaxFramePayload {
		return nil, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, len(f.Payload))
	}
	buf := make([]byte, 5+len(f.Payload))
	buf[0] = f.Type
	binary.BigEndian.PutUint32(buf[1:5], f.Stream)
	copy(buf[5:], f.Payload)
	return buf, nil
}

// DecodeFrame decodes one binary WebSocket message. It rejects a short header,
// an oversized payload and an unknown type. It never panics on malformed input.
func DecodeFrame(data []byte) (Frame, error) {
	if len(data) < 5 {
		return Frame{}, ErrFrameTooShort
	}
	typ := data[0]
	if !KnownType(typ) {
		return Frame{}, fmt.Errorf("%w: 0x%02x", ErrFrameType, typ)
	}
	if len(data)-5 > MaxFramePayload {
		return Frame{}, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, len(data)-5)
	}
	return Frame{
		Type:    typ,
		Stream:  binary.BigEndian.Uint32(data[1:5]),
		Payload: data[5:],
	}, nil
}

// SessionInfo is one hosted session as a machine announces it.
type SessionInfo struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Harness   string    `json:"harness"`
	Cwd       string    `json:"cwd"`
	StartedAt time.Time `json:"started_at"`
	Cols      uint16    `json:"cols"`
	Rows      uint16    `json:"rows"`
}

// Hello is the payload of TypeHello.
type Hello struct {
	Version  int           `json:"version"`
	Sessions []SessionInfo `json:"sessions"`
}

// Sessions is the payload of TypeSessions: the full list.
type Sessions struct {
	Sessions []SessionInfo `json:"sessions"`
}

// Open is the payload of TypeOpen.
type Open struct {
	Session string `json:"session"`
	Cols    uint16 `json:"cols"`
	Rows    uint16 `json:"rows"`
	Term    string `json:"term"`
}

// OpenFailed is the payload of TypeOpenFailed. Error is one of "not_found",
// "denied" or "failed".
type OpenFailed struct {
	Error string `json:"error"`
}

// Resize is the payload of TypeResize.
type Resize struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// Views is the payload of TypeViews.
type Views struct {
	Views int `json:"views"`
}

// Exit is the payload of TypeExit. Code is null when the exit code is unknown.
type Exit struct {
	Code *int `json:"code"`
}

// Error is the payload of TypeError.
type Error struct {
	Error string `json:"error"`
}

// Version is the relay protocol version carried in Hello.
const Version = 1
