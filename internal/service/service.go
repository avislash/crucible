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

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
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
	// ScopeStarter, when non-nil, tries to start each holder in its own
	// transient systemd user scope so `systemctl kill` and OOM kills of the
	// service unit cannot reach hosted sessions. Nil means defaultScopeStarter.
	// Tests inject a fake.
	ScopeStarter ScopeStarter
	// OnTokenChanged is called when a client reports that the machine token
	// was replaced (service socket op "reload-token"), so the forwarder and
	// terminal relay can reload it without a service restart.
	OnTokenChanged func()
	// OnTerminalChanged is called when a client reports that the browser
	// terminal access setting changed (service socket op "reload-terminal"),
	// so the terminal relay can apply it without a service restart.
	OnTerminalChanged func()
	// CheckPeer validates the user on the other end of a connection. Empty
	// means session.CheckPeer.
	CheckPeer func(*net.UnixConn) error
	// Sink stores event batches. Nil discards them until the outbox exists.
	Sink Sink
	// Machine is the event machine name. Empty means the short hostname.
	Machine string
	// RequestByteLimit bounds in-flight request bytes across all connections.
	// Zero means 128 MiB.
	RequestByteLimit int64
	// RequestReadTimeout bounds reading one request frame. Zero means 2s.
	RequestReadTimeout time.Duration
	// FollowerByteLimit bounds one follower's queued event bytes. Zero means
	// 16 MiB.
	FollowerByteLimit int64
	// QueueMaxEvents and QueueMaxBytes bound the pending event queue. Zero
	// means 100,000 events and 256 MiB.
	QueueMaxEvents int
	QueueMaxBytes  int64
}

// Service is the local background service.
type Service struct {
	runtimeDir string
	log        io.Writer

	holderCommand     HolderCommand
	scopeStarter      ScopeStarter
	onTokenChanged    func()
	onTerminalChanged func()
	checkPeer         func(*net.UnixConn) error
	sink              Sink
	machine           string

	scopeFallbackOnce sync.Once

	requestBytes       *byteLimiter
	requestReadTimeout time.Duration
	followerByteLimit  int64
	queueMaxEvents     int
	queueMaxBytes      int64
	hookFrames         chan hookFrame
	eventsWG           sync.WaitGroup
	handlersDone       chan struct{}

	// startMu serializes starts, including name selection. reserved holds the
	// names of sessions this service started whose holder has not exited yet,
	// so a holder that has not written its metadata cannot cause a duplicate
	// name.
	startMu  sync.Mutex
	reserved map[string]struct{}

	// harnessPIDMu guards harnessPIDs, the cache of session ID to harness PID
	// used to attribute hook events.
	harnessPIDMu sync.Mutex
	harnessPIDs  map[string]int
}

// New returns a Service with cfg applied.
func New(cfg Config) *Service {
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	if cfg.HolderCommand == nil {
		cfg.HolderCommand = defaultHolderCommand
	}
	if cfg.ScopeStarter == nil {
		cfg.ScopeStarter = defaultScopeStarter
	}
	if cfg.CheckPeer == nil {
		cfg.CheckPeer = session.CheckPeer
	}
	if cfg.Sink == nil {
		cfg.Sink = discardSink{}
	}
	if cfg.Machine == "" {
		cfg.Machine = event.Machine()
	}
	if cfg.RequestByteLimit <= 0 {
		cfg.RequestByteLimit = defaultRequestByteLimit
	}
	if cfg.RequestReadTimeout <= 0 {
		cfg.RequestReadTimeout = defaultRequestReadTimeout
	}
	if cfg.FollowerByteLimit <= 0 {
		cfg.FollowerByteLimit = defaultFollowerByteLimit
	}
	if cfg.QueueMaxEvents <= 0 {
		cfg.QueueMaxEvents = defaultQueueMaxEvents
	}
	if cfg.QueueMaxBytes <= 0 {
		cfg.QueueMaxBytes = defaultQueueMaxBytes
	}
	return &Service{
		runtimeDir:         cfg.RuntimeDir,
		log:                cfg.Log,
		holderCommand:      cfg.HolderCommand,
		scopeStarter:       cfg.ScopeStarter,
		onTokenChanged:     cfg.OnTokenChanged,
		onTerminalChanged:  cfg.OnTerminalChanged,
		checkPeer:          cfg.CheckPeer,
		sink:               cfg.Sink,
		machine:            cfg.Machine,
		requestBytes:       newByteLimiter(cfg.RequestByteLimit),
		requestReadTimeout: cfg.RequestReadTimeout,
		followerByteLimit:  cfg.FollowerByteLimit,
		queueMaxEvents:     cfg.QueueMaxEvents,
		queueMaxBytes:      cfg.QueueMaxBytes,
		hookFrames:         make(chan hookFrame, hookFrameBuffer),
		handlersDone:       make(chan struct{}),
		reserved:           make(map[string]struct{}),
		harnessPIDs:        make(map[string]int),
	}
}

// Run listens on the service socket (start requests) and the events socket
// (hook reports and live followers) until ctx is cancelled. Cancelling ctx
// closes the sockets and returns nil; holders are never signalled and keep
// their sessions running.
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

	eventsPath := hook.EventsSocketPath(runtimeDir)
	eventsLn, err := session.ListenUnix(eventsPath)
	if err != nil {
		return err
	}
	defer func() { _ = eventsLn.Close() }()

	queue := newEventQueue(s.log, s.sink, s.queueMaxEvents, s.queueMaxBytes)
	go queue.run(ctx)              // #nosec G118 -- ctx is the service's lifetime, not a request
	go s.runHookWorker(ctx, queue) // #nosec G118 -- ctx is the service's lifetime, not a request

	s.logf("listening on %s", sockPath)
	s.logf("events on %s", eventsPath)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
		_ = eventsLn.Close()
	}()
	eventsDone := make(chan struct{})
	go func() { // #nosec G118 -- ctx is the service's lifetime, not a request
		s.serveEvents(ctx, eventsLn, queue)
		close(eventsDone)
	}()

	s.acceptLoop(ctx, ln, "", s.handleConn, nil)
	// Wait for the events accept loop to stop adding handlers, then let the
	// followers write their final "service stopped" notices and the hook
	// handlers finish handing off frames. After that the worker drains the
	// already-acked frames and the queue performs its final flush.
	<-eventsDone
	s.eventsWG.Wait()
	close(s.handlersDone)
	<-queue.workerDone
	<-queue.flushDone
	s.logf("stopped")
	return nil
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
	if err := writeResponse(conn, s.handleRequest(req)); err != nil {
		s.logf("write response: %v", err)
	}
}

// handleRequest dispatches one service socket request.
func (s *Service) handleRequest(req Request) Response {
	switch req.Op {
	case "start":
		return s.handleStart(req)
	case "reload-token":
		if s.onTokenChanged != nil {
			s.onTokenChanged()
		}
		return Response{}
	case "reload-terminal":
		if s.onTerminalChanged != nil {
			s.onTerminalChanged()
		}
		return Response{}
	default:
		return Response{Error: fmt.Sprintf("service: unknown op %q", req.Op)}
	}
}

// handleStart validates a request, picks a name and starts one holder.
func (s *Service) handleStart(req Request) Response {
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
//
// On Linux with a systemd user manager the holder starts in its own transient
// scope (crucible-session-<id>.scope) so `systemctl kill crucible.service` and
// an OOM kill of the unit cannot kill hosted sessions. When no scope is
// available or systemd-run fails before a holder is ready, the holder starts
// directly in the service's cgroup as before, and one line is logged saying so.
func (s *Service) startHolder(spec session.Spec) (int, error) {
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return 0, fmt.Errorf("service: encode session spec: %w", err)
	}
	if len(specJSON) > maxRequestSize {
		return 0, errors.New("service: session spec is too large")
	}

	base, err := s.holderCommand()
	if err != nil {
		return 0, err
	}
	configureHolderCmd(base)

	if s.scopeStarter != nil {
		scoped, scopeErr := s.scopeStarter(scopeUnitName(spec.ID), base)
		switch {
		case scopeErr != nil:
			s.logScopeFallback(scopeErr)
		case scoped != nil:
			configureHolderCmd(scoped)
			if scoped.Env == nil {
				scoped.Env = base.Env
			}
			pid, detail, runErr := s.runHolderCmd(spec, specJSON, scoped)
			if runErr == nil {
				return pid, nil
			}
			// A holder that ran and reported its own diagnostic is not a
			// systemd failure; do not start a second holder for it.
			if strings.Contains(detail, "crucible session-host:") {
				return 0, runErr
			}
			s.logScopeFallback(errors.New("systemd-run failed"))
		}
	}

	pid, _, err := s.runHolderCmd(spec, specJSON, base)
	return pid, err
}

// configureHolderCmd applies the wait-independent settings every holder
// command carries, scoped or not.
func configureHolderCmd(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.Dir = "/"
}

// logScopeFallback logs one line per service lifetime when holders fall back
// to sharing the service's cgroup. It never logs holder arguments or a spec.
func (s *Service) logScopeFallback(reason error) {
	if reason == nil {
		reason = errors.New("scope unavailable")
	}
	s.scopeFallbackOnce.Do(func() {
		s.logf("systemd user scope unavailable (%s); sessions share the service's cgroup",
			sanitizeCapped(reason.Error(), 256))
	})
}

// runHolderCmd starts one holder command and waits until its socket accepts a
// connection. detail is the holder's captured stderr, for fallback decisions
// and error messages.
func (s *Service) runHolderCmd(spec session.Spec, specJSON []byte, cmd *exec.Cmd) (int, string, error) {
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return 0, "", fmt.Errorf("service: open %s: %w", os.DevNull, err)
	}
	defer func() { _ = devNull.Close() }()
	cmd.Stdout = devNull

	// Capture the holder's stderr so a start failure can explain itself. The
	// holder only writes a diagnostic when it fails before or instead of
	// hosting.
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return 0, "", fmt.Errorf("service: holder stderr pipe: %w", err)
	}
	cmd.Stderr = stderrW

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = stderrR.Close()
		_ = stderrW.Close()
		return 0, "", fmt.Errorf("service: holder stdin: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return 0, "", fmt.Errorf("service: start holder: %w", err)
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
			return 0, detail, fmt.Errorf("service: send session spec: %w: %s", err, detail)
		}
		return 0, detail, fmt.Errorf("service: send session spec: %w", err)
	}
	if err := stdin.Close(); err != nil {
		_ = cmd.Process.Kill()
		return 0, "", fmt.Errorf("service: close holder stdin: %w", err)
	}

	sockPath := session.SocketPath(s.runtimeDir, spec.ID)
	deadline := time.Now().Add(holderReadyTimeout)
	for {
		if dialHolder(sockPath) == nil {
			ready.Store(true)
			return pid, "", nil
		}
		select {
		case <-exited:
			detail := stderrDetail(stderrDone, &stderrMu, &stderrBuf)
			msg := "service: session holder exited before its socket was ready"
			if detail != "" {
				msg += ": " + detail
			}
			return 0, detail, errors.New(msg)
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			detail := stderrDetail(stderrDone, &stderrMu, &stderrBuf)
			msg := fmt.Sprintf("service: session holder did not become ready within %s", holderReadyTimeout)
			if detail != "" {
				msg += ": " + detail
			}
			return 0, detail, errors.New(msg)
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
