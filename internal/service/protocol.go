package service

import (
	"bufio"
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

// Request is one request on the service socket. Op is "start"; Argv, Dir, Env,
// Size and Umask describe the session to start.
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
