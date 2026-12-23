package cli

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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/avislash/crucible/internal/service"
	"github.com/avislash/crucible/internal/session"
)

var testBinary string

// TestMain builds the crucible binary once for the integration tests.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "crucible-bin")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create build folder: %v\n", err)
		os.Exit(1)
	}
	testBinary = filepath.Join(dir, "crucible")

	// Keep every test away from the real ~/.config/crucible. Tests that need
	// their own config home call t.Setenv, which restores this value.
	configHome, err := os.MkdirTemp("", "crucible-config")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create config folder: %v\n", err)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	if err := os.Setenv("XDG_CONFIG_HOME", configHome); err != nil {
		fmt.Fprintf(os.Stderr, "set XDG_CONFIG_HOME: %v\n", err)
		_ = os.RemoveAll(dir)
		_ = os.RemoveAll(configHome)
		os.Exit(1)
	}

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		fmt.Fprintf(os.Stderr, "find module root: %v\n", err)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	// #nosec G204 -- fixed build command for the test binary.
	build := exec.CommandContext(context.Background(), "go", "build", "-o", testBinary, "./cmd/crucible")
	build.Dir = root
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build crucible: %v\n%s", err, out)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}

	code := m.Run()
	_ = os.RemoveAll(dir)
	_ = os.RemoveAll(configHome)
	os.Exit(code)
}

// envWith returns the current environment with the given variables replaced.
func envWith(overrides map[string]string) []string {
	drop := make(map[string]struct{}, len(overrides))
	for key := range overrides {
		drop[key] = struct{}{}
	}

	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, kv := range os.Environ() {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if _, ok := drop[key]; ok {
			continue
		}
		env = append(env, kv)
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}

// runCLI runs the built binary with pipes and returns stdout, stderr and the
// exit code.
func runCLI(t *testing.T, runtimeDir, dir string, args ...string) (string, string, int) {
	t.Helper()

	cmd := exec.CommandContext(context.Background(), testBinary, args...) // #nosec G204 -- test binary built in TestMain
	cmd.Env = envWith(map[string]string{"XDG_RUNTIME_DIR": runtimeDir})
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), exitCode(err)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// ptyProc runs one command on a test pseudo-terminal and collects its output.
type ptyProc struct {
	cmd  *exec.Cmd
	ptmx *os.File

	closeOnce sync.Once
	stopCh    chan struct{}
	readDone  chan struct{}

	mu     sync.Mutex
	buf    bytes.Buffer
	notify chan struct{}

	waitOnce sync.Once
	waitDone chan struct{}
	waitErr  error
}

func startPTY(t *testing.T, runtimeDir, dir string, args ...string) *ptyProc {
	t.Helper()

	cmd := exec.CommandContext(context.Background(), testBinary, args...) // #nosec G204 -- test binary built in TestMain
	cmd.Env = envWith(map[string]string{"XDG_RUNTIME_DIR": runtimeDir})
	cmd.Dir = dir
	return startPTYCommand(t, cmd)
}

// startPTYCommand runs cmd on a test pseudo-terminal and collects its output.
func startPTYCommand(t *testing.T, cmd *exec.Cmd) *ptyProc {
	t.Helper()

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 100, Rows: 30})
	if err != nil {
		t.Fatalf("start %q on a pty: %v", cmd.Args, err)
	}

	// Capture the descriptor synchronously: the reader goroutine must not call
	// Fd() while closeMaster closes the file.
	fd := int(ptmx.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = ptmx.Close()
		t.Fatalf("set pty %q non-blocking: %v", cmd.Args, err)
	}

	p := &ptyProc{
		cmd:      cmd,
		ptmx:     ptmx,
		stopCh:   make(chan struct{}),
		readDone: make(chan struct{}),
		notify:   make(chan struct{}),
		waitDone: make(chan struct{}),
	}
	go p.readLoop(fd)
	go func() {
		p.waitOnce.Do(func() { p.waitErr = p.cmd.Wait() })
		close(p.waitDone)
	}()
	t.Cleanup(p.terminate)
	return p
}

// readLoop polls the master in non-blocking mode. A blocked read would keep
// the master's file description alive, so closing the master would not close
// the PTY or send SIGHUP to the child.
func (p *ptyProc) readLoop(fd int) {
	defer close(p.readDone)

	buf := make([]byte, 4096)
	for {
		select {
		case <-p.stopCh:
			return
		default:
		}

		pollFds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} // #nosec G115 -- fd fits in int32
		ready, err := unix.Poll(pollFds, 20)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return
		}
		if ready == 0 {
			continue
		}

		select {
		case <-p.stopCh:
			return
		default:
		}

		n, err := unix.Read(fd, buf)
		if n > 0 {
			p.mu.Lock()
			_, _ = p.buf.Write(buf[:n])
			close(p.notify)
			p.notify = make(chan struct{})
			p.mu.Unlock()
		}
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
				continue
			}
			return
		}
	}
}

func (p *ptyProc) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.String()
}

// waitFor waits until the output contains sub, failing after the timeout.
func (p *ptyProc) waitFor(t *testing.T, sub string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		p.mu.Lock()
		out := p.buf.String()
		ch := p.notify
		p.mu.Unlock()

		if strings.Contains(out, sub) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q; output so far:\n%s", sub, out)
		}
		select {
		case <-ch:
		case <-time.After(time.Until(deadline)):
		}
	}
}

func (p *ptyProc) write(t *testing.T, s string) {
	t.Helper()
	if _, err := p.ptmx.Write([]byte(s)); err != nil {
		t.Fatalf("write %q to pty: %v", s, err)
	}
}

func (p *ptyProc) closeMaster() {
	p.closeOnce.Do(func() {
		// Stop the poller before closing the descriptor, so its number cannot
		// be reused by a later PTY while this loop is still polling it.
		close(p.stopCh)
		<-p.readDone
		_ = p.ptmx.Close()
	})
}

// wait waits for the process to exit and returns its exit code.
func (p *ptyProc) wait(t *testing.T, timeout time.Duration) int {
	t.Helper()
	select {
	case <-p.waitDone:
		return exitCode(p.waitErr)
	case <-time.After(timeout):
		t.Fatalf("process did not exit within %v; output so far:\n%s", timeout, p.output())
		return -1
	}
}

// terminate closes the terminal and makes sure the process is gone.
func (p *ptyProc) terminate() {
	p.closeMaster()
	select {
	case <-p.waitDone:
		return
	case <-time.After(5 * time.Second):
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.waitDone:
	case <-time.After(5 * time.Second):
	}
}

// serviceProc runs "crucible service run" as a subprocess.
type serviceProc struct {
	cmd      *exec.Cmd
	stderr   *bytes.Buffer
	waitOnce sync.Once
	waitDone chan struct{}
	waitErr  error
}

func startServiceProcess(t *testing.T, runtimeDir string) *serviceProc {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), testBinary, "service", "run") // #nosec G204 -- test binary built in TestMain
	return startServiceCommand(t, runtimeDir, cmd)
}

// startServiceCommand runs cmd as the service on runtimeDir.
func startServiceCommand(t *testing.T, runtimeDir string, cmd *exec.Cmd) *serviceProc {
	t.Helper()

	cmd.Env = envWith(map[string]string{"XDG_RUNTIME_DIR": runtimeDir})
	stderr := &bytes.Buffer{}
	cmd.Stdout = io.Discard
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start service: %v", err)
	}

	s := &serviceProc{cmd: cmd, stderr: stderr, waitDone: make(chan struct{})}
	go func() {
		s.waitOnce.Do(func() { s.waitErr = s.cmd.Wait() })
		close(s.waitDone)
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-s.waitDone:
		case <-time.After(5 * time.Second):
		}
	})

	waitForSocket(t, service.SocketPath(filepath.Join(runtimeDir, "crucible")), stderr)
	return s
}

func waitForSocket(t *testing.T, path string, stderr *bytes.Buffer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		var d net.Dialer
		conn, err := d.DialContext(ctx, "unix", path)
		cancel()
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; service stderr:\n%s", path, stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// cleanupRuntimeSessions kills every holder and harness in runtimeDir.
func cleanupRuntimeSessions(runtimeDir string) {
	metas, err := session.List(runtimeDir)
	if err != nil {
		return
	}
	for _, meta := range metas {
		// A StartOnAttach session may have no harness yet; killing the process
		// group of PID 0 would signal our own process group.
		if meta.HarnessPID > 0 {
			_ = syscall.Kill(-meta.HarnessPID, syscall.SIGKILL)
		}
		_ = syscall.Kill(meta.HolderPID, syscall.SIGKILL)
	}
}

// waitForSessionMetas waits until runtimeDir holds want sessions.
func waitForSessionMetas(t *testing.T, runtimeDir string, want int) []session.Meta {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		metas, err := session.List(runtimeDir)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(metas) == want {
			return metas
		}
		if time.Now().After(deadline) {
			t.Fatalf("List returned %d sessions, want %d", len(metas), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunPassThroughIsByteForByte(t *testing.T) {
	script := `printf "a\000b\n"; printf err >&2; exit 7`

	direct := exec.CommandContext(context.Background(), "sh", "-c", script) // #nosec G204 -- fixed command and script
	var directOut, directErr bytes.Buffer
	direct.Stdout = &directOut
	direct.Stderr = &directErr
	directCode := exitCode(direct.Run())

	via := exec.CommandContext(context.Background(), testBinary, "run", "sh", "-c", script) // #nosec G204 -- test binary built in TestMain
	var viaOut, viaErr bytes.Buffer
	via.Stdout = &viaOut
	via.Stderr = &viaErr
	viaCode := exitCode(via.Run())

	if directCode != 7 {
		t.Fatalf("sh exited %d, want 7", directCode)
	}
	if viaCode != directCode {
		t.Errorf("crucible run exited %d, want sh's %d", viaCode, directCode)
	}
	if !bytes.Equal(viaOut.Bytes(), directOut.Bytes()) {
		t.Errorf("stdout = %q, want %q", viaOut.Bytes(), directOut.Bytes())
	}
	if !bytes.Equal(viaErr.Bytes(), directErr.Bytes()) {
		t.Errorf("stderr = %q, want %q", viaErr.Bytes(), directErr.Bytes())
	}
	if want := []byte("a\x00b\n"); !bytes.Equal(viaOut.Bytes(), want) {
		t.Errorf("stdout = %q, want %q", viaOut.Bytes(), want)
	}
}

func TestRunMissingHarness(t *testing.T) {
	const harness = "crucible-no-such-harness-xyz"

	cmd := exec.CommandContext(context.Background(), testBinary, "run", harness) // #nosec G204 -- test binary built in TestMain
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	code := exitCode(cmd.Run())

	if code != 127 {
		t.Errorf("exit code = %d, want 127", code)
	}
	want := "crucible: " + harness + ": command not found\n"
	if stderr.String() != want {
		t.Errorf("stderr = %q, want %q", stderr.String(), want)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
}

// TestRunNonExecutableHarness checks that an existing but non-executable file
// is reported as permission denied with exit code 126, like a shell.
func TestRunNonExecutableHarness(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "noexec")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o644); err != nil { // #nosec G306 -- deliberately not executable
		t.Fatalf("write fixture: %v", err)
	}

	p := startPTY(t, t.TempDir(), dir, "run", path)
	p.waitFor(t, "crucible: "+path+": permission denied", 15*time.Second)
	if code := p.wait(t, 15*time.Second); code != 126 {
		t.Fatalf("exit = %d, want 126; output:\n%s", code, p.output())
	}
}

func TestRunWithoutHarnessIsUsageError(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), testBinary, "run") // #nosec G204 -- test binary built in TestMain
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	code := exitCode(cmd.Run())

	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.HasPrefix(stderr.String(), "crucible: ") {
		t.Errorf("stderr = %q, want it to start with %q", stderr.String(), "crucible: ")
	}
}

func TestLsWithNoSessions(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })

	stdout, stderr, code := runCLI(t, runtimeDir, t.TempDir(), "ls")
	if code != 0 {
		t.Fatalf("ls exit %d, stderr %q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("ls stdout = %q, want empty", stdout)
	}

	stdout, stderr, code = runCLI(t, runtimeDir, t.TempDir(), "ls", "--json")
	if code != 0 {
		t.Fatalf("ls --json exit %d, stderr %q", code, stderr)
	}
	if stdout != "[]\n" {
		t.Errorf("ls --json stdout = %q, want %q", stdout, "[]\n")
	}
}

// startFakeService listens on the runtime folder's service socket and counts
// connections. onConn handles each accepted connection; nil closes it.
func startFakeService(t *testing.T, runtimeDir string, onConn func(net.Conn)) *int32 {
	t.Helper()

	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	if err := os.MkdirAll(sessionRuntime, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}
	if err := os.Chmod(sessionRuntime, 0o700); err != nil { // #nosec G302 -- runtime folder must be private
		t.Fatalf("chmod runtime folder: %v", err)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", service.SocketPath(sessionRuntime))
	if err != nil {
		t.Fatalf("listen on fake service socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var calls int32
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			atomic.AddInt32(&calls, 1)
			if onConn != nil {
				onConn(conn)
				continue
			}
			_ = conn.Close()
		}
	}()
	return &calls
}

func TestRunResolvesHarnessBeforeContactingService(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })

	calls := startFakeService(t, runtimeDir, nil)

	p := startPTY(t, runtimeDir, t.TempDir(), "run", "crucible-no-such-harness-xyz")
	p.waitFor(t, "crucible: crucible-no-such-harness-xyz: command not found", 15*time.Second)
	if code := p.wait(t, 15*time.Second); code != 127 {
		t.Fatalf("exit = %d, want 127; output:\n%s", code, p.output())
	}
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Errorf("service was contacted %d times, want 0", got)
	}
}

// TestRunFallsBackWhenServiceFailsBeforeHello checks that a service error
// before the view's hello falls back to running the harness directly, since no
// holder can have started the harness yet.
func TestRunFallsBackWhenServiceFailsBeforeHello(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })

	calls := startFakeService(t, runtimeDir, func(conn net.Conn) {
		// Accept, then close without answering.
		_ = conn.Close()
	})

	p := startPTY(t, runtimeDir, t.TempDir(), "run", "sh")
	p.waitFor(t, "starting sh without hosting", 15*time.Second)
	p.write(t, "echo fallback-$((40+2))\n")
	p.waitFor(t, "fallback-42", 15*time.Second)
	p.write(t, "exit 3\n")
	if code := p.wait(t, 15*time.Second); code != 3 {
		t.Fatalf("exit = %d, want 3; output:\n%s", code, p.output())
	}
	if got := atomic.LoadInt32(calls); got == 0 {
		t.Error("service was not contacted")
	}
}

// TestRunFallsBackOnDialFailure checks that a successful start response whose
// session socket cannot be dialled falls back to the harness directly; the
// holder has not received a hello, so no harness exists.
func TestRunFallsBackOnDialFailure(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })

	missingSocket := filepath.Join(runtimeDir, "missing.sock")
	startFakeService(t, runtimeDir, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		buf := make([]byte, 4096)
		_, _ = conn.Read(buf)
		resp := service.Response{
			ID:     "0123456789abcdef",
			Name:   "sh",
			Socket: missingSocket,
		}
		data, _ := json.Marshal(resp)
		_, _ = conn.Write(append(data, '\n'))
	})

	p := startPTY(t, runtimeDir, t.TempDir(), "run", "sh")
	p.waitFor(t, "starting sh without hosting", 15*time.Second)
	p.write(t, "echo dialed-$((40+2))\n")
	p.waitFor(t, "dialed-42", 15*time.Second)
	p.write(t, "exit 4\n")
	if code := p.wait(t, 15*time.Second); code != 4 {
		t.Fatalf("exit = %d, want 4; output:\n%s", code, p.output())
	}
}

// TestRunNonUTF8EnvironmentFallsBack checks that a value JSON would corrupt
// takes the pass-through path with a notice.
func TestRunNonUTF8EnvironmentFallsBack(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })

	calls := startFakeService(t, runtimeDir, nil)

	cmd := exec.CommandContext(context.Background(), testBinary, "run", "sh") // #nosec G204 -- test binary built in TestMain
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+runtimeDir, "CRUCIBLE_BAD=\xff")
	cmd.Dir = t.TempDir()
	p := startPTYCommand(t, cmd)
	p.waitFor(t, "the environment is not valid UTF-8; starting sh without hosting", 15*time.Second)
	p.write(t, "echo pass-through-$((40+2))\n")
	p.waitFor(t, "pass-through-42", 15*time.Second)
	p.write(t, "exit 0\n")
	if code := p.wait(t, 15*time.Second); code != 0 {
		t.Fatalf("exit = %d, want 0; output:\n%s", code, p.output())
	}
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Errorf("service was contacted %d times, want 0", got)
	}
}

func TestEndToEndPTY(t *testing.T) {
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
	project := t.TempDir()
	wantLine := "sh · " + filepath.Base(project) + " · "

	// 2. Run sh interactively on a test PTY.
	p := startPTY(t, runtimeDir, project, "run", "sh")
	p.write(t, "echo hello-$((40+2))\n")
	p.waitFor(t, "hello-42", 15*time.Second)

	// 3. Closing the terminal leaves the session running.
	p.closeMaster()
	if code := p.wait(t, 15*time.Second); code != 0 {
		t.Fatalf("crucible run after closing the terminal exited %d, want 0", code)
	}

	stdout, stderr, code := runCLI(t, runtimeDir, project, "ls")
	if code != 0 {
		t.Fatalf("ls exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, wantLine) {
		t.Fatalf("ls output %q does not contain %q", stdout, wantLine)
	}

	stdout, stderr, code = runCLI(t, runtimeDir, project, "ls", "--json")
	if code != 0 {
		t.Fatalf("ls --json exit %d, stderr %q", code, stderr)
	}
	var metas []session.Meta
	if err := json.Unmarshal([]byte(stdout), &metas); err != nil {
		t.Fatalf("decode ls --json %q: %v", stdout, err)
	}
	if len(metas) != 1 || metas[0].Name != "sh" {
		t.Fatalf("ls --json = %+v, want one session named sh", metas)
	}

	// 4. Attach on a new PTY: replay, then exit with the harness code.
	a := startPTY(t, runtimeDir, project, "attach")
	a.waitFor(t, "hello-42", 15*time.Second)
	a.write(t, "exit 5\n")
	if code := a.wait(t, 15*time.Second); code != 5 {
		t.Fatalf("attach exited %d, want 5", code)
	}

	// 5. Kill the service while a session runs: the session survives.
	p2 := startPTY(t, runtimeDir, project, "run", "sh")
	p2.write(t, "echo before-kill\n")
	p2.waitFor(t, "before-kill", 15*time.Second)
	p2.closeMaster()
	if code := p2.wait(t, 15*time.Second); code != 0 {
		t.Fatalf("crucible run after closing the terminal exited %d, want 0", code)
	}

	if err := svc.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill service: %v", err)
	}
	select {
	case <-svc.waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("service did not exit after SIGKILL")
	}

	stdout, stderr, code = runCLI(t, runtimeDir, project, "ls")
	if code != 0 {
		t.Fatalf("ls without a service exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, wantLine) {
		t.Fatalf("ls without a service output %q does not contain %q", stdout, wantLine)
	}

	a2 := startPTY(t, runtimeDir, project, "attach")
	a2.waitFor(t, "before-kill", 15*time.Second)
	a2.write(t, "exit 0\n")
	if code := a2.wait(t, 15*time.Second); code != 0 {
		t.Fatalf("attach without a service exited %d, want 0", code)
	}

	// 6. With no service, run prints one notice and still runs the harness.
	runtime2, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime2 := filepath.Join(runtime2, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime2)
		_ = os.RemoveAll(runtime2)
	})

	p3 := startPTY(t, runtime2, project, "run", "sh")
	p3.waitFor(t, "crucible: service not running; starting sh without hosting", 15*time.Second)
	p3.write(t, "echo still-here\n")
	p3.waitFor(t, "still-here", 15*time.Second)
	p3.write(t, "exit\n")
	if code := p3.wait(t, 15*time.Second); code != 0 {
		t.Fatalf("unhosted sh exited %d, want 0", code)
	}
}

// TestDetachCtrlCloseBracketKeepsSession checks Ctrl+] in the encodings a
// terminal may send: the view exits 0 with a message, the session keeps
// running, and a new attach replays the output produced before the detach.
func TestDetachCtrlCloseBracketKeepsSession(t *testing.T) {
	cases := []struct {
		name  string
		keys  []string
		pause time.Duration
	}{
		{"legacy", []string{"\x1d"}, 0},
		{"kitty", []string{"\x1b[93;5u"}, 0},
		{"kitty split", []string{"\x1b[93;", "5u"}, 10 * time.Millisecond},
		{"modifyOtherKeys", []string{"\x1b[27;5;93~"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runtimeDir, err := os.MkdirTemp("", "cr")
			if err != nil {
				t.Fatalf("MkdirTemp: %v", err)
			}
			sessionRuntime := filepath.Join(runtimeDir, "crucible")
			t.Cleanup(func() {
				cleanupRuntimeSessions(sessionRuntime)
				_ = os.RemoveAll(runtimeDir)
			})

			startServiceProcess(t, runtimeDir)
			project := t.TempDir()

			p := startPTY(t, runtimeDir, project, "run", "sh")
			p.write(t, "echo hi\r")
			p.waitFor(t, "hi", 15*time.Second)
			for i, keys := range tc.keys {
				if i > 0 && tc.pause > 0 {
					time.Sleep(tc.pause)
				}
				p.write(t, keys)
			}
			p.waitFor(t, "crucible: detached from session sh (crucible attach sh)", 15*time.Second)
			if code := p.wait(t, 15*time.Second); code != 0 {
				t.Fatalf("crucible run after %v exited %d, want 0; output:\n%s", tc.keys, code, p.output())
			}
			if !strings.Contains(p.output(), "\x1b7\x1b[r\x1b8") {
				t.Errorf("detach output does not contain the scroll-region reset:\n%q", p.output())
			}

			stdout, stderr, code := runCLI(t, runtimeDir, project, "ls", "--json")
			if code != 0 {
				t.Fatalf("ls --json exit %d, stderr %q", code, stderr)
			}
			var metas []session.Meta
			if err := json.Unmarshal([]byte(stdout), &metas); err != nil {
				t.Fatalf("decode ls --json %q: %v", stdout, err)
			}
			if len(metas) != 1 || metas[0].Name != "sh" {
				t.Fatalf("ls --json = %+v, want one session named sh", metas)
			}

			a := startPTY(t, runtimeDir, project, "attach")
			a.waitFor(t, "hi", 15*time.Second)
			a.write(t, "exit\n")
			if code := a.wait(t, 15*time.Second); code != 0 {
				t.Fatalf("attach exited %d, want 0; output:\n%s", code, a.output())
			}
		})
	}
}

// TestRunFallsBackWhenRuntimeDirUnusable checks that an unusable runtime folder
// (here, one with group and other permission bits) degrades to running the
// harness directly instead of failing.
func TestRunFallsBackWhenRuntimeDirUnusable(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })

	bad := filepath.Join(runtimeDir, "crucible")
	if err := os.Mkdir(bad, 0o755); err != nil { // #nosec G301 -- deliberately unusable
		t.Fatalf("create unusable runtime folder: %v", err)
	}
	if err := os.Chmod(bad, 0o755); err != nil { // #nosec G302 -- deliberately unusable
		t.Fatalf("chmod unusable runtime folder: %v", err)
	}

	p := startPTY(t, runtimeDir, t.TempDir(), "run", "sh")
	p.waitFor(t, "starting sh without hosting", 15*time.Second)
	p.write(t, "echo fallback-ran\n")
	p.waitFor(t, "fallback-ran", 15*time.Second)
	p.write(t, "exit 3\n")
	if code := p.wait(t, 15*time.Second); code != 3 {
		t.Fatalf("unhosted sh exited %d, want 3; output:\n%s", code, p.output())
	}
	if !strings.Contains(p.output(), "crucible: session: folder") {
		t.Errorf("output does not name the runtime folder problem:\n%s", p.output())
	}
}

// TestRunReportsDisconnectWhenHolderDies checks the message a view gets when
// its connection to the holder ends without an exit frame.
func TestRunReportsDisconnectWhenHolderDies(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	startServiceProcess(t, runtimeDir)
	project := t.TempDir()

	p := startPTY(t, runtimeDir, project, "run", "sh")
	// The distinct output proves the harness ran, not just that the terminal
	// echoed the typed line.
	p.write(t, "echo alive-$((40+2))\n")
	p.waitFor(t, "alive-42", 15*time.Second)

	metas := waitForSessionMetas(t, sessionRuntime, 1)
	harnessPID := metas[0].HarnessPID
	t.Cleanup(func() { _ = syscall.Kill(-harnessPID, syscall.SIGKILL) })

	if err := syscall.Kill(metas[0].HolderPID, syscall.SIGKILL); err != nil {
		t.Fatalf("kill holder: %v", err)
	}

	// The holder's socket file is left behind but nothing accepts on it, so
	// the session is reported as ended rather than still running.
	const want = "crucible: session sh ended"
	p.waitFor(t, want, 15*time.Second)
	if !strings.Contains(p.output(), "\x1b[?1000l") {
		t.Errorf("output does not contain the terminal reset sequence:\n%q", p.output())
	}
	if !strings.Contains(p.output(), "\x1b7\x1b[r\x1b8") {
		t.Errorf("output does not contain the scroll-region reset:\n%q", p.output())
	}
	if code := p.wait(t, 15*time.Second); code != 1 {
		t.Fatalf("crucible run exited %d after the holder died, want 1; output:\n%s", code, p.output())
	}
}

// TestHostedHarnessDoesNotInheritIgnoredSignals is the end-to-end check that a
// hosted harness can be interrupted: its SigIgn mask must have neither SIGHUP
// (bit 0) nor SIGINT (bit 1) set.
func TestHostedHarnessDoesNotInheritIgnoredSignals(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SigIgn is only available on Linux")
	}

	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	startServiceProcess(t, runtimeDir)
	project := t.TempDir()

	p := startPTY(t, runtimeDir, project, "run", "sh", "-c", "grep ^SigIgn /proc/self/status")
	if code := p.wait(t, 15*time.Second); code != 0 {
		t.Fatalf("harness exited %d, want 0; output:\n%s", code, p.output())
	}
	mask := waitForSigIgn(t, p)
	if mask&(1<<0) != 0 {
		t.Errorf("hosted harness has SIGHUP ignored (SigIgn=%#x)", mask)
	}
	if mask&(1<<1) != 0 {
		t.Errorf("hosted harness has SIGINT ignored (SigIgn=%#x)", mask)
	}
}

// TestHostedHarnessDoesNotInheritIgnoredSIGHUP starts the service from a parent
// that ignores SIGHUP. The holder must catch it so the harness sees the default
// disposition rather than inheriting SIG_IGN.
func TestHostedHarnessDoesNotInheritIgnoredSIGHUP(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SigIgn is only available on Linux")
	}

	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	// The shell sets SIGHUP to SIG_IGN, then execs crucible; ignored signals
	// survive exec.
	cmd := exec.CommandContext(context.Background(), "sh", "-c", // #nosec G204 -- fixed wrapper around the test binary
		`trap "" HUP; exec "$0" "$@"`, testBinary, "service", "run")
	startServiceCommand(t, runtimeDir, cmd)
	project := t.TempDir()

	p := startPTY(t, runtimeDir, project, "run", "sh", "-c", "grep ^SigIgn /proc/self/status")
	if code := p.wait(t, 15*time.Second); code != 0 {
		t.Fatalf("harness exited %d, want 0; output:\n%s", code, p.output())
	}
	mask := waitForSigIgn(t, p)
	if mask&(1<<0) != 0 {
		t.Errorf("hosted harness has SIGHUP ignored (SigIgn=%#x)", mask)
	}
}

// TestRunStartFailureReportsCode126 checks the end-to-end start-error path: a
// script whose interpreter is missing must print the holder's message and exit
// 126, not claim the session is still running.
func TestRunStartFailureReportsCode126(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	startServiceProcess(t, runtimeDir)
	project := t.TempDir()
	script := filepath.Join(project, "bad-interp")
	if err := os.WriteFile(script, []byte("#!/nonexistent/interp\n"), 0o755); err != nil { // #nosec G306 -- test fixture must be executable
		t.Fatalf("write script: %v", err)
	}

	p := startPTY(t, runtimeDir, project, "run", script)
	p.waitFor(t, "crucible: session: start harness", 15*time.Second)
	if strings.Contains(p.output(), "still running") {
		t.Errorf("start failure was reported as still running:\n%s", p.output())
	}
	// The harness never ran, so no terminal reset may be sent.
	if strings.Contains(p.output(), "\x1b[?1000l") || strings.Contains(p.output(), "\x1b[?1049l") {
		t.Errorf("start failure sent a terminal reset:\n%q", p.output())
	}
	if code := p.wait(t, 15*time.Second); code != 126 {
		t.Fatalf("crucible run exited %d, want 126; output:\n%s", code, p.output())
	}
}

// waitForSigIgn parses the harness's SigIgn line from the PTY output, waiting
// until the complete line has arrived.
func waitForSigIgn(t *testing.T, p *ptyProc) uint64 {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		out := p.output()
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if !strings.HasPrefix(line, "SigIgn:") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) != 2 {
				continue
			}
			mask, err := strconv.ParseUint(fields[1], 16, 64)
			if err == nil {
				return mask
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for a complete SigIgn line; output:\n%s", out)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRunDetachesOnExternalSignal checks that SIGINT and SIGQUIT, which can
// only come from outside while the terminal is in raw mode, detach the view
// cleanly and leave the session running.
func TestRunDetachesOnExternalSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			runtimeDir, err := os.MkdirTemp("", "cr")
			if err != nil {
				t.Fatalf("MkdirTemp: %v", err)
			}
			sessionRuntime := filepath.Join(runtimeDir, "crucible")
			t.Cleanup(func() {
				cleanupRuntimeSessions(sessionRuntime)
				_ = os.RemoveAll(runtimeDir)
			})

			startServiceProcess(t, runtimeDir)
			project := t.TempDir()

			p := startPTY(t, runtimeDir, project, "run", "sh")
			// Wait for the harness's output, not the terminal echo of the
			// typed line, so the client's signal handlers are installed.
			p.write(t, "echo ready-$((40+2))\n")
			p.waitFor(t, "ready-42", 15*time.Second)

			if err := p.cmd.Process.Signal(sig); err != nil {
				t.Fatalf("send %s: %v", sig, err)
			}
			if code := p.wait(t, 15*time.Second); code != 0 {
				t.Fatalf("crucible run exited %d after %s, want 0; output:\n%s", code, sig, p.output())
			}

			stdout, stderr, code := runCLI(t, runtimeDir, project, "ls")
			if code != 0 {
				t.Fatalf("ls exit %d, stderr %q", code, stderr)
			}
			if !strings.Contains(stdout, "sh · ") {
				t.Errorf("session did not survive %s; ls output %q", sig, stdout)
			}
		})
	}
}

// sendStartRequest sends one start request to a service socket.
func sendStartRequest(t *testing.T, runtimeDir string, req service.Request) service.Response {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", service.SocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("dial service: %v", err)
	}
	defer func() { _ = conn.Close() }()

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		t.Fatalf("write request: %v", err)
	}
	var resp service.Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp
}

// TestServiceReportsHolderFailure checks that a holder which fails before
// becoming ready explains itself: session-host prints its reason, the service
// captures it and returns it in the error response.
func TestServiceReportsHolderFailure(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })

	startServiceProcess(t, runtimeDir)
	project := t.TempDir()

	resp := sendStartRequest(t, filepath.Join(runtimeDir, "crucible"), service.Request{
		Op:   "start",
		Argv: []string{"crucible-no-such-harness-xyz"},
		Dir:  project,
		Env:  []string{"PATH=/bin:/usr/bin"},
		Cols: 80,
		Rows: 24,
	})
	if resp.Error == "" {
		t.Fatalf("response = %+v, want an error", resp)
	}
	if !strings.Contains(resp.Error, "holder exited before its socket was ready") {
		t.Errorf("error %q does not say the holder exited", resp.Error)
	}
	if !strings.Contains(resp.Error, "crucible session-host:") {
		t.Errorf("error %q does not include the holder's diagnostic", resp.Error)
	}
	if !strings.Contains(resp.Error, "crucible-no-such-harness-xyz") {
		t.Errorf("error %q does not name the missing harness", resp.Error)
	}
}

// TestRunFastExitRepeats is the review's reproduction: a harness that prints
// and exits almost immediately must still run and return its exit code, every
// time. StartOnAttach makes the holder publish its socket before the harness
// starts, so the client always gets to attach.
func TestRunFastExitRepeats(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	startServiceProcess(t, runtimeDir)
	project := t.TempDir()

	for i := 0; i < 20; i++ {
		p := startPTY(t, runtimeDir, project, "run", "sh", "-c", "echo out; exit 7")
		p.waitFor(t, "out", 15*time.Second)
		if code := p.wait(t, 15*time.Second); code != 7 {
			t.Fatalf("iteration %d: exit %d, want 7; output:\n%s", i, code, p.output())
		}
		// A normal harness exit must still restore the scroll region the holder
		// may have set for this view.
		p.waitFor(t, "\x1b7\x1b[r\x1b8", 5*time.Second)
		p.closeMaster()
	}
}

// TestRunPassesClientUmask checks that a hosted harness inherits the umask of
// the client process, not the holder's. The wrapper shell sets umask 027 before
// exec'ing crucible, so crucible itself carries 027 when it sends the request.
func TestRunPassesClientUmask(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sessionRuntime := filepath.Join(runtimeDir, "crucible")
	t.Cleanup(func() {
		cleanupRuntimeSessions(sessionRuntime)
		_ = os.RemoveAll(runtimeDir)
	})

	startServiceProcess(t, runtimeDir)
	project := t.TempDir()

	cmd := exec.CommandContext(context.Background(), "sh", "-c", `umask 027; exec "$0" "$@"`, // #nosec G204 -- fixed wrapper around the test binary
		testBinary, "run", "sh", "-c", "umask")
	cmd.Env = envWith(map[string]string{"XDG_RUNTIME_DIR": runtimeDir})
	cmd.Dir = project

	p := startPTYCommand(t, cmd)
	p.waitFor(t, "0027", 15*time.Second)
	if code := p.wait(t, 15*time.Second); code != 0 {
		t.Fatalf("crucible run exited %d, want 0; output:\n%s", code, p.output())
	}
}

// TestSessionHostValidatesSpecRuntimeDir checks that a holder refuses an
// invalid runtime folder carried in its spec instead of silently using one
// derived from its own environment.
func TestSessionHostValidatesSpecRuntimeDir(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad-runtime")
	if err := os.Mkdir(bad, 0o755); err != nil { // #nosec G301 -- deliberately unusable
		t.Fatalf("create unusable folder: %v", err)
	}
	if err := os.Chmod(bad, 0o755); err != nil { // #nosec G302 -- deliberately unusable
		t.Fatalf("chmod unusable folder: %v", err)
	}

	spec := session.Spec{
		ID:         "0123456789abcdef",
		Name:       "x",
		Argv:       []string{"sh"},
		Dir:        dir,
		RuntimeDir: bad,
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}

	cmd := exec.CommandContext(context.Background(), testBinary, "session-host") // #nosec G204 -- test binary built in TestMain
	cmd.Stdin = bytes.NewReader(append(data, '\n'))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if code := exitCode(cmd.Run()); code != 1 {
		t.Fatalf("session-host exit = %d, want 1; stderr:\n%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "crucible session-host:") {
		t.Errorf("stderr = %q, want the holder's diagnostic", stderr.String())
	}
	if !strings.Contains(stderr.String(), "bad-runtime") {
		t.Errorf("stderr = %q, want it to name the bad runtime folder", stderr.String())
	}
}
