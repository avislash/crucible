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
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/session"
)

func TestShouldPassThrough(t *testing.T) {
	cases := []struct {
		name      string
		harness   string
		args      []string
		stdinTTY  bool
		stdoutTTY bool
		want      bool
	}{
		{name: "interactive claude", harness: "claude", stdinTTY: true, stdoutTTY: true},
		{name: "claude print short", harness: "claude", args: []string{"-p", "hi"}, stdinTTY: true, stdoutTTY: true, want: true},
		{name: "claude print long", harness: "claude", args: []string{"--print", "hi"}, stdinTTY: true, stdoutTTY: true, want: true},
		{name: "claude print by path", harness: "/usr/bin/claude", args: []string{"--print"}, stdinTTY: true, stdoutTTY: true, want: true},
		{name: "other harness print flag", harness: "hermes", args: []string{"-p"}, stdinTTY: true, stdoutTTY: true},
		{name: "stdin not a terminal", harness: "claude", stdinTTY: false, stdoutTTY: true, want: true},
		{name: "stdout not a terminal", harness: "claude", stdinTTY: true, stdoutTTY: false, want: true},
		{name: "both not terminals", harness: "sh", stdinTTY: false, stdoutTTY: false, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldPassThrough(tc.harness, tc.args, tc.stdinTTY, tc.stdoutTTY); got != tc.want {
				t.Errorf("shouldPassThrough(%q, %v, %v, %v) = %v, want %v",
					tc.harness, tc.args, tc.stdinTTY, tc.stdoutTTY, got, tc.want)
			}
		})
	}
}

func TestSelectSession(t *testing.T) {
	metas := []session.Meta{
		{ID: "0123456789abcdef", Name: "claude"},
		{ID: "fedcba9876543210", Name: "claude-2"},
		{ID: "1111222233334444", Name: "hermes"},
	}

	t.Run("no sessions", func(t *testing.T) {
		_, err := selectSession(nil, "")
		if err == nil || err.Error() != "no running sessions" {
			t.Fatalf("selectSession = %v, want %q", err, "no running sessions")
		}
	})

	t.Run("one session", func(t *testing.T) {
		meta, err := selectSession(metas[:1], "")
		if err != nil {
			t.Fatalf("selectSession: %v", err)
		}
		if meta.ID != metas[0].ID {
			t.Errorf("selected %q, want %q", meta.ID, metas[0].ID)
		}
	})

	t.Run("several without a name", func(t *testing.T) {
		_, err := selectSession(metas, "")
		if err == nil {
			t.Fatal("selectSession accepted several sessions without a name")
		}
		for _, meta := range metas {
			if !strings.Contains(err.Error(), meta.Name) {
				t.Errorf("error %q does not list %q", err, meta.Name)
			}
		}
	})

	t.Run("exact name", func(t *testing.T) {
		meta, err := selectSession(metas, "hermes")
		if err != nil {
			t.Fatalf("selectSession: %v", err)
		}
		if meta.Name != "hermes" {
			t.Errorf("selected %q, want hermes", meta.Name)
		}
	})

	t.Run("unique ID prefix", func(t *testing.T) {
		meta, err := selectSession(metas, "fedc")
		if err != nil {
			t.Fatalf("selectSession: %v", err)
		}
		if meta.ID != "fedcba9876543210" {
			t.Errorf("selected %q, want fedcba9876543210", meta.ID)
		}
	})

	t.Run("ambiguous ID prefix", func(t *testing.T) {
		ambiguous := []session.Meta{
			{ID: "0123456789abcdef", Name: "a"},
			{ID: "0123456789abcdee", Name: "b"},
		}
		_, err := selectSession(ambiguous, "0123")
		if err == nil {
			t.Fatal("selectSession accepted an ambiguous ID prefix")
		}
		if !strings.Contains(err.Error(), "several") {
			t.Errorf("error = %q, want it to say the prefix is ambiguous", err)
		}
	})

	t.Run("unknown name", func(t *testing.T) {
		_, err := selectSession(metas, "nope")
		if err == nil {
			t.Fatal("selectSession found an unknown name")
		}
		if !strings.Contains(err.Error(), "no session named") {
			t.Errorf("error = %q, want it to say no session matched", err)
		}
	})

	t.Run("duplicate exact names", func(t *testing.T) {
		duplicates := []session.Meta{
			{ID: "0123456789abcdef", Name: "claude"},
			{ID: "fedcba9876543210", Name: "claude"},
		}
		_, err := selectSession(duplicates, "claude")
		if err == nil {
			t.Fatal("selectSession accepted duplicate names")
		}
	})
}

func TestCheckSelfAttach(t *testing.T) {
	meta := session.Meta{ID: "0123456789abcdef"}

	if err := checkSelfAttach(meta, meta.ID); err == nil || err.Error() != "cannot attach to the session you are in" {
		t.Fatalf("checkSelfAttach with our own ID = %v, want %q", err, "cannot attach to the session you are in")
	}
	if err := checkSelfAttach(meta, ""); err != nil {
		t.Errorf("checkSelfAttach with no session ID: %v", err)
	}
	if err := checkSelfAttach(meta, "fedcba9876543210"); err != nil {
		t.Errorf("checkSelfAttach with another ID: %v", err)
	}
}

func TestFormatAge(t *testing.T) {
	cases := []struct {
		age  time.Duration
		want string
	}{
		{age: 0, want: "0s"},
		{age: 45 * time.Second, want: "45s"},
		{age: 59 * time.Second, want: "59s"},
		{age: time.Minute, want: "1m"},
		{age: 12 * time.Minute, want: "12m"},
		{age: time.Hour, want: "1h"},
		{age: 2 * time.Hour, want: "2h"},
		{age: 24 * time.Hour, want: "1d"},
		{age: 3*24*time.Hour + 5*time.Hour, want: "3d"},
		{age: -time.Minute, want: "0s"},
	}
	for _, tc := range cases {
		if got := formatAge(tc.age); got != tc.want {
			t.Errorf("formatAge(%v) = %q, want %q", tc.age, got, tc.want)
		}
	}
}

func TestReadSpecRejectsOversizedInput(t *testing.T) {
	big := strings.NewReader(strings.Repeat("x", maxSpecSize+1))
	if _, err := readSpec(big); err == nil {
		t.Fatal("readSpec accepted an oversized spec")
	}
}

func TestReadSpecAcceptsTrailingNewline(t *testing.T) {
	want := session.Spec{ID: "0123456789abcdef", Name: "x", Argv: []string{"sh"}}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	got, err := readSpec(bytes.NewReader(append(data, '\n')))
	if err != nil {
		t.Fatalf("readSpec: %v", err)
	}
	if got.ID != want.ID || got.Name != want.Name || len(got.Argv) != 1 || got.Argv[0] != "sh" {
		t.Errorf("readSpec = %+v, want %+v", got, want)
	}
}

func TestExitError(t *testing.T) {
	var err error = &ExitError{Code: 7}
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("ExitError does not carry its code: %v", err)
	}
}

func TestRunHelpFlags(t *testing.T) {
	for _, flag := range []string{"--help", "-h"} {
		t.Run(flag, func(t *testing.T) {
			code, stdout, stderr := run("run", flag)
			if code != 0 {
				t.Fatalf("Execute(run %s) = %d, want 0; stderr = %q", flag, code, stderr)
			}
			if stderr != "" {
				t.Errorf("stderr = %q, want empty", stderr)
			}
			if !strings.Contains(stdout, "Run a harness") {
				t.Errorf("stdout = %q, want the run command help", stdout)
			}
		})
	}
}

func TestExecHarnessReportsExecFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-binary")
	// A file with the executable bit set but no recognizable format makes
	// exec.LookPath succeed and syscall.Exec fail with ENOEXEC.
	if err := os.WriteFile(path, []byte("not an executable format\n"), 0o755); err != nil { // #nosec G306 -- test fixture must be executable
		t.Fatalf("write fixture: %v", err)
	}

	var errOut bytes.Buffer
	err := execHarness(path, []string{path}, &errOut)

	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("execHarness error = %v, want an ExitError", err)
	}
	if exitErr.Code != 126 {
		t.Errorf("exit code = %d, want 126", exitErr.Code)
	}
	if !strings.HasPrefix(errOut.String(), "crucible: "+path+": ") {
		t.Errorf("stderr = %q, want it to start with %q", errOut.String(), "crucible: "+path+": ")
	}
}

func TestSendLatestSizeCoalesces(t *testing.T) {
	ch := make(chan session.Size, 1)
	ch <- session.Size{Cols: 10, Rows: 10}

	sendLatestSize(ch, session.Size{Cols: 20, Rows: 20})

	select {
	case got := <-ch:
		if got != (session.Size{Cols: 20, Rows: 20}) {
			t.Errorf("size in channel = %+v, want the newest 20x20", got)
		}
	default:
		t.Fatal("sendLatestSize left the channel empty")
	}

	// An empty channel is filled without blocking.
	sendLatestSize(ch, session.Size{Cols: 30, Rows: 30})
	select {
	case got := <-ch:
		if got != (session.Size{Cols: 30, Rows: 30}) {
			t.Errorf("size in channel = %+v, want 30x30", got)
		}
	default:
		t.Fatal("sendLatestSize did not send into an empty channel")
	}
}

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"claude":          "claude",
		"a b":             "a b",
		"a\nb":            "a?b",
		"tab\there":       "tab?here",
		"\x1b[31mred":     "?[31mred",
		"zero\u200bwidth": "zero?width",
		"nul\x00byte":     "nul?byte",
	}
	for in, want := range cases {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadUmaskRestores(t *testing.T) {
	before := syscall.Umask(0)
	_ = syscall.Umask(before)

	got := readUmask()

	after := syscall.Umask(0)
	_ = syscall.Umask(after)
	if got != before {
		t.Errorf("readUmask = %04o, want the current umask %04o", got, before)
	}
	if after != before {
		t.Errorf("umask changed to %04o, want it restored to %04o", after, before)
	}
}

func TestTerminalResetSequence(t *testing.T) {
	plain := terminalResetSequence(0, false)
	if !strings.HasPrefix(plain, "\x18") {
		t.Errorf("reset %q does not start with CAN", plain)
	}
	if !strings.HasSuffix(plain, "\x1b>") {
		t.Errorf("reset %q does not end with the keypad normal sequence", plain)
	}
	for _, want := range []string{
		"?1000l", "?1002l", "?1003l", "?1006l", "?1004l", "?2004l",
		"?1005l", "?1015l", "?1016l", "?2026l", "?1l", "?7h",
		"[>4m", "[0m", "?25h",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("reset %q does not contain %q", plain, want)
		}
	}
	regionReset := "\x1b7\x1b[r\x1b8"
	if !strings.Contains(plain, regionReset) {
		t.Errorf("reset %q does not restore the full-screen scroll region", plain)
	}
	if regionAt, modesAt := strings.Index(plain, regionReset), strings.Index(plain, "\x1b[?1000l"); regionAt > modesAt {
		t.Errorf("reset %q restores the scroll region after the mode resets", plain)
	}
	if strings.Contains(plain, "[<u") {
		t.Errorf("reset %q pops kitty flags that were never pushed", plain)
	}
	for _, mode := range []int{47, 1047, 1049} {
		got := terminalResetSequence(mode, false)
		want := fmt.Sprintf("?%dl", mode)
		if !strings.Contains(got, want) {
			t.Errorf("reset for alt mode %d = %q, want it to contain %q", mode, got, want)
		}
		// The region reset comes after leaving the alternate screen and before
		// the mode resets.
		altAt := strings.Index(got, fmt.Sprintf("\x1b[?%dl", mode))
		regionAt := strings.Index(got, regionReset)
		modesAt := strings.Index(got, "\x1b[?1000l")
		if altAt < 0 || regionAt < altAt || modesAt < 0 || regionAt > modesAt {
			t.Errorf("reset for alt mode %d = %q has the scroll-region reset in the wrong place", mode, got)
		}
	}
	for _, mode := range []int{0, 47, 1047, 1049} {
		got := terminalResetSequence(mode, true)
		if !strings.Contains(got, "\x1b[<u") {
			t.Errorf("reset for alt mode %d = %q, want it to pop kitty flags", mode, got)
		}
	}
}

func TestConnectionEnded(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"eof", io.EOF, true},
		{"unexpected eof", io.ErrUnexpectedEOF, true},
		{"connection reset", fmt.Errorf("read: %w", syscall.ECONNRESET), true},
		{"other", errors.New("boom"), false},
	}
	for _, tc := range cases {
		if got := connectionEnded(tc.err); got != tc.want {
			t.Errorf("connectionEnded(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCheckUTF8(t *testing.T) {
	if err := checkUTF8([]string{"sh", "-c", "echo é"}, []string{"A=é"}, "/tmp/é"); err != nil {
		t.Errorf("checkUTF8 rejected valid UTF-8: %v", err)
	}
	if err := checkUTF8([]string{"sh", "\xff"}, nil, "/tmp"); err == nil {
		t.Error("checkUTF8 accepted an invalid argument")
	}
	if err := checkUTF8([]string{"sh"}, []string{"A=\xff"}, "/tmp"); err == nil {
		t.Error("checkUTF8 accepted an invalid environment entry")
	}
	if err := checkUTF8([]string{"sh"}, nil, "/tmp/\xff"); err == nil {
		t.Error("checkUTF8 accepted an invalid folder")
	}
}

func TestSessionSocketAlive(t *testing.T) {
	dir := t.TempDir()
	if sessionSocketAlive(filepath.Join(dir, "missing.sock")) {
		t.Error("sessionSocketAlive reported a missing socket as alive")
	}

	path := filepath.Join(dir, "live.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	if !sessionSocketAlive(path) {
		t.Error("sessionSocketAlive reported a listening socket as dead")
	}
}

func TestStartHostedSessionDialFailureIsUnreachable(t *testing.T) {
	dir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	_, err = startHostedSession(filepath.Join(dir, "missing.sock"), dir, []string{"sh"}, session.Size{Cols: 80, Rows: 24})
	if !errors.Is(err, errServiceUnreachable) {
		t.Fatalf("startHostedSession error = %v, want errServiceUnreachable", err)
	}
}

func TestStartHostedSessionConnectedFailureIsNotUnreachable(t *testing.T) {
	dir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "service.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		// Accept the connection, then close it without answering: the client
		// cannot know whether a holder was started.
		_ = conn.Close()
	}()

	_, err = startHostedSession(sockPath, dir, []string{"sh"}, session.Size{Cols: 80, Rows: 24})
	if err == nil {
		t.Fatal("startHostedSession accepted a closed connection")
	}
	if errors.Is(err, errServiceUnreachable) {
		t.Fatalf("startHostedSession error = %v, want a non-unreachable error", err)
	}
}

func TestStartHostedSessionIncompleteResponseIsNotUnreachable(t *testing.T) {
	dir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "service.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		// Drain the request and answer with JSON that has no session.
		buf := make([]byte, 4096)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte("{}\n"))
	}()

	_, err = startHostedSession(sockPath, dir, []string{"sh"}, session.Size{Cols: 80, Rows: 24})
	if err == nil {
		t.Fatal("startHostedSession accepted an incomplete response")
	}
	if errors.Is(err, errServiceUnreachable) {
		t.Fatalf("startHostedSession error = %v, want a non-unreachable error", err)
	}
}
