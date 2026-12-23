package cli

import (
	"bufio"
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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
	"github.com/avislash/crucible/internal/outbox"
	"github.com/avislash/crucible/internal/session"
)

const (
	fixtureClaudeSessionID = "00000000-0000-4000-8000-000000000000"
	fixtureDir             = "../../testdata/hooks/claude"
)

func readHookFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join(fixtureDir, name)
	data, err := os.ReadFile(path) // #nosec G304 -- fixed testdata fixture path
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return data
}

// writeTestSessionMeta writes session metadata so the service can find a
// harness PID for the session.
func writeTestSessionMeta(t *testing.T, runtimeDir, id string, harnessPID int) {
	t.Helper()
	sessions := filepath.Join(runtimeDir, "crucible", "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil { // #nosec G301 -- private test runtime folder
		t.Fatalf("create sessions folder: %v", err)
	}
	meta := session.Meta{
		ID:         id,
		Name:       "claude",
		Argv:       []string{"claude"},
		Dir:        "/home/user/project",
		Started:    time.Now(),
		HolderPID:  os.Getpid(),
		HarnessPID: harnessPID,
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal session metadata: %v", err)
	}
	path := filepath.Join(sessions, id+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil { // #nosec G306 -- metadata is private
		t.Fatalf("write session metadata: %v", err)
	}
}

// startFakeProcess starts a non-shell process to stand in for a hosted
// harness's PID in the child-session test.
func startFakeProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "sleep", "60") // #nosec G204 -- fixed test command
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake process: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	return cmd
}

// runHook pipes one fixture into `crucible hook`, directly or through a shell
// (which exercises shell-skipping in the ancestor walk).
func runHook(t *testing.T, runtimeDir, sessionID, fixture string, viaShell bool) {
	t.Helper()
	data := readHookFixture(t, fixture)

	var cmd *exec.Cmd
	if viaShell {
		// #nosec G204 -- the shell runs the test binary built in TestMain.
		cmd = exec.CommandContext(context.Background(), "sh", "-c", `"$0" hook`, testBinary)
	} else {
		cmd = exec.CommandContext(context.Background(), testBinary, "hook") // #nosec G204 -- test binary built in TestMain
	}
	cmd.Env = envWith(map[string]string{
		"XDG_RUNTIME_DIR":     runtimeDir,
		"CRUCIBLE_SESSION_ID": sessionID,
	})
	cmd.Stdin = bytes.NewReader(data)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		t.Fatalf("hook %s (shell %v): %v", fixture, viaShell, err)
	}
	if stdout.Len() != 0 {
		t.Errorf("hook %s wrote stdout: %q", fixture, stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("hook %s wrote stderr: %q", fixture, stderr.String())
	}
}

// syncBuffer is a bytes.Buffer that a test can read while the child process is
// still writing to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// plainWriter is an unsynchronised writer used by the single-writer race test.
// The test polls wrote and reads the buffer only after followEvents has
// returned, so a second goroutine writing to the same writer is a real race
// the detector can see (unlike syncBuffer, whose mutex hides it). The counter
// is atomic but the buffer itself is not protected.
type plainWriter struct {
	buf   bytes.Buffer
	wrote atomic.Int64
}

func newPlainWriter() *plainWriter {
	return &plainWriter{}
}

func (w *plainWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	w.wrote.Add(1)
	return n, err
}

// followClient runs `crucible events --follow` and exposes its stdout lines.
type followClient struct {
	cmd      *exec.Cmd
	lines    chan string
	stderr   *syncBuffer
	waitDone chan struct{}
	waitErr  error
}

func startFollowClient(t *testing.T, runtimeDir string, args ...string) *followClient {
	t.Helper()
	cmdArgs := append([]string{"events", "--follow"}, args...)
	cmd := exec.CommandContext(context.Background(), testBinary, cmdArgs...) // #nosec G204 -- test binary built in TestMain
	cmd.Env = envWith(map[string]string{"XDG_RUNTIME_DIR": runtimeDir})
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("follow stdout pipe: %v", err)
	}
	stderr := &syncBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start follow client: %v", err)
	}

	p := &followClient{
		cmd:      cmd,
		lines:    make(chan string, 256),
		stderr:   stderr,
		waitDone: make(chan struct{}),
	}
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			p.lines <- scanner.Text()
		}
		close(p.lines)
	}()
	go func() {
		p.waitErr = cmd.Wait()
		close(p.waitDone)
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-p.waitDone:
		case <-time.After(5 * time.Second):
		}
	})
	return p
}

func (p *followClient) tryLine(timeout time.Duration) (string, bool) {
	select {
	case line, ok := <-p.lines:
		return line, ok
	case <-time.After(timeout):
		return "", false
	}
}

func (p *followClient) nextLine(t *testing.T, timeout time.Duration) string {
	t.Helper()
	line, ok := p.tryLine(timeout)
	if !ok {
		t.Fatalf("no event line within %v; follow stderr:\n%s", timeout, p.stderr.String())
	}
	return line
}

// assertNoLines drains the client's stdout after it exits and fails if any line
// was printed. It replaces a fixed sleep with the closed-pipe condition.
func (p *followClient) assertNoLines(t *testing.T, timeout time.Duration) {
	t.Helper()
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				return
			}
			t.Errorf("stdout = %q, want empty", line)
		case <-time.After(timeout):
			t.Fatal("follow stdout reader did not finish")
		}
	}
}

// waitForBuffer waits until buf contains sub.
func waitForBuffer(t *testing.T, buf *syncBuffer, sub string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if strings.Contains(buf.String(), sub) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q; got:\n%s", sub, buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForStderr waits until the follow client's stderr contains sub.
func (p *followClient) waitForStderr(t *testing.T, sub string, timeout time.Duration) {
	t.Helper()
	waitForBuffer(t, p.stderr, sub, timeout)
}

// signal sends sig to the follow client.
func (p *followClient) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if p.cmd.Process == nil {
		t.Fatal("follow client has no process")
	}
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signal follow client: %v", err)
	}
}

func decodeEventLine(t *testing.T, line string) event.Event {
	t.Helper()
	var ev event.Event
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		t.Fatalf("decode event %q: %v", line, err)
	}
	return ev
}

// warmUpFollow sends the first fixture until the follow client receives a
// line. A hook sent before the client registers is dropped by the service, so
// retrying is the only way to wait for readiness without a handshake.
func warmUpFollow(t *testing.T, p *followClient, runtimeDir, sessionID, fixture string, viaShell bool) string {
	t.Helper()
	// Retrying the hook is the readiness wait: a hook sent before the follow
	// client registers is dropped, so a fixed sleep is neither needed nor
	// reliable.
	for attempt := 0; attempt < 5; attempt++ {
		runHook(t, runtimeDir, sessionID, fixture, viaShell)
		if line, ok := p.tryLine(2 * time.Second); ok {
			return line
		}
	}
	t.Fatalf("follow client received no events; stderr:\n%s", p.stderr.String())
	return ""
}

var fixtureOrder = []string{
	"session_start.json",
	"user_prompt_submit.json",
	"pre_tool_use.json",
	"post_tool_use.json",
	"post_tool_use_failure.json",
	"subagent_start.json",
	"subagent_stop.json",
	"stop.json",
	"session_end.json",
}

var expectedKinds = []event.Kind{
	event.KindSessionStart,
	event.KindPrompt,
	event.KindToolStart,
	event.KindToolEnd,
	event.KindToolEnd,
	event.KindSubagentStart,
	event.KindSubagentEnd,
	event.KindTurnEnd,
	event.KindSessionEnd,
}

func TestEventsFollowEndToEnd(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	svc := startServiceProcess(t, runtimeDir)
	waitForSocket(t, hook.EventsSocketPath(sessionRuntime), svc.stderr)

	const (
		hostedID = "0123456789abcdef"
		childID  = "fedcba9876543210"
	)
	fake := startFakeProcess(t)
	writeTestSessionMeta(t, runtimeDir, hostedID, os.Getpid())
	writeTestSessionMeta(t, runtimeDir, childID, fake.Process.Pid)

	follow := startFollowClient(t, runtimeDir, "--json")

	events := make([]event.Event, 0, 3*len(fixtureOrder))
	events = append(events, decodeEventLine(t, warmUpFollow(t, follow, runtimeDir, "", fixtureOrder[0], false)))
	for _, fixture := range fixtureOrder[1:] {
		runHook(t, runtimeDir, "", fixture, false)
		events = append(events, decodeEventLine(t, follow.nextLine(t, 5*time.Second)))
	}

	for _, fixture := range fixtureOrder {
		runHook(t, runtimeDir, hostedID, fixture, false)
		events = append(events, decodeEventLine(t, follow.nextLine(t, 5*time.Second)))
	}

	for _, fixture := range fixtureOrder {
		runHook(t, runtimeDir, childID, fixture, true)
		events = append(events, decodeEventLine(t, follow.nextLine(t, 5*time.Second)))
	}

	if len(events) != 3*len(fixtureOrder) {
		t.Fatalf("received %d events, want %d", len(events), 3*len(fixtureOrder))
	}

	ccSession := event.ClaudeSession(fixtureClaudeSessionID)
	hostedSession := event.CrucibleSession(hostedID)
	childParent := event.CrucibleSession(childID)

	groups := []struct {
		name    string
		session string
		parent  *string
	}{
		{name: "standalone", session: ccSession},
		{name: "hosted", session: hostedSession},
		{name: "child", session: ccSession, parent: &childParent},
	}

	for groupIndex, group := range groups {
		for i, kind := range expectedKinds {
			ev := events[groupIndex*len(fixtureOrder)+i]
			label := fmt.Sprintf("%s event %d (%s)", group.name, i, kind)
			if ev.V != event.Version {
				t.Errorf("%s: v = %d, want %d", label, ev.V, event.Version)
			}
			if !strings.HasPrefix(ev.ID, "evt_") {
				t.Errorf("%s: id = %q, want an evt_ ULID", label, ev.ID)
			}
			if ev.TS.IsZero() {
				t.Errorf("%s: ts is zero", label)
			}
			if ev.Machine == "" {
				t.Errorf("%s: machine is empty", label)
			}
			if ev.Kind != kind {
				t.Errorf("%s: kind = %q, want %q", label, ev.Kind, kind)
			}
			if ev.Session != group.session {
				t.Errorf("%s: session = %q, want %q", label, ev.Session, group.session)
			}
			if group.parent == nil {
				if ev.ParentSession != nil {
					t.Errorf("%s: parent_session = %q, want nil", label, *ev.ParentSession)
				}
			} else if ev.ParentSession == nil || *ev.ParentSession != *group.parent {
				t.Errorf("%s: parent_session = %v, want %q", label, ev.ParentSession, *group.parent)
			}
			if ev.Data["claude_session_id"] != fixtureClaudeSessionID {
				t.Errorf("%s: claude_session_id = %v", label, ev.Data["claude_session_id"])
			}
			if ev.Data["cwd"] != "/home/user/project" {
				t.Errorf("%s: cwd = %v", label, ev.Data["cwd"])
			}
			wantTarget := ""
			if kind == event.KindToolStart || kind == event.KindToolEnd {
				wantTarget = "Bash"
			}
			if ev.Target != wantTarget {
				t.Errorf("%s: target = %q, want %q", label, ev.Target, wantTarget)
			}
		}
	}
}

func TestEventsFollowNormalServiceShutdown(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	svc := startServiceProcess(t, runtimeDir)
	waitForSocket(t, hook.EventsSocketPath(sessionRuntime), svc.stderr)

	follow := startFollowClient(t, runtimeDir, "--json")
	warmUpFollow(t, follow, runtimeDir, "", fixtureOrder[0], false)

	if err := svc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	// The follow client now waits for the service instead of exiting.
	follow.waitForStderr(t, "crucible: service stopped; waiting for it…", 5*time.Second)
	follow.signal(t, syscall.SIGINT)
	select {
	case <-follow.waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("follow client did not exit after SIGINT while waiting")
	}
	if follow.waitErr != nil {
		t.Errorf("follow exit = %v, want 0", follow.waitErr)
	}

	select {
	case <-svc.waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("service did not exit")
	}
	if svc.waitErr != nil {
		t.Errorf("service exit = %v, want 0", svc.waitErr)
	}
}

func TestEventsWithoutOutbox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stdout, stderr, code := runCLI(t, t.TempDir(), t.TempDir(), "events")
	if code != 1 {
		t.Fatalf("events exit = %d, want 1; stderr = %q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "no outbox yet") {
		t.Errorf("stderr = %q, want it to say there is no outbox yet", stderr)
	}
}

func TestEventsFollowDoesNotCreateRuntimeFolders(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod runtime dir: %v", err)
	}
	t.Setenv("TMPDIR", runtimeDir)

	follow := startFollowClient(t, runtimeDir)
	follow.waitForStderr(t, "crucible: service not running; waiting for it…", 5*time.Second)

	// Cancellation while waiting exits promptly with 0.
	follow.signal(t, syscall.SIGINT)
	select {
	case <-follow.waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("follow client did not exit after SIGINT while waiting")
	}
	if follow.waitErr != nil {
		t.Errorf("events --follow exit = %v, want 0", follow.waitErr)
	}
	follow.assertNoLines(t, 2*time.Second)

	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("events --follow created %v in the runtime folder %q", names, runtimeDir)
	}
}

func TestEventsFollowRejectsInsecureRuntimeFolder(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod runtime dir: %v", err)
	}
	crucible := filepath.Join(runtimeDir, "crucible")
	if err := os.Mkdir(crucible, 0o777); err != nil { // #nosec G301 -- deliberately insecure for the test
		t.Fatalf("create insecure runtime folder: %v", err)
	}
	if err := os.Chmod(crucible, 0o777); err != nil { // #nosec G302 -- deliberately insecure for the test
		t.Fatalf("chmod: %v", err)
	}

	// No accept goroutine: any connection the client makes stays pending in
	// the listener's queue, so the check after the client exits is exact.
	ln := listenFakeEvents(t, crucible)

	stdout, stderr, code := runCLI(t, runtimeDir, t.TempDir(), "events", "--follow")
	if code != 1 {
		t.Fatalf("events --follow exit = %d, want 1; stderr = %q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "not private: mode 0777") {
		t.Errorf("stderr = %q, want the real folder reason", stderr)
	}
	assertNoPendingConnection(t, ln)
}

func TestEventsFollowRejectsSymlinkedRuntimeFolder(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod runtime dir: %v", err)
	}
	realDir := filepath.Join(runtimeDir, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("create real folder: %v", err)
	}
	if err := os.Symlink(realDir, filepath.Join(runtimeDir, "crucible")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	ln := listenFakeEvents(t, realDir)

	stdout, stderr, code := runCLI(t, runtimeDir, t.TempDir(), "events", "--follow")
	if code != 1 {
		t.Fatalf("events --follow exit = %d, want 1; stderr = %q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "is a symlink") {
		t.Errorf("stderr = %q, want the real symlink reason", stderr)
	}
	assertNoPendingConnection(t, ln)
}

func TestEventsFollowAcceptsPrivateFolderUnderInsecureParent(t *testing.T) {
	base := t.TempDir() // deliberately 0755, like a shared XDG_RUNTIME_DIR
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	runtimeDir, err := hook.RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}
	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		op, _, readErr := hook.ReadFrame(conn, hook.MaxHookPayload)
		if readErr != nil {
			t.Errorf("fake server read follow frame: %v", readErr)
			return
		}
		if op != hook.FrameFollow {
			t.Errorf("fake server op = %d, want follow", op)
			return
		}
		_ = hook.WriteFrame(conn, hook.FrameNotice, []byte("service stopped"))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() { done <- followEvents(ctx, &stdout, &stderr, false, false) }()

	waitForBuffer(t, &stderr, "crucible: service stopped; waiting for it…", 5*time.Second)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("followEvents under a 0755 parent: %v; stderr = %q", err, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("followEvents did not exit after cancellation")
	}
}

func TestEventsFollowRejectsWrongPeer(t *testing.T) {
	runtimeDir := secureRuntimeDir(t)
	received := make(chan []byte, 1)
	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, conn)
		received <- buf.Bytes()
	})

	original := checkFollowPeer
	checkFollowPeer = func(*net.UnixConn) error { return errors.New("peer uid does not match") }
	t.Cleanup(func() { checkFollowPeer = original })

	var stdout, stderr bytes.Buffer
	err := followEvents(context.Background(), &stdout, &stderr, false, false)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 1 {
		t.Fatalf("followEvents error = %v, want exit 1", err)
	}
	if !strings.Contains(stderr.String(), "peer check failed") {
		t.Errorf("stderr = %q, want the peer-check reason", stderr.String())
	}
	select {
	case got := <-received:
		if len(got) != 0 {
			t.Fatalf("follow sent %d bytes after a failed peer check", len(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake server did not observe the follow connection")
	}
}

// TestEventsFollowServiceAppears checks the tail -F path when the service is
// absent at start: one waiting line, then reconnection and live events.
func TestEventsFollowServiceAppears(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	follow := startFollowClient(t, runtimeDir, "--json")
	follow.waitForStderr(t, "crucible: service not running; waiting for it…", 5*time.Second)

	svc := startServiceProcess(t, runtimeDir)
	waitForSocket(t, hook.EventsSocketPath(sessionRuntime), svc.stderr)
	follow.waitForStderr(t, "crucible: reconnected; events from while it was down are not shown", 5*time.Second)

	ev := decodeEventLine(t, warmUpFollow(t, follow, runtimeDir, "", fixtureOrder[0], false))
	if ev.Kind != event.KindSessionStart {
		t.Errorf("kind = %q, want %q", ev.Kind, event.KindSessionStart)
	}

	if err := svc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	follow.signal(t, syscall.SIGINT)
	select {
	case <-follow.waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("follow client did not exit after SIGINT")
	}
	if follow.waitErr != nil {
		t.Errorf("follow exit = %v, want 0", follow.waitErr)
	}
	select {
	case <-svc.waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("service did not exit")
	}
}

func secureRuntimeDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod base: %v", err)
	}
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	runtimeDir, err := hook.RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}
	return runtimeDir
}

// listenFakeEvents listens on the events socket without accepting, so a
// negative connection check can inspect the backlog exactly.
func listenFakeEvents(t *testing.T, runtimeDir string) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", hook.EventsSocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// assertNoPendingConnection checks, without sleeping, that no client is waiting
// in the listener's accept queue.
func assertNoPendingConnection(t *testing.T, ln net.Listener) {
	t.Helper()
	ul, ok := ln.(*net.UnixListener)
	if !ok {
		t.Fatalf("listener is %T, want *net.UnixListener", ln)
	}
	if err := ul.SetDeadline(time.Now()); err != nil {
		t.Fatalf("set listener deadline: %v", err)
	}
	conn, err := ul.Accept()
	if err == nil {
		_ = conn.Close()
		t.Fatal("client connected to a socket it should have refused")
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("Accept error = %v, want a timeout with no pending connection", err)
	}
}

func startFakeEventsServer(t *testing.T, runtimeDir string, handle func(net.Conn)) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", hook.EventsSocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go handle(conn)
		}
	}()
}

// TestEventsFollowServiceStopsAndRestarts checks the tail -F reconnect: events
// before and after the stop are printed, and each notice appears once.
func TestEventsFollowServiceStopsAndRestarts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	svc := startServiceProcess(t, runtimeDir)
	waitForSocket(t, hook.EventsSocketPath(sessionRuntime), svc.stderr)

	follow := startFollowClient(t, runtimeDir, "--json")
	before := decodeEventLine(t, warmUpFollow(t, follow, runtimeDir, "", fixtureOrder[0], false))
	if before.Kind != event.KindSessionStart {
		t.Errorf("before kind = %q, want %q", before.Kind, event.KindSessionStart)
	}

	if err := svc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	select {
	case <-svc.waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("service did not exit")
	}
	follow.waitForStderr(t, "crucible: service stopped; waiting for it…", 5*time.Second)

	svc2 := startServiceProcess(t, runtimeDir)
	waitForSocket(t, hook.EventsSocketPath(sessionRuntime), svc2.stderr)
	follow.waitForStderr(t, "crucible: reconnected; events from while it was down are not shown", 5*time.Second)

	after := decodeEventLine(t, warmUpFollow(t, follow, runtimeDir, "", fixtureOrder[1], false))
	if after.Kind != event.KindPrompt {
		t.Errorf("after kind = %q, want %q", after.Kind, event.KindPrompt)
	}

	const stopped = "crucible: service stopped; waiting for it…"
	const reconnected = "crucible: reconnected; events from while it was down are not shown"
	if got := strings.Count(follow.stderr.String(), stopped); got != 1 {
		t.Errorf("service-stopped line appears %d times, want 1; stderr:\n%s", got, follow.stderr.String())
	}
	if got := strings.Count(follow.stderr.String(), reconnected); got != 1 {
		t.Errorf("reconnected line appears %d times, want 1; stderr:\n%s", got, follow.stderr.String())
	}

	if err := svc2.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	follow.signal(t, syscall.SIGINT)
	select {
	case <-follow.waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("follow client did not exit after SIGINT")
	}
	if follow.waitErr != nil {
		t.Errorf("follow exit = %v, want 0", follow.waitErr)
	}
	select {
	case <-svc2.waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("restarted service did not exit")
	}
}

// TestEventsFollowAcceptThenCloseDoesNotBusyLoop checks the reconnect loop
// against a server that accepts the follow frame and closes at once, like an
// older service that rejects the frame. Over about a second the client must
// make only a few attempts and print the outage line once, not once per try.
func TestEventsFollowAcceptThenCloseDoesNotBusyLoop(t *testing.T) {
	runtimeDir := secureRuntimeDir(t)
	var attempts atomic.Int64
	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		attempts.Add(1)
		defer func() { _ = conn.Close() }()
		// Read the follow frame so tryFollow sees a reachable service, then
		// close the connection without sending anything.
		_, _, _ = hook.ReadFrame(conn, hook.MaxHookPayload)
	})

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() { done <- followEvents(ctx, &stdout, &stderr, false, false) }()

	// Wait for the first failed attempt to be reported instead of sleeping for
	// a fixed second: on a loaded machine the dial and close can take longer.
	waitForBuffer(t, &stderr, "crucible: service stopped; waiting for it…", 5*time.Second)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("followEvents: %v; stderr = %q", err, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("followEvents did not exit after cancellation")
	}

	// A tight loop would already have made hundreds of attempts before the
	// waiting line above was observed; the backoff keeps this small.
	if got := attempts.Load(); got > 6 {
		t.Errorf("connection attempts = %d, want at most 6 (250ms -> 2s backoff)", got)
	}
	const stopped = "crucible: service stopped; waiting for it…"
	if got := strings.Count(stderr.String(), stopped); got != 1 {
		t.Errorf("service-stopped line appears %d times, want 1; stderr:\n%s", got, stderr.String())
	}
	if strings.Contains(stderr.String(), "reconnected") {
		t.Errorf("a connection that never stayed open reported a reconnect; stderr:\n%s", stderr.String())
	}
}

// TestEventsFollowReconnectAfterEventThenClose checks that an event delivered
// by a stream that then closes still lets the client report the reconnect once
// the service is back and the new connection stays open.
func TestEventsFollowReconnectAfterEventThenClose(t *testing.T) {
	runtimeDir := secureRuntimeDir(t)
	var connections atomic.Int64
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })

	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		if _, _, err := hook.ReadFrame(conn, hook.MaxHookPayload); err != nil {
			return
		}
		if connections.Add(1) == 1 {
			writeTestEvent(t, conn, event.Event{
				V:       event.Version,
				TS:      event.NewTimestamp(time.Now()),
				Session: "cc_test",
				Kind:    event.KindPrompt,
				Data:    map[string]any{"prompt": "first"},
			})
			return // the first stream ends after one event
		}
		<-hold // the service is back and stays up
	})

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() { done <- followEvents(ctx, &stdout, &stderr, false, false) }()

	waitForBuffer(t, &stderr, "crucible: service stopped; waiting for it…", 5*time.Second)
	waitForBuffer(t, &stderr, "crucible: reconnected; events from while it was down are not shown", 5*time.Second)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("followEvents: %v; stderr = %q", err, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("followEvents did not exit after cancellation")
	}

	const reconnected = "crucible: reconnected; events from while it was down are not shown"
	if got := strings.Count(stderr.String(), reconnected); got != 1 {
		t.Errorf("reconnected line appears %d times, want 1; stderr:\n%s", got, stderr.String())
	}
}

// writeTestEvent writes one event frame to conn.
func writeTestEvent(t *testing.T, conn net.Conn, ev event.Event) {
	t.Helper()
	data, err := json.Marshal(ev)
	if err != nil {
		t.Errorf("marshal test event: %v", err)
		return
	}
	if err := hook.WriteFrame(conn, hook.FrameEvent, data); err != nil {
		t.Errorf("write test event: %v", err)
	}
}

// TestEventsFollowCancelDuringDialPrintsNoWaiting checks that a cancellation
// while connecting exits quietly instead of announcing an outage.
func TestEventsFollowCancelDuringDialPrintsNoWaiting(t *testing.T) {
	secureRuntimeDir(t) // sets XDG_RUNTIME_DIR and creates the private folder
	entered := make(chan struct{}, 1)
	original := followDial
	followDial = func(ctx context.Context, _ string) (net.Conn, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	t.Cleanup(func() { followDial = original })

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() { done <- followEvents(ctx, &stdout, &stderr, false, false) }()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("follow client never started dialing")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("followEvents: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("followEvents did not exit after cancellation")
	}
	if strings.Contains(stderr.String(), "waiting") {
		t.Errorf("cancelling during a dial printed a waiting line: %q", stderr.String())
	}
}

// TestEventsFollowReconnectAfterDialError checks that a non-"service is down"
// dial error is printed once and that a later successful connection reports the
// reconnect, like any other outage.
func TestEventsFollowReconnectAfterDialError(t *testing.T) {
	runtimeDir := secureRuntimeDir(t)
	originalWindow := followEstablishWindow
	followEstablishWindow = 100 * time.Millisecond
	t.Cleanup(func() { followEstablishWindow = originalWindow })

	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		if _, _, err := hook.ReadFrame(conn, hook.MaxHookPayload); err != nil {
			return
		}
		<-hold
	})

	var dials atomic.Int64
	originalDial := followDial
	followDial = func(ctx context.Context, path string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return nil, syscall.EACCES
		}
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}
	t.Cleanup(func() { followDial = originalDial })

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() { done <- followEvents(ctx, &stdout, &stderr, false, false) }()

	waitForBuffer(t, &stderr, "cannot connect to the events socket", 5*time.Second)
	waitForBuffer(t, &stderr, "crucible: reconnected; events from while it was down are not shown", 5*time.Second)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("followEvents: %v; stderr = %q", err, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("followEvents did not exit after cancellation")
	}

	if got := strings.Count(stderr.String(), "cannot connect to the events socket"); got != 1 {
		t.Errorf("dial-error line appears %d times, want 1; stderr:\n%s", got, stderr.String())
	}
	if got := strings.Count(stderr.String(), "reconnected"); got != 1 {
		t.Errorf("reconnected line appears %d times, want 1; stderr:\n%s", got, stderr.String())
	}
	if stdout.String() != "" {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
}

// blockingWriter blocks every write until release is closed, like a reader that
// stopped consuming stdout.
type blockingWriter struct {
	started chan struct{}
	release chan struct{}
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	select {
	case w.started <- struct{}{}:
	default:
	}
	<-w.release
	return len(p), nil
}

// TestEventsFollowCancelDoesNotWaitForBlockedStdout checks that Ctrl+C exits
// even while an event line is stuck writing to a paused stdout reader.
func TestEventsFollowCancelDoesNotWaitForBlockedStdout(t *testing.T) {
	runtimeDir := secureRuntimeDir(t)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		if _, _, err := hook.ReadFrame(conn, hook.MaxHookPayload); err != nil {
			return
		}
		writeTestEvent(t, conn, event.Event{
			V:       event.Version,
			TS:      event.NewTimestamp(time.Now()),
			Session: "cc_test",
			Kind:    event.KindPrompt,
			Data:    map[string]any{"prompt": "blocked"},
		})
		<-hold
	})

	out := &blockingWriter{started: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(out.release) })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- followEvents(ctx, out, io.Discard, false, false) }()

	select {
	case <-out.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the event write never started")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("followEvents: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("followEvents hung waiting for a blocked stdout write")
	}
}

// TestEventsFollowTextHidesInternal checks that the text view hides
// internal helper events by default and shows them with --all, on the follow
// path as well as the read-the-outbox path.
func TestEventsFollowTextHidesInternal(t *testing.T) {
	cases := []struct {
		name string
		all  bool
		want []string
		drop []string
	}{
		{name: "default", all: false, want: []string{"visible prompt"}, drop: []string{"helper"}},
		{name: "all", all: true, want: []string{"visible prompt", "helper"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runtimeDir := secureRuntimeDir(t)
			startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				if _, _, err := hook.ReadFrame(conn, hook.MaxHookPayload); err != nil {
					return
				}
				writeTestEvent(t, conn, event.Event{
					V:       event.Version,
					TS:      event.NewTimestamp(time.Now()),
					Session: "cc_test",
					Kind:    event.KindPrompt,
					Data:    map[string]any{"prompt": "visible prompt"},
				})
				writeTestEvent(t, conn, event.Event{
					V:       event.Version,
					TS:      event.NewTimestamp(time.Now()),
					Session: "cc_test",
					Kind:    event.KindSubagentEnd,
					Data:    map[string]any{"internal": true, "agent_type": "helper"},
				})
				// A notice other than "service stopped" ends the stream without
				// the client waiting to reconnect.
				_ = hook.WriteFrame(conn, hook.FrameNotice, []byte("test stream done"))
			})

			var stdout, stderr bytes.Buffer
			err := followEvents(context.Background(), &stdout, &stderr, false, tc.all)
			var exitErr *ExitError
			if !errors.As(err, &exitErr) || exitErr.Code != 1 {
				t.Fatalf("followEvents error = %v, want exit 1", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout is missing %q:\n%s", want, stdout.String())
				}
			}
			for _, drop := range tc.drop {
				if strings.Contains(stdout.String(), drop) {
					t.Errorf("stdout contains %q although it should be hidden:\n%s", drop, stdout.String())
				}
			}
		})
	}
}

func TestEventsFollowDroppedNoticeExitsOne(t *testing.T) {
	runtimeDir := secureRuntimeDir(t)
	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		op, _, err := hook.ReadFrame(conn, hook.MaxHookPayload)
		if err != nil {
			t.Errorf("fake server read follow frame: %v", err)
			return
		}
		if op != hook.FrameFollow {
			t.Errorf("fake server op = %d, want follow", op)
			return
		}
		_ = hook.WriteFrame(conn, hook.FrameNotice, []byte("dropped: follower is too slow"))
	})

	var stdout, stderr bytes.Buffer
	err := followEvents(context.Background(), &stdout, &stderr, false, false)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 1 {
		t.Fatalf("followEvents error = %v, want exit 1", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
	if !strings.Contains(stderr.String(), "dropped") {
		t.Errorf("stderr = %q, want the dropped notice", stderr.String())
	}
}

// TestEventsFollowNoticeAfterEstablish checks that a notice arriving after the
// connection was established still ends the stream with exit 1, and that both
// the reconnect line and the notice are printed exactly once. It runs the
// follow loop and the stream goroutine together, so the race detector covers
// the single-writer rule for errOut.
func TestEventsFollowNoticeAfterEstablish(t *testing.T) {
	runtimeDir := secureRuntimeDir(t)
	original := followEstablishWindow
	followEstablishWindow = 100 * time.Millisecond
	t.Cleanup(func() { followEstablishWindow = original })

	var stdout bytes.Buffer
	stderr := newPlainWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- followEvents(ctx, &stdout, stderr, false, false) }()

	// Start with no service so the loop announces the outage and remembers it
	// must report a reconnect when the service appears. Poll the write counter,
	// not the buffer: reading the unsynchronised buffer while the follow loop
	// may still write would itself be a race.
	deadline := time.Now().Add(5 * time.Second)
	for stderr.wrote.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("followEvents did not announce the service outage")
		}
		time.Sleep(5 * time.Millisecond)
	}

	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		if _, _, err := hook.ReadFrame(conn, hook.MaxHookPayload); err != nil {
			return
		}
		// Stay open past the establishment window, then send a notice other
		// than "service stopped".
		time.Sleep(followEstablishWindow + 100*time.Millisecond)
		_ = hook.WriteFrame(conn, hook.FrameNotice, []byte("dropped: follower is too slow"))
	})

	select {
	case err := <-done:
		var exitErr *ExitError
		if !errors.As(err, &exitErr) || exitErr.Code != 1 {
			t.Fatalf("followEvents error = %v, want exit 1", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("followEvents did not exit after the notice")
	}
	if stdout.String() != "" {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
	const outage = "crucible: service not running; waiting for it…"
	if got := strings.Count(stderr.buf.String(), outage); got != 1 {
		t.Errorf("outage line appears %d times, want 1; stderr:\n%s", got, stderr.buf.String())
	}
	const reconnected = "crucible: reconnected; events from while it was down are not shown"
	if got := strings.Count(stderr.buf.String(), reconnected); got != 1 {
		t.Errorf("reconnected line appears %d times, want 1; stderr:\n%s", got, stderr.buf.String())
	}
	const notice = "crucible: dropped: follower is too slow"
	if got := strings.Count(stderr.buf.String(), notice); got != 1 {
		t.Errorf("notice appears %d times, want 1; stderr:\n%s", got, stderr.buf.String())
	}
}

func TestEventsFollowUnexpectedEOFWaits(t *testing.T) {
	runtimeDir := secureRuntimeDir(t)
	startFakeEventsServer(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		op, _, err := hook.ReadFrame(conn, hook.MaxHookPayload)
		if err != nil {
			t.Errorf("fake server read follow frame: %v", err)
			return
		}
		if op != hook.FrameFollow {
			t.Errorf("fake server op = %d, want follow", op)
		}
		// Close without a notice: the stream ended unexpectedly.
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() { done <- followEvents(ctx, &stdout, &stderr, false, false) }()

	waitForBuffer(t, &stderr, "crucible: service stopped; waiting for it…", 5*time.Second)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("followEvents error = %v, want exit 0", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("followEvents did not exit after cancellation")
	}
	if stdout.String() != "" {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
}

// runHookTimed runs `crucible hook` once with the given runtime dir and
// returns its wall time. It checks the fail-open contract: exit 0 and no
// output.
func runHookTimed(t *testing.T, runtimeDir, sessionID, fixture string) time.Duration {
	t.Helper()
	data := readHookFixture(t, fixture)
	cmd := exec.CommandContext(context.Background(), testBinary, "hook") // #nosec G204 -- test binary built in TestMain
	cmd.Env = envWith(map[string]string{
		"XDG_RUNTIME_DIR":     runtimeDir,
		"CRUCIBLE_SESSION_ID": sessionID,
	})
	cmd.Stdin = bytes.NewReader(data)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("hook exit: %v", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("hook wrote stdout: %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("hook wrote stderr: %q", stderr.String())
	}
	return elapsed
}

func medianDuration(durations []time.Duration) time.Duration {
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted[len(sorted)/2]
}

// runHookWithReader runs the built hook with an arbitrary stdin and returns its
// wall time. The hook must exit 0 with no output.
func runHookWithReader(t *testing.T, runtimeDir string, stdin io.Reader) time.Duration {
	t.Helper()
	// A short context bounds a hook whose timeout was accidentally removed, so
	// the test fails quickly instead of hanging until the Go test timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, testBinary, "hook") // #nosec G204 -- test binary built in TestMain
	cmd.Env = envWith(map[string]string{
		"XDG_RUNTIME_DIR":     runtimeDir,
		"CRUCIBLE_SESSION_ID": "",
	})
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("hook exit: %v", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("hook wrote stdout: %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("hook wrote stderr: %q", stderr.String())
	}
	return elapsed
}

func TestHookHungStdinIsFast(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod runtime dir: %v", err)
	}

	const runs = 5
	durations := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		elapsed := runHookWithReader(t, runtimeDir, r)
		_ = w.Close()
		_ = r.Close()
		durations = append(durations, elapsed)
	}

	median := medianDuration(durations)
	t.Logf("hook with hung stdin: median %v over %d runs", median, runs)
	if median > 50*time.Millisecond {
		t.Errorf("median hook time with hung stdin = %v, want under 50 ms", median)
	}
}

func TestHookNeverAckedIsFast(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod base: %v", err)
	}
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	runtimeDir, err := hook.RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}

	sockPath := hook.EventsSocketPath(runtimeDir)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, _ = io.Copy(io.Discard, c)
			}(conn)
		}
	}()

	fixture := readHookFixture(t, "session_start.json")
	const runs = 5
	durations := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		durations = append(durations, runHookWithReader(t, base, bytes.NewReader(fixture)))
	}

	median := medianDuration(durations)
	t.Logf("hook with a listener that never acks: median %v over %d runs", median, runs)
	if median > 50*time.Millisecond {
		t.Errorf("median hook time without an ack = %v, want under 50 ms", median)
	}
}

type repeatReader struct{ b byte }

func (r repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	return len(p), nil
}

func TestHookOversizedStdinIsFast(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod runtime dir: %v", err)
	}

	// 70 MiB, well over the 16 MiB cap. The hook must read the cap, mark the
	// payload truncated and return without trying to process all of it.
	const inputSize = 70 << 20
	const runs = 5
	durations := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		stdin := io.LimitReader(repeatReader{'x'}, inputSize)
		durations = append(durations, runHookWithReader(t, runtimeDir, stdin))
	}

	median := medianDuration(durations)
	t.Logf("hook with oversized stdin: median %v over %d runs", median, runs)
	if median > 50*time.Millisecond {
		t.Errorf("median hook time with oversized stdin = %v, want under 50 ms", median)
	}
}

func TestHookWithoutServiceIsFastAndSilent(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod runtime dir: %v", err)
	}
	const runs = 20
	durations := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		durations = append(durations, runHookTimed(t, runtimeDir, "", "session_start.json"))
	}

	median := medianDuration(durations)
	t.Logf("hook with no service: median %v over %d runs", median, runs)
	if median > 50*time.Millisecond {
		t.Errorf("median hook time with no service = %v, want under 50 ms", median)
	}
	if hook.Deadline > 25*time.Millisecond {
		t.Errorf("hook deadline = %v, want at most 25 ms (50 ms must fail)", hook.Deadline)
	}
	// Process startup on a loaded CI machine can exceed the deadline; allow
	// slack for the slowest single run while still catching a hang.
	for _, elapsed := range durations {
		if elapsed > 150*time.Millisecond {
			t.Errorf("a hook with no service took %v, want under 150 ms", elapsed)
		}
	}
}

func TestHookDoesNotCreateRuntimeFolders(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod runtime dir: %v", err)
	}
	// macOS derives the runtime folder from TMPDIR; Linux from XDG_RUNTIME_DIR
	// (which runHookTimed sets).
	t.Setenv("TMPDIR", runtimeDir)

	runHookTimed(t, runtimeDir, "", "session_start.json")

	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("crucible hook created %v in the runtime folder %q", names, runtimeDir)
	}
}

func TestHookWithServiceIsFast(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	svc := startServiceProcess(t, runtimeDir)
	waitForSocket(t, hook.EventsSocketPath(sessionRuntime), svc.stderr)

	const runs = 30
	durations := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		durations = append(durations, runHookTimed(t, runtimeDir, "", "session_start.json"))
	}

	median := medianDuration(durations)
	t.Logf("hook with the service: median %v over %d runs", median, runs)
	if median > 50*time.Millisecond {
		t.Errorf("median hook time with the service = %v, want under 50 ms", median)
	}
}

// TestServiceStoresEventsAndEventsCommandReadsThem checks the wiring: the
// service writes hook events into the outbox, and `crucible events` reads them
// without the service's socket.
func TestServiceStoresEventsAndEventsCommandReadsThem(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	svc := startServiceProcess(t, runtimeDir)
	waitForSocket(t, hook.EventsSocketPath(sessionRuntime), svc.stderr)
	runHook(t, runtimeDir, "", "session_start.json", false)

	path := filepath.Join(state, "crucible", "outbox.db")
	deadline := time.Now().Add(5 * time.Second)
	for {
		ob, err := outbox.OpenReadOnly(path)
		if err == nil {
			count, countErr := ob.Count()
			_ = ob.Close()
			if countErr == nil && count >= 1 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the service did not store the hook event in %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}

	stdout, stderr, code := runCLI(t, runtimeDir, t.TempDir(), "events", "--json")
	if code != 0 {
		t.Fatalf("events --json exit = %d, want 0; stderr = %q", code, stderr)
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("events --json printed %d lines, want 1: %q", len(lines), stdout)
	}
	var ev event.Event
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if ev.Kind != event.KindSessionStart {
		t.Errorf("kind = %q, want session.start", ev.Kind)
	}
	if ev.Session != event.ClaudeSession(fixtureClaudeSessionID) {
		t.Errorf("session = %q, want %q", ev.Session, event.ClaudeSession(fixtureClaudeSessionID))
	}
}

// TestServiceKeepsHostingWhenOutboxIsUnwritable makes the outbox path
// impossible to create and checks the service still acks hooks and hosts
// sessions, logging the failure once.
func TestServiceKeepsHostingWhenOutboxIsUnwritable(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "state-is-a-file")
	if err := os.WriteFile(stateFile, []byte("not a folder"), 0o600); err != nil { // #nosec G306 -- private test fixture
		t.Fatalf("write state file: %v", err)
	}
	t.Setenv("XDG_STATE_HOME", stateFile)

	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	svc := startServiceProcess(t, runtimeDir)
	waitForSocket(t, hook.EventsSocketPath(sessionRuntime), svc.stderr)

	// The hook is acknowledged even though its event is discarded.
	runHook(t, runtimeDir, "", "session_start.json", false)

	// A session is still hosted and runs.
	p := startPTY(t, runtimeDir, t.TempDir(), "run", "sh", "-c", "printf hosted-ok")
	p.waitFor(t, "hosted-ok", 10*time.Second)
	if code := p.wait(t, 10*time.Second); code != 0 {
		t.Errorf("hosted command exit = %d, want 0", code)
	}

	if err := svc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	select {
	case <-svc.waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("service did not exit")
	}
	if svc.waitErr != nil {
		t.Errorf("service exit = %v, want 0", svc.waitErr)
	}
	if got := strings.Count(svc.stderr.String(), "outbox unavailable"); got != 1 {
		t.Errorf("service logged the outbox failure %d times, want 1; stderr:\n%s", got, svc.stderr.String())
	}
}
