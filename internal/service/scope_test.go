package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestScopeUnitNameAndArgs(t *testing.T) {
	if got := scopeUnitName("0123456789abcdef"); got != "crucible-session-0123456789abcdef" {
		t.Errorf("scopeUnitName = %q", got)
	}
	got := scopeArgs("crucible-session-abc", "/usr/bin/crucible", []string{"crucible", "session-host"})
	want := []string{
		"--user", "--scope", "--collect", "--unit=crucible-session-abc",
		"--quiet", "--", "/usr/bin/crucible", "session-host",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("scopeArgs = %q, want %q", got, want)
	}
	// No extra arguments after the executable is allowed too.
	if got := scopeArgs("u", "/bin/x", []string{"/bin/x"}); got[len(got)-1] != "/bin/x" {
		t.Errorf("scopeArgs with no argv = %q", got)
	}
}

func TestScopeCommandBuildsSystemdRun(t *testing.T) {
	env := scopeEnv{
		goos:     "linux",
		getenv:   func(string) string { return "/run/user/1000" },
		stat:     func(string) (os.FileInfo, error) { return nil, nil },
		lookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
	}
	var ranName string
	var ranArgs []string
	runner := func(name string, args ...string) *exec.Cmd {
		ranName = name
		ranArgs = append([]string(nil), args...)
		return &exec.Cmd{Path: name, Args: append([]string{name}, args...)}
	}
	base := exec.CommandContext(context.Background(), "/opt/crucible", "session-host")
	base.Env = []string{"A=B"}
	cmd, err := scopeCommand(env, "crucible-session-1", base, runner)
	if err != nil {
		t.Fatalf("scopeCommand: %v", err)
	}
	if cmd == nil {
		t.Fatal("scopeCommand returned nil for linux with a user manager")
	}
	if ranName != "/usr/bin/systemd-run" {
		t.Errorf("runner name = %q, want /usr/bin/systemd-run", ranName)
	}
	wantArgs := scopeArgs("crucible-session-1", "/opt/crucible", base.Args)
	if !reflect.DeepEqual(ranArgs, wantArgs) {
		t.Errorf("runner args = %q, want %q", ranArgs, wantArgs)
	}
	if !reflect.DeepEqual(cmd.Env, []string{"A=B"}) {
		t.Errorf("scoped cmd Env = %q, want the holder env copied", cmd.Env)
	}
}

func TestScopeCommandNonLinuxIsSilentFallback(t *testing.T) {
	env := scopeEnv{
		goos:     "darwin",
		getenv:   func(string) string { return "" },
		lookPath: func(string) (string, error) { return "", errors.New("no") },
	}
	cmd, err := scopeCommand(env, "crucible-session-1", exec.CommandContext(context.Background(), "/opt/crucible", "session-host"), nil)
	if err != nil || cmd != nil {
		t.Errorf("scopeCommand(darwin) = (%v, %v), want (nil, nil)", cmd, err)
	}
}

func TestScopeFallbackDecision(t *testing.T) {
	runner := func(name string, args ...string) *exec.Cmd {
		return &exec.Cmd{Path: name, Args: append([]string{name}, args...)}
	}
	base := exec.CommandContext(context.Background(), "/opt/crucible", "session-host")

	tests := []struct {
		name    string
		env     scopeEnv
		wantErr bool
		wantCmd bool
		wantSub string
	}{
		{
			name: "reachable user manager",
			env: scopeEnv{
				goos:     "linux",
				getenv:   func(string) string { return "/run/user/1000" },
				stat:     func(string) (os.FileInfo, error) { return nil, nil },
				lookPath: func(string) (string, error) { return "/usr/bin/systemd-run", nil },
			},
			wantCmd: true,
		},
		{
			name: "missing runtime dir",
			env: scopeEnv{
				goos:     "linux",
				getenv:   func(string) string { return "" },
				stat:     func(string) (os.FileInfo, error) { return nil, errors.New("missing") },
				lookPath: func(string) (string, error) { return "/usr/bin/systemd-run", nil },
			},
			wantErr: true,
			wantSub: "XDG_RUNTIME_DIR",
		},
		{
			name: "missing bus",
			env: scopeEnv{
				goos:     "linux",
				getenv:   func(string) string { return "/run/user/1000" },
				stat:     func(string) (os.FileInfo, error) { return nil, errors.New("missing") },
				lookPath: func(string) (string, error) { return "/usr/bin/systemd-run", nil },
			},
			wantErr: true,
			wantSub: "bus",
		},
		{
			name: "missing systemd-run",
			env: scopeEnv{
				goos:     "linux",
				getenv:   func(string) string { return "/run/user/1000" },
				stat:     func(string) (os.FileInfo, error) { return nil, nil },
				lookPath: func(string) (string, error) { return "", errors.New("not found") },
			},
			wantErr: true,
			wantSub: "systemd-run",
		},
		{
			name: "systemd private socket is enough",
			env: scopeEnv{
				goos:   "linux",
				getenv: func(string) string { return "/run/user/1000" },
				stat: func(path string) (os.FileInfo, error) {
					if strings.HasSuffix(path, "/systemd/private") {
						return nil, nil
					}
					return nil, errors.New("missing")
				},
				lookPath: func(string) (string, error) { return "/usr/bin/systemd-run", nil },
			},
			wantCmd: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, err := scopeCommand(tt.env, "crucible-session-x", base, runner)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("scopeCommand error = nil, want an error")
				}
				if tt.wantSub != "" && !strings.Contains(err.Error(), tt.wantSub) {
					t.Errorf("error = %q, want it to contain %q", err, tt.wantSub)
				}
				if cmd != nil {
					t.Errorf("scopeCommand returned a command alongside error %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("scopeCommand: %v", err)
			}
			if tt.wantCmd && cmd == nil {
				t.Fatal("scopeCommand returned nil command")
			}
		})
	}
}

func TestServiceFallsBackToDirectHolderAndLogsOnce(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	var logMu sync.Mutex
	var logBuf bytes.Buffer
	log := &lockedBuffer{mu: &logMu, buf: &logBuf}
	var calls int
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Log = log
		cfg.ScopeStarter = func(string, *exec.Cmd) (*exec.Cmd, error) {
			calls++
			return nil, errors.New("no user manager")
		}
	})
	dir, binDir := harnessFixture(t)
	req := startRequest(dir, binDir)
	for i := 0; i < 2; i++ {
		resp := sendRequest(t, SocketPath(runtimeDir), req)
		if resp.Error != "" {
			t.Fatalf("start %d: %s", i, resp.Error)
		}
	}
	waitForSessions(t, runtimeDir, 2)
	if calls != 2 {
		t.Errorf("scopeStarter calls = %d, want 2", calls)
	}
	out := log.String()
	if n := strings.Count(out, "sessions share the service's cgroup"); n != 1 {
		t.Errorf("fallback line appears %d times, want once:\n%s", n, out)
	}
	if !strings.Contains(out, "no user manager") {
		t.Errorf("log = %q, want the fallback reason", out)
	}
}

func TestServiceFallsBackWhenScopedCommandFailsToStart(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	var logMu sync.Mutex
	var logBuf bytes.Buffer
	log := &lockedBuffer{mu: &logMu, buf: &logBuf}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Log = log
		cfg.ScopeStarter = func(unit string, _ *exec.Cmd) (*exec.Cmd, error) {
			// A command that cannot be started simulates systemd-run failing
			// before the holder runs.
			// #nosec G204 -- fixed test command path, not user input.
			return exec.CommandContext(context.Background(), "/nonexistent/systemd-run", "--user", unit), nil
		}
	})
	dir, binDir := harnessFixture(t)
	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error != "" {
		t.Fatalf("start after scoped start failure: %s", resp.Error)
	}
	waitForSessions(t, runtimeDir, 1)
	out := log.String()
	if n := strings.Count(out, "sessions share the service's cgroup"); n != 1 {
		t.Errorf("fallback line appears %d times, want once:\n%s", n, out)
	}
	if !strings.Contains(out, "systemd-run failed") {
		t.Errorf("log = %q, want the systemd-run failure reason", out)
	}
}

func TestServiceNoScopeLogOnNonLinuxStyleNilStarter(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	var logMu sync.Mutex
	var logBuf bytes.Buffer
	log := &lockedBuffer{mu: &logMu, buf: &logBuf}
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.Log = log
		cfg.ScopeStarter = func(string, *exec.Cmd) (*exec.Cmd, error) { return nil, nil }
	})
	dir, binDir := harnessFixture(t)
	if resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir)); resp.Error != "" {
		t.Fatalf("start: %s", resp.Error)
	}
	if strings.Contains(log.String(), "share the service's cgroup") {
		t.Errorf("nil scope starter logged a fallback line:\n%s", log.String())
	}
}

// lockedBuffer is a goroutine-safe io.Writer for log assertions.
type lockedBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestScopeStarterReceivesSessionUnit verifies the unit name carries the
// session ID assigned by the service.
func TestScopeStarterReceivesSessionUnit(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	var gotUnit string
	var mu sync.Mutex
	startTestService(t, runtimeDir, func(cfg *Config) {
		cfg.ScopeStarter = func(unit string, _ *exec.Cmd) (*exec.Cmd, error) {
			mu.Lock()
			gotUnit = unit
			mu.Unlock()
			return nil, nil
		}
	})
	dir, binDir := harnessFixture(t)
	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error != "" {
		t.Fatalf("start: %s", resp.Error)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotUnit != scopeUnitName(resp.ID) {
		t.Errorf("scope unit = %q, want %q", gotUnit, scopeUnitName(resp.ID))
	}
}

// TestHandleRequestReloadToken checks the service socket op that wakes the
// forwarder and terminal relay after a re-pair.
func TestHandleRequestReloadToken(t *testing.T) {
	svc := New(Config{})
	called := 0
	svc.onTokenChanged = func() { called++ }
	resp := svc.handleRequest(Request{Op: "reload-token"})
	if resp.Error != "" {
		t.Fatalf("reload-token response error = %q", resp.Error)
	}
	if called != 1 {
		t.Errorf("onTokenChanged calls = %d, want 1", called)
	}
	if svc.handleRequest(Request{Op: "bogus"}).Error == "" {
		t.Error("unknown op returned no error")
	}
}

// TestNotifyTokenChangedDialFailure is covered through the service socket in
// the integration tests; here make sure a missing runtime folder is reported.
func TestNotifyTokenChangedWithoutService(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := NotifyTokenChanged(ctx, t.TempDir()); err == nil {
		t.Error("NotifyTokenChanged with no service returned nil")
	}
}
