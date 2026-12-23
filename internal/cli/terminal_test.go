package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/service"
	"github.com/avislash/crucible/internal/unit"
)

func runTerminalCommand(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := &cobra.Command{Use: "crucible", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.AddCommand(newTerminalCommand(&out, &errOut))
	root.SetArgs(append([]string{"terminal"}, args...))
	if err := root.Execute(); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			return exitErr.Code, out.String(), errOut.String()
		}
		_, _ = fmt.Fprintf(&errOut, "crucible: %v\n", err)
		return 1, out.String(), errOut.String()
	}
	return 0, out.String(), errOut.String()
}

func TestTerminalCommandSetsSettingAndNotifiesService(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if err := clientcfg.Save(clientcfg.Config{
		Hub:        "http://localhost:8800",
		Name:       "laptop",
		TokenStore: clientcfg.StoreFile,
		Gateway:    "http://localhost:8801",
		RelayPort:  8803,
		Terminal:   clientcfg.TerminalOff,
	}); err != nil {
		t.Fatalf("Save client config: %v", err)
	}

	runtimeDir := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "crucible")
	// #nosec G703 -- runtimeDir is under the test's temporary XDG_RUNTIME_DIR.
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatalf("mkdir runtime: %v", err)
	}
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(context.Background(), "unix", service.SocketPath(runtimeDir))
	if err != nil {
		t.Fatalf("listen service socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	ops := make(chan string, 2)
	go func() {
		for i := 0; i < 2; i++ {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			line, readErr := bufio.NewReader(conn).ReadBytes('\n')
			if readErr == nil {
				var req service.Request
				if json.Unmarshal(line, &req) == nil {
					ops <- req.Op
				}
			}
			_, _ = conn.Write([]byte("{}\n"))
			_ = conn.Close()
		}
	}()

	code, stdout, stderr := runTerminalCommand(t, "on")
	if code != 0 {
		t.Fatalf("terminal on exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Browser terminal access from the hub: on") {
		t.Errorf("stdout = %q, want the on confirmation", stdout)
	}
	cfg, err := clientcfg.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Terminal != clientcfg.TerminalOn || !cfg.TerminalEnabled() {
		t.Errorf("terminal setting after on = %q, want on", cfg.Terminal)
	}
	select {
	case op := <-ops:
		if op != "reload-terminal" {
			t.Errorf("service received op %q, want reload-terminal", op)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("terminal on did not notify the running service")
	}

	code, stdout, stderr = runTerminalCommand(t, "off")
	if code != 0 {
		t.Fatalf("terminal off exit = %d; stdout = %q; stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Browser terminal access from the hub: off") {
		t.Errorf("stdout = %q, want the off confirmation", stdout)
	}
	cfg, err = clientcfg.Load()
	if err != nil {
		t.Fatalf("Load after off: %v", err)
	}
	if cfg.Terminal != clientcfg.TerminalOff || cfg.TerminalEnabled() {
		t.Errorf("terminal setting after off = %q, want off", cfg.Terminal)
	}
	select {
	case op := <-ops:
		if op != "reload-terminal" {
			t.Errorf("service received op %q, want reload-terminal", op)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("terminal off did not notify the running service")
	}
}

func TestTerminalCommandRequiresClientConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	code, _, stderr := runTerminalCommand(t, "on")
	if code != 1 || !strings.Contains(stderr, "not set up") {
		t.Fatalf("terminal on without config = %d %q, want not-set-up error", code, stderr)
	}
	code, _, stderr = runTerminalCommand(t, "maybe")
	if code != 1 || !strings.Contains(stderr, "use on or off") {
		t.Fatalf("terminal maybe = %d %q, want action error", code, stderr)
	}
}

func TestDoctorShowsTerminalSetting(t *testing.T) {
	env := proxyTestEnv(t)
	if err := clientcfg.Save(clientcfg.Config{
		Hub:        "http://localhost:8800",
		Name:       "laptop",
		TokenStore: clientcfg.StoreFile,
		Terminal:   clientcfg.TerminalOn,
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	deps := doctorDeps{
		Env:      env,
		Platform: unit.Linux,
		Manager:  &fakeManager{platform: unit.Linux, active: true},
		HTTP: &http.Client{
			Timeout:   100 * time.Millisecond,
			Transport: &http.Transport{Proxy: nil},
		},
		DirectURL:           "http://127.0.0.1:1",
		ProxyProbe:          func(context.Context, string, string) error { return nil },
		ManagedSettingsPath: filepath.Join(t.TempDir(), "managed-settings.json"),
		ProjectDir:          t.TempDir(),
		LookupEnv:           isolatedLookup,
	}
	_, stdout := runDoctorCommand(t, deps)
	if !strings.Contains(stdout, "✓ terminal") || !strings.Contains(stdout, "browser terminal access from the hub is on") {
		t.Errorf("doctor output missing terminal=on information:\n%s", stdout)
	}

	if err := clientcfg.SetTerminal(false); err != nil {
		t.Fatalf("SetTerminal(false): %v", err)
	}
	_, stdout = runDoctorCommand(t, deps)
	if !strings.Contains(stdout, "✓ terminal") || !strings.Contains(stdout, "browser terminal access from the hub is off") {
		t.Errorf("doctor output missing terminal=off information:\n%s", stdout)
	}
}
