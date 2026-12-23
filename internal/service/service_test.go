package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/hook"
	"github.com/avislash/crucible/internal/session"
)

// testTimeout is deliberately generous: large hook payloads take much longer
// to convert and encode when the machine is loaded and the race detector is on.
const testTimeout = 60 * time.Second

// TestMain lets the test binary act as a session holder when the service starts
// it, so service tests can run the real holder protocol without building the
// crucible binary.
func TestMain(m *testing.M) {
	switch os.Getenv("CRUCIBLE_TEST_SESSION_HOST") {
	case "1":
		runTestHolder()
		return
	case "fake":
		runFakeHolder()
		return
	}
	os.Exit(m.Run())
}

func runTestHolder() {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxRequestSize+1))
	if err != nil || len(data) > maxRequestSize {
		os.Exit(1)
	}
	var spec session.Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		os.Exit(1)
	}
	code, err := session.Host(context.Background(), os.Getenv("CRUCIBLE_TEST_RUNTIME_DIR"), spec)
	if err != nil {
		os.Exit(1)
	}
	os.Exit(code)
}

// runFakeHolder becomes ready, then exits non-zero with a diagnostic on stderr,
// so the service's post-ready logging can be tested.
func runFakeHolder() {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxRequestSize+1))
	if err != nil || len(data) > maxRequestSize {
		os.Exit(1)
	}
	var spec session.Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		os.Exit(1)
	}
	sockPath := session.SocketPath(os.Getenv("CRUCIBLE_TEST_RUNTIME_DIR"), spec.ID)
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil { // #nosec G301,G703 -- private test runtime folder
		fmt.Fprintf(os.Stderr, "fake holder mkdir: %v\n", err)
		os.Exit(1)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake holder listen: %v\n", err)
		os.Exit(1)
	}
	_ = os.Chmod(sockPath, 0o600) // #nosec G302,G703 -- socket mode under test
	// Wait for the service's readiness dial instead of sleeping for a fixed
	// interval: the first accepted connection proves the service has seen the
	// socket, however loaded the machine is. The deadline is only a guard
	// against a service that never dials.
	if ul, ok := ln.(*net.UnixListener); ok {
		_ = ul.SetDeadline(time.Now().Add(10 * time.Second))
	}
	if conn, acceptErr := ln.Accept(); acceptErr == nil {
		_ = conn.Close()
	}
	_ = ln.Close()
	fmt.Fprintf(os.Stderr, "fake holder failed: \x1b[31mred\x1b[0m %s",
		strings.Repeat("Z", holderStderrCap*2))
	os.Exit(1)
}

// startTestService runs a service in-process on runtimeDir and waits for its
// socket. mutate may adjust the config before the service starts.
func startTestService(t *testing.T, runtimeDir string, mutate func(*Config)) *Service {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}

	cfg := Config{
		RuntimeDir: runtimeDir,
		Log:        io.Discard,
		Machine:    "laptop",
		HolderCommand: func() (*exec.Cmd, error) {
			// #nosec G204 -- re-exec the test binary as a holder.
			cmd := exec.CommandContext(context.Background(), self)
			cmd.Env = holderEnv(runtimeDir)
			return cmd, nil
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	svc := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("service Run: %v", err)
			}
		case <-time.After(testTimeout):
			t.Error("service did not stop")
		}
		cleanupSessions(t, runtimeDir)
	})

	waitForSocket(t, SocketPath(runtimeDir))
	waitForSocket(t, hook.EventsSocketPath(runtimeDir))
	return svc
}

func holderEnv(runtimeDir string) []string {
	return holderEnvWithMode(runtimeDir, "1")
}

func holderEnvWithMode(runtimeDir, mode string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CRUCIBLE_TEST_SESSION_HOST=") ||
			strings.HasPrefix(kv, "CRUCIBLE_TEST_RUNTIME_DIR=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"CRUCIBLE_TEST_SESSION_HOST="+mode,
		"CRUCIBLE_TEST_RUNTIME_DIR="+runtimeDir,
	)
}

func waitForSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		if err := dialHolder(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitForNoSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s still exists", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// sendRequest sends one request and returns the service's response.
func sendRequest(t *testing.T, sockPath string, req Request) Response {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		t.Fatalf("dial service: %v", err)
	}
	defer func() { _ = conn.Close() }()

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		t.Fatalf("write request: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	var resp Response
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp
}

// harnessFixture creates an executable named x that runs for a while.
func harnessFixture(t *testing.T) (dir, binDir string) {
	t.Helper()
	dir = t.TempDir()
	binDir = filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil { // #nosec G301 -- test fixture directory
		t.Fatalf("mkdir bin: %v", err)
	}
	script := filepath.Join(binDir, "x")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil { // #nosec G306 -- test fixture must be executable
		t.Fatalf("write harness: %v", err)
	}
	return dir, binDir
}

func startRequest(dir, binDir string) Request {
	return Request{
		Op:   "start",
		Argv: []string{"x"},
		Dir:  dir,
		Env:  []string{"PATH=" + binDir + ":" + os.Getenv("PATH")},
		Cols: 80,
		Rows: 24,
	}
}

func cleanupSessions(t *testing.T, runtimeDir string) {
	t.Helper()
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

func waitForSessions(t *testing.T, runtimeDir string, want int) []session.Meta {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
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
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServiceStartsSessionsWithUniqueNames(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)
	dir, binDir := harnessFixture(t)
	req := startRequest(dir, binDir)

	first := sendRequest(t, SocketPath(runtimeDir), req)
	if first.Error != "" {
		t.Fatalf("first start: %s", first.Error)
	}
	if first.Name != "x" {
		t.Errorf("first session name = %q, want %q", first.Name, "x")
	}
	if first.ID == "" || first.Socket == "" {
		t.Errorf("first response = %+v, want ID and socket", first)
	}

	second := sendRequest(t, SocketPath(runtimeDir), req)
	if second.Error != "" {
		t.Fatalf("second start: %s", second.Error)
	}
	if second.Name != "x-2" {
		t.Errorf("second session name = %q, want %q", second.Name, "x-2")
	}
	if second.ID == first.ID {
		t.Errorf("both sessions got ID %q", first.ID)
	}

	metas := waitForSessions(t, runtimeDir, 2)
	names := []string{metas[0].Name, metas[1].Name}
	if names[0] != "x" || names[1] != "x-2" {
		t.Errorf("List names = %v, want [x x-2]", names)
	}

	fi, err := os.Stat(SocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("stat service socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("service socket has mode %04o, want 0600", perm)
	}
}

func TestServiceRejectsBadRequests(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)
	dir, _ := harnessFixture(t)
	sock := SocketPath(runtimeDir)

	cases := []struct {
		name string
		req  Request
	}{
		{name: "empty argv", req: Request{Op: "start", Dir: dir}},
		{name: "empty command", req: Request{Op: "start", Argv: []string{""}, Dir: dir}},
		{name: "relative dir", req: Request{Op: "start", Argv: []string{"x"}, Dir: "relative"}},
		{name: "negative umask", req: Request{Op: "start", Argv: []string{"x"}, Dir: dir, Umask: intPtr(-1)}},
		{name: "umask above 0777", req: Request{Op: "start", Argv: []string{"x"}, Dir: dir, Umask: intPtr(0o1000)}},
		{name: "unknown op", req: Request{Op: "bogus", Argv: []string{"x"}, Dir: dir}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := sendRequest(t, sock, tc.req)
			if resp.Error == "" {
				t.Fatalf("response = %+v, want an error", resp)
			}
			if resp.ID != "" || resp.Socket != "" {
				t.Errorf("error response also carried a session: %+v", resp)
			}
		})
	}

}

func TestServiceReportsHolderStartFailure(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)
	dir, _ := harnessFixture(t)

	resp := sendRequest(t, SocketPath(runtimeDir), Request{
		Op:   "start",
		Argv: []string{"no-such-harness-xyz"},
		Dir:  dir,
		Env:  []string{"PATH=/bin:/usr/bin"},
	})
	if resp.Error == "" {
		t.Fatalf("response = %+v, want an error", resp)
	}
	if resp.ID != "" || resp.Socket != "" {
		t.Errorf("error response also carried a session: %+v", resp)
	}
}

func TestServiceCapturesHolderStderr(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.HolderCommand = func() (*exec.Cmd, error) {
			// #nosec G204 -- fixed shell command that fails before hosting.
			return exec.CommandContext(context.Background(), "sh", "-c", "echo holder-broke >&2; exit 1"), nil
		}
	})
	dir, binDir := harnessFixture(t)

	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error == "" {
		t.Fatalf("response = %+v, want an error", resp)
	}
	if !strings.Contains(resp.Error, "holder-broke") {
		t.Errorf("error %q does not include the holder's stderr", resp.Error)
	}
}

func TestServiceCapsHolderStderr(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.HolderCommand = func() (*exec.Cmd, error) {
			// 8192 'A' bytes on stderr; the service keeps only 4 KiB.
			// #nosec G204 -- fixed shell command that fails before hosting.
			return exec.CommandContext(context.Background(), "sh", "-c",
				"printf '%8192s' '' | tr ' ' A >&2; exit 1"), nil
		}
	})
	dir, binDir := harnessFixture(t)

	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error == "" {
		t.Fatalf("response = %+v, want an error", resp)
	}
	if got := strings.Count(resp.Error, "A"); got != holderStderrCap {
		t.Errorf("captured %d bytes of holder stderr, want %d", got, holderStderrCap)
	}
}

func TestServiceRefusesPeerWhenCheckFails(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.CheckPeer = func(*net.UnixConn) error {
			return errors.New("peer uid does not match")
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", SocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("dial service: %v", err)
	}
	defer func() { _ = conn.Close() }()

	req := Request{Op: "start", Argv: []string{"x"}, Dir: "/tmp"}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		// The service may close the connection before the request is written;
		// that is the refusal this test is looking for.
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err == nil {
		t.Fatal("service answered a connection whose peer check failed")
	}
}

func TestServiceStopsOnCancelAndLeavesHolders(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}
	svc := New(Config{
		RuntimeDir: runtimeDir,
		Log:        io.Discard,
		HolderCommand: func() (*exec.Cmd, error) {
			// #nosec G204 -- re-exec the test binary as a holder.
			cmd := exec.CommandContext(context.Background(), self)
			cmd.Env = holderEnv(runtimeDir)
			return cmd, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	waitForSocket(t, SocketPath(runtimeDir))
	t.Cleanup(func() { cleanupSessions(t, runtimeDir) })

	dir, binDir := harnessFixture(t)
	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error != "" {
		t.Fatalf("start: %s", resp.Error)
	}
	waitForSessions(t, runtimeDir, 1)

	cancel()
	waitForNoSocket(t, SocketPath(runtimeDir))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after cancel: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("Run did not return after cancel")
	}

	metas, err := session.List(runtimeDir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 1 {
		t.Fatalf("cancelling the service stopped the holder: %d sessions left", len(metas))
	}
	if metas[0].ID != resp.ID {
		t.Errorf("session ID = %q, want %q", metas[0].ID, resp.ID)
	}
}

func TestServiceRefusesLiveSocket(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)

	other := New(Config{RuntimeDir: runtimeDir, Log: io.Discard})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := other.Run(ctx); err == nil {
		t.Fatal("a second service started on a live socket")
	}
}

func intPtr(v int) *int { return &v }

// safeBuffer is a goroutine-safe log sink.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestServiceMissingUmaskKeepsHolderUmask checks that an omitted umask leaves
// the holder's umask alone rather than running the harness with umask 0.
func TestServiceMissingUmaskKeepsHolderUmask(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, nil)

	dir := t.TempDir()
	file := filepath.Join(dir, "umask-file")
	harness := filepath.Join(dir, "um")
	script := "#!/bin/sh\ntouch " + file + "\n"
	if err := os.WriteFile(harness, []byte(script), 0o755); err != nil { // #nosec G306 -- test fixture must be executable
		t.Fatalf("write harness: %v", err)
	}

	old := syscall.Umask(0o027)
	t.Cleanup(func() { syscall.Umask(old) }) // #nosec G115 -- small mask

	resp := sendRequest(t, SocketPath(runtimeDir), Request{
		Op:   "start",
		Argv: []string{harness},
		Dir:  dir,
		Env:  []string{"PATH=/bin:/usr/bin"},
		Cols: 80,
		Rows: 24,
		// Umask intentionally omitted.
	})
	if resp.Error != "" {
		t.Fatalf("start: %s", resp.Error)
	}

	// The hello starts the harness; the input then reaches EOF, which only
	// detaches the view.
	_, _ = session.Attach(context.Background(), resp.Socket, strings.NewReader(""), io.Discard,
		session.Size{Cols: 80, Rows: 24}, nil)

	deadline := time.Now().Add(testTimeout)
	for {
		fi, err := os.Stat(file)
		if err == nil {
			if perm := fi.Mode().Perm(); perm != 0o640 {
				t.Errorf("harness file mode = %04o, want 0640 (0666 &^ 027)", perm)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("harness did not create %s: %v", file, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestServiceRejectsTooLongSocketPath checks that a start whose session socket
// path would exceed the platform limit is refused with a clear error.
func TestServiceRejectsTooLongSocketPath(t *testing.T) {
	base := t.TempDir()
	// Pick a runtime folder long enough that the session socket path is over
	// the limit but the service's own socket still fits.
	pad := session.SocketPathLimit() - len(base) - 31
	if pad < 1 {
		t.Skipf("temporary folder %q is too long for this test", base)
	}
	runtimeDir := filepath.Join(base, strings.Repeat("x", pad))
	if len(SocketPath(runtimeDir)) >= session.SocketPathLimit() {
		t.Skipf("runtime folder %q would also exceed the service socket limit", runtimeDir)
	}

	startTestService(t, runtimeDir, nil)
	dir, binDir := harnessFixture(t)
	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error == "" {
		t.Fatalf("response = %+v, want an error", resp)
	}
	if !strings.Contains(resp.Error, "socket path") || !strings.Contains(resp.Error, "limit") {
		t.Errorf("error %q does not explain the socket path limit", resp.Error)
	}
	if resp.ID != "" || resp.Socket != "" {
		t.Errorf("error response also carried a session: %+v", resp)
	}
}

// TestServiceNotReadyIncludesStderr checks that the timeout path reports the
// captured stderr, like the exited path does.
func TestServiceNotReadyIncludesStderr(t *testing.T) {
	old := holderReadyTimeout
	holderReadyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { holderReadyTimeout = old })

	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.HolderCommand = func() (*exec.Cmd, error) {
			// #nosec G204 -- fixed shell command that never becomes ready.
			return exec.CommandContext(context.Background(), "sh", "-c",
				"echo not-ready-err >&2; exec sleep 60"), nil
		}
	})
	dir, binDir := harnessFixture(t)

	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error == "" {
		t.Fatalf("response = %+v, want an error", resp)
	}
	if !strings.Contains(resp.Error, "did not become ready") {
		t.Errorf("error %q does not say the holder was not ready", resp.Error)
	}
	if !strings.Contains(resp.Error, "not-ready-err") {
		t.Errorf("error %q does not include the holder's stderr", resp.Error)
	}
}

// TestServiceLogsHolderStderrOnNonZeroExit checks that a holder which became
// ready and then exited non-zero is logged once, sanitized and capped.
func TestServiceLogsHolderStderrOnNonZeroExit(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	log := &safeBuffer{}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Log = log
		cfg.HolderCommand = func() (*exec.Cmd, error) {
			// #nosec G204 -- re-exec the test binary as a fake holder.
			cmd := exec.CommandContext(context.Background(), self)
			cmd.Env = holderEnvWithMode(runtimeDir, "fake")
			return cmd, nil
		}
	})
	dir, binDir := harnessFixture(t)

	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error != "" {
		t.Fatalf("start: %s", resp.Error)
	}

	deadline := time.Now().Add(testTimeout)
	for {
		out := log.String()
		if strings.Contains(out, "holder exited with status 1") {
			if strings.Contains(out, "\x1b") {
				t.Errorf("log contains an escape byte: %q", out)
			}
			if !strings.Contains(out, "fake holder failed") {
				t.Errorf("log %q does not include the holder's stderr", out)
			}
			// The captured detail is capped at holderStderrCap bytes.
			if got := strings.Count(out, "Z"); got > holderStderrCap {
				t.Errorf("log contains %d Z bytes, want at most %d", got, holderStderrCap)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("service did not log the holder failure; log so far:\n%s", out)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestServiceDoesNotLogNormalHarnessExit checks that a harness exiting non-zero
// normally is not logged as a holder failure; only captured holder stderr is.
func TestServiceDoesNotLogNormalHarnessExit(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	log := &safeBuffer{}
	startTestService(t, runtimeDir, func(cfg *Config) { cfg.Log = log })

	dir, binDir := harnessFixture(t)
	resp := sendRequest(t, SocketPath(runtimeDir), Request{
		Op:   "start",
		Argv: []string{"sh", "-c", "exit 3"},
		Dir:  dir,
		Env:  []string{"PATH=" + binDir + ":" + os.Getenv("PATH")},
		Cols: 80,
		Rows: 24,
	})
	if resp.Error != "" {
		t.Fatalf("start: %s", resp.Error)
	}

	// The hello starts the harness; the input then reaches EOF, which only
	// detaches the view.
	_, _ = session.Attach(context.Background(), resp.Socket, strings.NewReader(""), io.Discard,
		session.Size{Cols: 80, Rows: 24}, nil)

	waitForSessions(t, runtimeDir, 0)
	// Give the reaper a moment to log if it were going to.
	time.Sleep(200 * time.Millisecond)
	if out := log.String(); strings.Contains(out, "holder exited") {
		t.Errorf("normal non-zero harness exit was logged as a holder failure:\n%s", out)
	}
}

func TestNextName(t *testing.T) {
	used := map[string]struct{}{"x": {}}
	if got := nextName("x", used); got != "x-2" {
		t.Errorf("nextName = %q, want x-2", got)
	}
	used["x-2"] = struct{}{}
	if got := nextName("x", used); got != "x-3" {
		t.Errorf("nextName = %q, want x-3", got)
	}
	if got := nextName("y", used); got != "y" {
		t.Errorf("nextName = %q, want y", got)
	}
	if got := nextName("x-2", used); got != "x-2-2" {
		t.Errorf("nextName = %q, want x-2-2", got)
	}
}
