package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"
)

const (
	// MaxRequestSize bounds the JSON payload of one request, excluding the
	// terminating newline.
	MaxRequestSize = 1 << 20
	// maxRequestSize is kept for the package's internal uses.
	maxRequestSize = MaxRequestSize
	// requestTimeout bounds reading one request and writing its response.
	requestTimeout = 10 * time.Second
)

// SocketPath returns the path of the service's Unix socket in runtimeDir.
func SocketPath(runtimeDir string) string {
	return filepath.Join(runtimeDir, "service.sock")
}

// NotifyTokenChanged asks a running local service to reload the machine token
// after a re-pair, so held events are delivered and the terminal relay
// reconnects without a restart. It returns an error when the service is not
// running or refuses the request; callers may ignore it when best effort.
func NotifyTokenChanged(ctx context.Context, runtimeDir string) error {
	return notify(ctx, runtimeDir, "reload-token", "notify token change")
}

// NotifyTerminalChanged asks a running local service to re-read the client-side
// browser terminal access setting and apply it without a restart. It returns an
// error when the service is not running or refuses the request; callers may
// ignore it when best effort.
func NotifyTerminalChanged(ctx context.Context, runtimeDir string) error {
	return notify(ctx, runtimeDir, "reload-terminal", "notify terminal change")
}

// notify sends one no-payload request op to the service socket and returns any
// error response.
func notify(ctx context.Context, runtimeDir, op, action string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", SocketPath(runtimeDir))
	if err != nil {
		return fmt.Errorf("service: %s: %w", action, err)
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(requestTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("service: set deadline: %w", err)
	}
	data, err := json.Marshal(Request{Op: op})
	if err != nil {
		return fmt.Errorf("service: encode request: %w", err)
	}
	data = append(data, '\n')
	if _, err := conn.Write(data); err != nil {
		return fmt.Errorf("service: write request: %w", err)
	}
	var resp Response
	if err := json.NewDecoder(bufferedConn(conn)).Decode(&resp); err != nil {
		return fmt.Errorf("service: decode response: %w", err)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	return nil
}

func bufferedConn(conn net.Conn) io.Reader {
	return bufio.NewReader(conn)
}

// Request is one request on the service socket. Op is "start" (start a holder),
// "reload-token" (the machine token changed; reload without a restart) or
// "reload-terminal" (the browser terminal access setting changed; apply it
// without a restart). Argv, Dir, Env, Size and Umask describe the session to
// start.
type Request struct {
	Op   string   `json:"op"`
	Argv []string `json:"argv"`
	Dir  string   `json:"dir"`
	Env  []string `json:"env"`
	Cols uint16   `json:"cols"`
	Rows uint16   `json:"rows"`
	// Umask is the client's process umask, so the harness can inherit it.
	// Zero is a valid umask. A nil pointer means the field was omitted and the
	// holder keeps its own umask; it is not the same as umask 0.
	Umask *int `json:"umask,omitempty"`
}

// Response is the service's answer to a Request. A successful start carries
// ID, Name and Socket; a failed one carries Error.
type Response struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
	Socket string `json:"socket,omitempty"`
	Error  string `json:"error,omitempty"`
}

var errRequestTooLarge = errors.New("service: request exceeds 1 MiB")

// readRequest reads one newline-terminated JSON request from conn, enforcing
// the size limit.
func readRequest(conn net.Conn) (Request, error) {
	if err := conn.SetReadDeadline(time.Now().Add(requestTimeout)); err != nil {
		return Request{}, fmt.Errorf("service: set read deadline: %w", err)
	}

	reader := bufio.NewReader(io.LimitReader(conn, maxRequestSize+1))
	line, err := reader.ReadBytes('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			if len(line) > maxRequestSize {
				return Request{}, errRequestTooLarge
			}
			return Request{}, errors.New("service: request is not newline-terminated")
		}
		return Request{}, fmt.Errorf("service: read request: %w", err)
	}
	if len(line) > maxRequestSize+1 {
		return Request{}, errRequestTooLarge
	}

	var req Request
	if err := json.Unmarshal(line[:len(line)-1], &req); err != nil {
		return Request{}, fmt.Errorf("service: decode request: %w", err)
	}
	return req, nil
}

// writeResponse writes one newline-terminated JSON response to conn.
func writeResponse(conn net.Conn, resp Response) error {
	if err := conn.SetWriteDeadline(time.Now().Add(requestTimeout)); err != nil {
		return fmt.Errorf("service: set write deadline: %w", err)
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("service: encode response: %w", err)
	}
	data = append(data, '\n')
	for len(data) > 0 {
		n, writeErr := conn.Write(data)
		if writeErr != nil {
			return writeErr
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
