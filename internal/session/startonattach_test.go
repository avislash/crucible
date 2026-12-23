package session

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shortRuntimeDir returns a fresh runtime folder with a short path, so tests do
// not push a session socket path over the Unix limit. It uses /tmp explicitly:
// os.TempDir follows TMPDIR, which on macOS is a long path.
func shortRuntimeDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cr")
	if err != nil {
		dir, err = os.MkdirTemp("", "cr")
	}
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func readMetaFile(t *testing.T, path string) Meta {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test fixture path
	if err != nil {
		t.Fatalf("read metadata %s: %v", path, err)
	}
	var meta Meta
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("decode metadata %s: %v", path, err)
	}
	return meta
}

// TestStartOnAttachFastExit runs the review's reproduction 20 times: a harness
// that prints and exits immediately must still deliver its output and exit
// code to the view that started it.
func TestStartOnAttachFastExit(t *testing.T) {
	for run := 0; run < 20; run++ {
		id, err := NewID()
		if err != nil {
			t.Fatalf("run %d: NewID: %v", run, err)
		}
		spec := Spec{
			ID:            id,
			Name:          "sh",
			Argv:          []string{"sh", "-c", "echo out; exit 7"},
			Dir:           t.TempDir(),
			Env:           os.Environ(),
			Size:          Size{Cols: 80, Rows: 24},
			ReplayBytes:   64 << 10,
			StartOnAttach: true,
		}
		runtimeDir := shortRuntimeDir(t)
		h := startHostIn(t, runtimeDir, spec)

		// No harness exists before the first hello.
		meta := readMetaFile(t, metaPath(runtimeDir, id))
		if meta.HarnessPID != 0 {
			t.Fatalf("run %d: HarnessPID = %d before attach, want 0", run, meta.HarnessPID)
		}

		v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
		res := v.wait(t, 10*time.Second)
		if res.err != nil {
			t.Fatalf("run %d: Attach error: %v", run, res.err)
		}
		if res.code != 7 {
			t.Errorf("run %d: Attach exit code = %d, want 7", run, res.code)
		}
		if !strings.Contains(v.out.String(), "out") {
			t.Errorf("run %d: output does not contain %q:\n%s", run, "out", v.out.String())
		}

		hostRes := h.wait(t, 10*time.Second)
		if hostRes.err != nil {
			t.Fatalf("run %d: Host error: %v", run, hostRes.err)
		}
		if hostRes.code != 7 {
			t.Errorf("run %d: Host exit code = %d, want 7", run, hostRes.code)
		}
	}
}

// TestStartOnAttachDoesNotStartHarnessEarly checks that nothing runs until a
// view sends its hello.
func TestStartOnAttachDoesNotStartHarnessEarly(t *testing.T) {
	runtimeDir := shortRuntimeDir(t)
	marker := filepath.Join(t.TempDir(), "started")
	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	spec := Spec{
		ID:            id,
		Name:          "sh",
		Argv:          []string{"sh", "-c", "touch " + marker + "; sleep 5"},
		Dir:           t.TempDir(),
		Env:           os.Environ(),
		Size:          Size{Cols: 80, Rows: 24},
		ReplayBytes:   64 << 10,
		StartOnAttach: true,
	}
	startHostIn(t, runtimeDir, spec)

	time.Sleep(200 * time.Millisecond)
	if _, statErr := os.Stat(marker); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("harness ran before the first hello (marker stat error: %v)", statErr)
	}
}

// TestStartOnAttachReportsStartFailure checks that a harness that cannot start
// closes the view and makes Host return the error instead of hanging.
func TestStartOnAttachReportsStartFailure(t *testing.T) {
	runtimeDir := shortRuntimeDir(t)
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	spec.Dir = filepath.Join(t.TempDir(), "missing")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan hostResult, 1)
	go func() {
		code, err := Host(ctx, runtimeDir, spec)
		done <- hostResult{code: code, err: err}
	}()
	waitForPath(t, metaPath(runtimeDir, spec.ID))

	v := startAttach(t, SocketPath(runtimeDir, spec.ID), Size{Cols: 80, Rows: 24}, nil)
	res := v.wait(t, testTimeout)
	var startErr *StartError
	if !errors.As(res.err, &startErr) {
		t.Errorf("Attach error = %v, want a *StartError", res.err)
	} else {
		if startErr.Code != 1 {
			t.Errorf("StartError.Code = %d, want 1 for a chdir failure", startErr.Code)
		}
		if !strings.Contains(startErr.Message, "start harness") {
			t.Errorf("StartError.Message = %q, want it to mention starting the harness", startErr.Message)
		}
	}

	select {
	case res := <-done:
		if res.err == nil {
			t.Fatal("Host succeeded although the harness could not start")
		}
		if !strings.Contains(res.err.Error(), "start harness") {
			t.Errorf("Host error = %q, want it to mention starting the harness", res.err)
		}
	case <-time.After(testTimeout):
		t.Fatal("Host did not return after the harness failed to start")
	}
}

// TestStartOnAttachBadInterpreterReports126 checks that a script whose shebang
// interpreter is missing reports exit code 126 to the first view: the file
// exists but cannot be executed.
func TestStartOnAttachBadInterpreterReports126(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "bad-interp")
	if err := os.WriteFile(script, []byte("#!/nonexistent/interp\n"), 0o755); err != nil { // #nosec G306 -- test fixture must be executable
		t.Fatalf("write script: %v", err)
	}

	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	spec := Spec{
		ID:            id,
		Name:          "bad-interp",
		Argv:          []string{script},
		Dir:           dir,
		Env:           os.Environ(),
		Size:          Size{Cols: 80, Rows: 24},
		ReplayBytes:   64 << 10,
		StartOnAttach: true,
	}
	runtimeDir := shortRuntimeDir(t)
	h := startHostIn(t, runtimeDir, spec)

	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	res := v.wait(t, testTimeout)
	var startErr *StartError
	if !errors.As(res.err, &startErr) {
		t.Fatalf("Attach error = %v, want a *StartError", res.err)
	}
	if startErr.Code != 126 {
		t.Errorf("StartError.Code = %d, want 126", startErr.Code)
	}
	if startErr.Message == "" {
		t.Error("StartError.Message is empty")
	}

	if hostRes := h.wait(t, testTimeout); hostRes.err == nil {
		t.Error("Host succeeded although the harness could not start")
	}
}

// TestStartOnAttachStartsAtFirstViewSize checks that the harness starts at the
// first view's size and that no redraw nudge follows for that view.
func TestStartOnAttachStartsAtFirstViewSize(t *testing.T) {
	spec := harnessSpec(t, "size", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true
	h := startHostIn(t, shortRuntimeDir(t), spec)

	v := startAttach(t, h.sockPath, Size{Cols: 120, Rows: 40}, nil)
	v.out.waitFor(t, "SIZE 120 40", testTimeout)

	// A redraw nudge would print a second SIZE line at cols-1.
	time.Sleep(defaultRedrawDelay + 50*time.Millisecond)
	if got := strings.Count(v.out.String(), "SIZE "); got != 1 {
		t.Errorf("saw %d SIZE lines, want 1 (no redraw nudge):\n%s", got, v.out.String())
	}
}

// TestStartOnAttachTimesOutWithoutView checks that a session with no view is
// cleaned up and reported as an error.
func TestStartOnAttachTimesOutWithoutView(t *testing.T) {
	old := startOnAttachTimeout
	startOnAttachTimeout = 150 * time.Millisecond
	t.Cleanup(func() { startOnAttachTimeout = old })

	runtimeDir := shortRuntimeDir(t)
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.StartOnAttach = true

	code, err := Host(context.Background(), runtimeDir, spec)
	if err == nil {
		t.Fatal("Host succeeded without a view")
	}
	if code != 0 {
		t.Errorf("Host exit code = %d, want 0", code)
	}
	if !strings.Contains(err.Error(), "no view attached") {
		t.Errorf("Host error = %q, want it to mention the missing view", err)
	}

	for _, path := range []string{SocketPath(runtimeDir, spec.ID), metaPath(runtimeDir, spec.ID)} {
		if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("%s still exists after the timeout (stat error: %v)", path, statErr)
		}
	}
}

// TestHostAppliesUmask checks that the harness sees the caller's umask rather
// than the holder's.
func TestHostAppliesUmask(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "harness-file")
	mask := uint32(0o077)
	spec := harnessSpec(t, "umask", Size{Cols: 80, Rows: 24}, "CRUCIBLE_TEST_UMASK_FILE="+file)
	spec.Umask = &mask

	h := startHostIn(t, shortRuntimeDir(t), spec)
	v := startAttach(t, h.sockPath, Size{Cols: 80, Rows: 24}, nil)
	v.out.waitFor(t, "READY", testTimeout)
	v.in.send(t, "\n")

	res := v.wait(t, 10*time.Second)
	if res.err != nil {
		t.Fatalf("Attach error: %v", res.err)
	}
	if res.code != 0 {
		t.Errorf("Attach exit code = %d, want 0", res.code)
	}

	fi, err := os.Stat(file)
	if err != nil {
		t.Fatalf("stat %s: %v", file, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("harness file mode = %04o, want 0600 (0666 &^ 077)", perm)
	}
}
