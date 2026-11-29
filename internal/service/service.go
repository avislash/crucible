package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/avislash/crucible/internal/session"
)

// holderReadyTimeout is how long a newly started holder gets to accept a
// connection on its socket. It is a variable so tests can shorten it.
var holderReadyTimeout = 5 * time.Second

const (
	// holderPollInterval is the pause between readiness checks.
	holderPollInterval = 10 * time.Millisecond
	// holderDialTimeout bounds one readiness connection attempt.
	holderDialTimeout = 100 * time.Millisecond
	// holderStderrCap bounds how much of a failed holder's stderr the service
	// keeps for the error response.
	holderStderrCap = 4 << 10
	// holderStderrFlushTimeout bounds how long a start waits for a failed
	// holder's stderr pipe to reach end of file before using what it has.
	holderStderrFlushTimeout = 500 * time.Millisecond
)

// HolderCommand returns the command that runs one session holder. Service
// sends the session spec on the command's stdin and sets Setsid, stdout,
// stderr and the working directory itself.
type HolderCommand func() (*exec.Cmd, error)

// Config configures a Service. Zero values use the defaults.
type Config struct {
	// RuntimeDir is the per-user runtime folder. Empty means
	// session.RuntimeDir().
	RuntimeDir string
	// Log receives one line per service event. Empty means os.Stderr.
	Log io.Writer
	// HolderCommand starts a holder process. Empty means this executable run
	// as "session-host".
	HolderCommand HolderCommand
	// CheckPeer validates the user on the other end of a connection. Empty
	// means session.CheckPeer.
	CheckPeer func(*net.UnixConn) error
}

// Service is the local background service.
type Service struct {
	runtimeDir string
	log        io.Writer

	holderCommand HolderCommand
	checkPeer     func(*net.UnixConn) error

	// startMu serializes starts, including name selection. reserved holds the
	// names of sessions this service started whose holder has not exited yet,
	// so a holder that has not written its metadata cannot cause a duplicate
	// name.
	startMu  sync.Mutex
	reserved map[string]struct{}
}

// New returns a Service with cfg applied.
func New(cfg Config) *Service {
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	if cfg.HolderCommand == nil {
		cfg.HolderCommand = defaultHolderCommand
	}
	if cfg.CheckPeer == nil {
		cfg.CheckPeer = session.CheckPeer
	}
	return &Service{
		runtimeDir:    cfg.RuntimeDir,
		log:           cfg.Log,
		holderCommand: cfg.HolderCommand,
		checkPeer:     cfg.CheckPeer,
		reserved:      make(map[string]struct{}),
	}
}

// Run listens on the service socket and serves start requests until ctx is
// cancelled. Cancelling ctx closes the socket and returns nil; holders are
// never signalled and keep their sessions running.
func (s *Service) Run(ctx context.Context) error {
	runtimeDir := s.runtimeDir
	if runtimeDir == "" {
		var err error
		runtimeDir, err = session.RuntimeDir()
		if err != nil {
			return err
		}
	} else if err := session.EnsureRuntimeDir(runtimeDir); err != nil {
		return err
	}
	s.runtimeDir = runtimeDir

	sockPath := SocketPath(runtimeDir)
	ln, err := session.ListenUnix(sockPath)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()

	s.logf("listening on %s", sockPath)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				s.logf("stopped")
				return nil
			}
			return fmt.Errorf("service: accept: %w", err)
		}
		go s.handleConn(conn)
	}
}

// handleConn serves one connection: one request, one response.
func (s *Service) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}
	if err := s.checkPeer(uc); err != nil {
		s.logf("refused connection: %v", err)
		return
	}

	req, err := readRequest(conn)
	if err != nil {
		_ = writeResponse(conn, Response{Error: err.Error()})
		return
	}
	if err := writeResponse(conn, s.handleStart(req)); err != nil {
		s.logf("write response: %v", err)
	}
}

// handleStart validates a request, picks a name and starts one holder.
func (s *Service) handleStart(req Request) Response {
	if req.Op != "start" {
		return Response{Error: fmt.Sprintf("service: unknown op %q", req.Op)}
	}
	if len(req.Argv) == 0 {
		return Response{Error: "service: argv is empty"}
	}
	if req.Argv[0] == "" {
		return Response{Error: "service: argv[0] is empty"}
	}
	if req.Dir == "" || !filepath.IsAbs(req.Dir) {
		return Response{Error: fmt.Sprintf("service: dir %q is not absolute", req.Dir)}
	}
	var umask *uint32
	if req.Umask != nil {
		if *req.Umask < 0 || *req.Umask > 0o777 {
			return Response{Error: fmt.Sprintf("service: umask %d is out of range (0..0777)", *req.Umask)}
		}
		value := uint32(*req.Umask) // #nosec G115 -- bounded above
		umask = &value
	}

	s.startMu.Lock()
	defer s.startMu.Unlock()

	metas, err := session.List(s.runtimeDir)
	if err != nil {
		return Response{Error: err.Error()}
	}
	used := make(map[string]struct{}, len(metas)+len(s.reserved))
	for _, meta := range metas {
		used[meta.Name] = struct{}{}
	}
	for name := range s.reserved {
		used[name] = struct{}{}
	}

	id, err := session.NewID()
	if err != nil {
		return Response{Error: err.Error()}
	}
	if err := session.CheckSocketPath(session.SocketPath(s.runtimeDir, id)); err != nil {
		return Response{Error: fmt.Sprintf("service: session socket path is unusable: %v", err)}
	}

	base := filepath.Base(req.Argv[0])
	name := nextName(base, used)
	s.reserved[name] = struct{}{}

	// Every start comes from `crucible run`, which attaches immediately after
	// the response. Starting the harness at that first view's hello avoids the
	// readiness race for a harness that exits almost immediately.
	spec := session.Spec{
		ID:            id,
		Name:          name,
		Argv:          append([]string(nil), req.Argv...),
		Dir:           req.Dir,
		Env:           append([]string(nil), req.Env...),
		Size:          session.Size{Cols: req.Cols, Rows: req.Rows},
		StartOnAttach: true,
		Umask:         umask,
		RuntimeDir:    s.runtimeDir,
	}

	pid, err := s.startHolder(spec)
	if err != nil {
		delete(s.reserved, name)
		s.logf("start failed: %s", sanitizeCapped(err.Error(), holderStderrCap))
		return Response{Error: err.Error()}
	}
	// The holder has written its metadata by the time it is ready, so List is
	// now the source of truth for the name. Release the reservation early so
	// the name becomes free as soon as the holder removes its metadata, even
	// while the holder process is still exiting.
	delete(s.reserved, name)

	s.logf("session %s (%s) harness=%s holder_pid=%d",
		session.Sanitize(name), id, session.Sanitize(base), pid)
	return Response{
		ID:     id,
		Name:   name,
		Socket: session.SocketPath(s.runtimeDir, id),
	}
}

// nextName returns base when it is free, otherwise the lowest free
// base-2, base-3, ... name.
func nextName(base string, used map[string]struct{}) string {
	if _, taken := used[base]; !taken {
		return base
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", base, n)
		if _, taken := used[candidate]; !taken {
			return candidate
		}
	}
}

// startHolder starts one holder process and waits until its socket accepts a
// connection. The spec is written on the holder's stdin, never in its argv or
// environment, because argv is visible to other users in ps.
func (s *Service) startHolder(spec session.Spec) (int, error) {
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return 0, fmt.Errorf("service: encode session spec: %w", err)
	}
	if len(specJSON) > maxRequestSize {
		return 0, errors.New("service: session spec is too large")
	}

	cmd, err := s.holderCommand()
	if err != nil {
		return 0, err
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.Dir = "/"

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return 0, fmt.Errorf("service: open %s: %w", os.DevNull, err)
	}
	defer func() { _ = devNull.Close() }()
	cmd.Stdout = devNull

	// Capture the holder's stderr so a start failure can explain itself. The
	// holder only writes a diagnostic when it fails before or instead of
	// hosting.
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return 0, fmt.Errorf("service: holder stderr pipe: %w", err)
	}
	cmd.Stderr = stderrW

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = stderrR.Close()
		_ = stderrW.Close()
		return 0, fmt.Errorf("service: holder stdin: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return 0, fmt.Errorf("service: start holder: %w", err)
	}
	pid := cmd.Process.Pid
	// The holder owns the write end now.
	_ = stderrW.Close()

	// Drain the pipe for the holder's whole life, keeping only the first
	// holderStderrCap bytes. Draining after the holder becomes ready matters:
	// a holder that writes to stderr must never block on a full pipe.
	var stderrMu sync.Mutex
	var stderrBuf bytes.Buffer
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		defer func() { _ = stderrR.Close() }()
		buf := make([]byte, 4096)
		for {
			n, readErr := stderrR.Read(buf)
			if n > 0 {
				stderrMu.Lock()
				if room := holderStderrCap - stderrBuf.Len(); room > 0 {
					if n > room {
						n = room
					}
					stderrBuf.Write(buf[:n])
				}
				stderrMu.Unlock()
			}
			if readErr != nil {
				return
			}
		}
	}()

	// Reap the holder when it exits, and free its name. The wait is not tied
	// to the service's context: holders must outlive the service.
	var ready atomic.Bool
	exited := make(chan struct{})
	go func() {
		err := cmd.Wait()
		close(exited)
		s.startMu.Lock()
		delete(s.reserved, spec.Name)
		s.startMu.Unlock()

		// A normal harness exit (even non-zero) carries no holder diagnostic:
		// the holder exits with the harness's own code. Only a holder that
		// itself failed writes captured stderr, so log that and nothing else.
		if !ready.Load() || err == nil {
			return
		}
		detail := stderrDetail(stderrDone, &stderrMu, &stderrBuf)
		if detail == "" {
			return
		}
		s.logf("session %s (%s) harness=%s holder exited with status %d: %s",
			session.Sanitize(spec.Name), spec.ID,
			session.Sanitize(filepath.Base(spec.Argv[0])),
			exitStatus(err), detail)
	}()

	if _, err := stdin.Write(append(specJSON, '\n')); err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		// A holder that died before reading its spec still explains itself on
		// stderr; include that detail rather than only the broken pipe.
		detail := stderrDetail(stderrDone, &stderrMu, &stderrBuf)
		if detail != "" {
			return 0, fmt.Errorf("service: send session spec: %w: %s", err, detail)
		}
		return 0, fmt.Errorf("service: send session spec: %w", err)
	}
	if err := stdin.Close(); err != nil {
		_ = cmd.Process.Kill()
		return 0, fmt.Errorf("service: close holder stdin: %w", err)
	}

	sockPath := session.SocketPath(s.runtimeDir, spec.ID)
	deadline := time.Now().Add(holderReadyTimeout)
	for {
		if dialHolder(sockPath) == nil {
			ready.Store(true)
			return pid, nil
		}
		select {
		case <-exited:
			detail := stderrDetail(stderrDone, &stderrMu, &stderrBuf)
			msg := "service: session holder exited before its socket was ready"
			if detail != "" {
				msg += ": " + detail
			}
			return 0, errors.New(msg)
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			detail := stderrDetail(stderrDone, &stderrMu, &stderrBuf)
			msg := fmt.Sprintf("service: session holder did not become ready within %s", holderReadyTimeout)
			if detail != "" {
				msg += ": " + detail
			}
			return 0, errors.New(msg)
		}
		time.Sleep(holderPollInterval)
	}
}

// stderrDetail returns the captured holder stderr, sanitized and capped, after
// giving the reader a moment to reach end of file. It never hangs on a holder
// that left the pipe open in a child.
func stderrDetail(done <-chan struct{}, mu *sync.Mutex, buf *bytes.Buffer) string {
	select {
	case <-done:
	case <-time.After(holderStderrFlushTimeout):
	}
	mu.Lock()
	detail := strings.TrimSpace(buf.String())
	mu.Unlock()
	return sanitizeCapped(detail, holderStderrCap)
}

// sanitizeCapped makes s safe for a one-line log message and limits it to max
// bytes without splitting a UTF-8 rune.
func sanitizeCapped(s string, limit int) string {
	s = session.Sanitize(s)
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	return strings.ToValidUTF8(s, "")
}

// exitStatus returns a shell-style exit status for a holder's Wait error.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 1
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		return 1
	}
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ws.ExitStatus()
}

// dialHolder tries one connection to a holder socket. A successful connection
// means the holder is accepting views.
func dialHolder(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), holderDialTimeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// defaultHolderCommand runs this executable as the hidden session-host command.
func defaultHolderCommand() (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("service: find executable: %w", err)
	}
	// #nosec G204 -- the executable is this program, not user input.
	return exec.CommandContext(context.Background(), exe, "session-host"), nil
}

// logf writes one event line. It never receives a session environment or
// command arguments.
func (s *Service) logf(format string, args ...any) {
	if s.log == nil {
		return
	}
	_, _ = fmt.Fprintf(s.log, "service: "+format+"\n", args...)
}
