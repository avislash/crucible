package session

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

// outputFlushSize bounds the output buffered in Attach before it is written to
// the terminal in one call.
const outputFlushSize = 64 << 10

// Attach connects to the holder at sockPath and relays a terminal.
//
// It sends the initial size, then copies in to input frames, values from
// resize to resize frames, and output frames to out. It returns the harness
// exit code when an exit frame arrives. If ctx is cancelled or in reaches end
// of file, it returns (0, ErrDetached) and leaves the harness running.
//
// Attach does not change terminal modes.
func Attach(ctx context.Context, sockPath string, in io.Reader, out io.Writer, size Size, resize <-chan Size) (int, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ErrDetached
		}
		return 0, fmt.Errorf("%w: connect to %s: %w", ErrConnect, sockPath, err)
	}
	defer func() { _ = conn.Close() }()

	var writeMu sync.Mutex
	send := func(typ byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeFrame(conn, typ, payload)
	}

	if err := send(frameHello, encodeSize(size)); err != nil {
		return 0, fmt.Errorf("%w: send hello: %w", ErrBeforeHello, err)
	}

	stop := make(chan struct{})
	var stopOnce sync.Once
	stopAll := func() { stopOnce.Do(func() { close(stop) }) }
	defer stopAll()

	detached := make(chan struct{})
	inputErr := make(chan error, 1)

	go func() {
		buf := make([]byte, outputChunkSize)
		for {
			n, readErr := in.Read(buf)
			if n > 0 {
				if writeErr := send(frameInput, buf[:n]); writeErr != nil {
					// The holder connection is gone. Stop typing, but do not
					// signal detach: the frame reader must still deliver the
					// output and exit frame that are already queued.
					return
				}
			}
			if readErr != nil {
				// Only a terminal read error or EOF detaches the view.
				if !errors.Is(readErr, io.EOF) {
					inputErr <- readErr
				}
				close(detached)
				return
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()

	if resize != nil {
		go func() {
			for {
				select {
				case <-stop:
					return
				case sz, ok := <-resize:
					if !ok {
						return
					}
					if err := send(frameResize, encodeSize(sz)); err != nil {
						return
					}
				}
			}
		}()
	}

	type incoming struct {
		typ     byte
		payload []byte
		err     error
	}
	// A few coalesced frames bound the client's buffering by bytes rather than
	// by frame count: the reader merges consecutive output frames that are
	// already buffered before handing them to the writer.
	frames := make(chan incoming, 4)
	go func() {
		br := bufio.NewReaderSize(conn, outputFlushSize)
		sendIn := func(in incoming) bool {
			select {
			case frames <- in:
				return true
			case <-stop:
				return false
			}
		}

		for {
			typ, payload, readErr := readFrame(br)
			if readErr != nil {
				sendIn(incoming{err: readErr})
				return
			}
			if typ != frameOutput {
				if !sendIn(incoming{typ: typ, payload: payload}) {
					return
				}
				continue
			}

			out := append([]byte(nil), payload...)
			for len(out) < outputFlushSize && br.Buffered() >= 5 {
				header, peekErr := br.Peek(5)
				if peekErr != nil {
					break
				}
				size := int(binary.BigEndian.Uint32(header[1:5])) // #nosec G115 -- frame size
				if br.Buffered() < 5+size {
					// A complete next frame is not buffered yet; do not block.
					break
				}
				typ2, p2, err2 := readFrame(br)
				if err2 != nil {
					if !sendIn(incoming{typ: frameOutput, payload: out}) {
						return
					}
					sendIn(incoming{err: err2})
					return
				}
				if typ2 != frameOutput {
					if !sendIn(incoming{typ: frameOutput, payload: out}) {
						return
					}
					if !sendIn(incoming{typ: typ2, payload: p2}) {
						return
					}
					out = nil
					break
				}
				out = append(out, p2...)
			}
			if out != nil {
				if !sendIn(incoming{typ: frameOutput, payload: out}) {
					return
				}
			}
		}
	}()

	// Buffer output so consecutive frames are written to the terminal in as
	// few calls as possible. Flush whenever no more frames are immediately
	// available, and always before a control frame or a return.
	bw := bufio.NewWriterSize(out, outputFlushSize)
	flush := func() error {
		if err := bw.Flush(); err != nil {
			stopAll()
			return fmt.Errorf("%w: %w", ErrTerminalWrite, err)
		}
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			stopAll()
			_ = conn.Close()
			_ = bw.Flush()
			return 0, ErrDetached
		case <-detached:
			stopAll()
			_ = conn.Close()
			_ = bw.Flush()
			select {
			case readErr := <-inputErr:
				return 0, fmt.Errorf("%w: %w", ErrTerminalInput, readErr)
			default:
				return 0, ErrDetached
			}
		case fr := <-frames:
			if fr.err != nil {
				stopAll()
				_ = bw.Flush()
				return 0, fmt.Errorf("session: read frame: %w", fr.err)
			}
			switch fr.typ {
			case frameOutput:
				if _, err := bw.Write(fr.payload); err != nil {
					stopAll()
					return 0, fmt.Errorf("%w: %w", ErrTerminalWrite, err)
				}
				if len(frames) == 0 {
					if err := flush(); err != nil {
						return 0, err
					}
				}
			case frameExit:
				if err := flush(); err != nil {
					return 0, err
				}
				code, ok := decodeExit(fr.payload)
				if !ok {
					stopAll()
					return 0, errors.New("session: malformed exit frame")
				}
				stopAll()
				return code, nil
			case frameError:
				if err := flush(); err != nil {
					return 0, err
				}
				code, message, ok := decodeError(fr.payload)
				if !ok {
					stopAll()
					return 0, errors.New("session: malformed error frame")
				}
				stopAll()
				return 0, &StartError{Code: code, Message: message}
			default:
				stopAll()
				_ = bw.Flush()
				return 0, fmt.Errorf("%w: %d", errUnknownFrame, fr.typ)
			}
		}
	}
}
