//go:build linux && scope_integration

package service

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/session"
)

// TestScopeIntegration needs a real Linux systemd user manager. Run it with:
//
//	go test -tags scope_integration -run TestScopeIntegration ./internal/service
//
// It starts a service process that starts a holder through the systemd-run
// scope path, then checks the holder's cgroup differs from the caller's and
// that the holder survives a kill of its parent (the service process).
func TestScopeIntegration(t *testing.T) {
	if _, linux, err := defaultScopeEnv().systemdRunPath(); err != nil || !linux {
		t.Skipf("no systemd user manager available: %v", err)
	}

	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(filepath.Join(runtimeDir, "sessions"), 0o700); err != nil {
		t.Fatalf("mkdir runtime: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "holder.pid")

	helper := exec.Command(os.Args[0], "-test.run=^TestScopeIntegrationHelper$") // #nosec G204 -- re-exec the test binary
	helper.Env = append(os.Environ(),
		"CRUCIBLE_SCOPE_HELPER=1",
		"CRUCIBLE_SCOPE_RUNTIME="+runtimeDir,
		"CRUCIBLE_SCOPE_MARKER="+marker,
	)
	helper.Stdout = io.Discard
	helper.Stderr = io.Discard
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	helperDone := make(chan error, 1)
	go func() { helperDone <- helper.Wait() }()
	t.Cleanup(func() {
		if helper.Process != nil {
			_ = helper.Process.Kill()
		}
	})

	var holderPID int
	deadline := time.Now().Add(15 * time.Second)
	for {
		data, err := os.ReadFile(marker) // #nosec G304 -- test fixture under TempDir
		if err == nil {
			holderPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			if holderPID > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the helper to start a holder")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() {
		if holderPID > 0 {
			_ = syscall.Kill(holderPID, syscall.SIGKILL)
		}
	})

	selfCgroup, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatalf("read own cgroup: %v", err)
	}
	holderCgroup, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", holderPID))
	if err != nil {
		t.Fatalf("read holder cgroup: %v", err)
	}
	if string(holderCgroup) == string(selfCgroup) {
		t.Errorf("holder is in the caller's cgroup:\n%s", holderCgroup)
	}
	if !strings.Contains(string(holderCgroup), "crucible-session-") {
		t.Errorf("holder cgroup does not name its transient scope:\n%s", holderCgroup)
	}

	// Kill the parent (the helper service process) and check the holder lives.
	if err := helper.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	select {
	case <-helperDone:
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not exit after kill")
	}
	time.Sleep(300 * time.Millisecond)
	if err := syscall.Kill(holderPID, 0); err != nil {
		t.Fatalf("holder %d did not survive the parent kill: %v", holderPID, err)
	}
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", holderPID)); err != nil {
		t.Fatalf("holder /proc entry gone: %v", err)
	}
}

func TestScopeIntegrationHelper(t *testing.T) {
	if os.Getenv("CRUCIBLE_SCOPE_HELPER") != "1" {
		t.Skip("helper process for TestScopeIntegration")
	}
	runtimeDir := os.Getenv("CRUCIBLE_SCOPE_RUNTIME")
	marker := os.Getenv("CRUCIBLE_SCOPE_MARKER")
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}
	cfg := Config{
		RuntimeDir: runtimeDir,
		Log:        io.Discard,
		Machine:    "laptop",
		HolderCommand: func() (*exec.Cmd, error) {
			cmd := exec.CommandContext(context.Background(), self)
			cmd.Env = append(os.Environ(),
				"CRUCIBLE_TEST_SESSION_HOST=1",
				"CRUCIBLE_TEST_RUNTIME_DIR="+runtimeDir,
			)
			return cmd, nil
		},
	}
	svc := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = svc.Run(ctx) }()

	waitForSocket(t, SocketPath(runtimeDir))
	dir, binDir := harnessFixture(t)
	resp := sendRequest(t, SocketPath(runtimeDir), startRequest(dir, binDir))
	if resp.Error != "" {
		t.Fatalf("start holder: %s", resp.Error)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		metas, listErr := session.List(runtimeDir)
		if listErr == nil && len(metas) == 1 && metas[0].HolderPID > 0 {
			if err := os.WriteFile(marker, []byte(strconv.Itoa(metas[0].HolderPID)), 0o600); err != nil { // #nosec G304 -- test fixture path
				t.Fatalf("write marker: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for holder metadata")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {}
}
