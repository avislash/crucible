package session

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNewID(t *testing.T) {
	first, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	if len(first) != 16 {
		t.Fatalf("NewID returned %q, want 16 characters", first)
	}
	if !validID(first) {
		t.Fatalf("NewID returned %q, want lowercase hex", first)
	}

	second, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	if first == second {
		t.Fatalf("NewID returned the same ID twice: %q", first)
	}
}

func TestSocketPath(t *testing.T) {
	got := SocketPath("/run/crucible", "0123456789abcdef")
	want := filepath.Join("/run/crucible", "sessions", "0123456789abcdef.sock")
	if got != want {
		t.Errorf("SocketPath = %q, want %q", got, want)
	}
}

func TestRuntimeDir(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runtime folder layout")
	}

	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", base)

	dir, err := RuntimeDir()
	if err != nil {
		t.Fatalf("RuntimeDir: %v", err)
	}
	if want := filepath.Join(base, "crucible"); dir != want {
		t.Fatalf("RuntimeDir = %q, want %q", dir, want)
	}
	for _, path := range []string{dir, filepath.Join(dir, "sessions")} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Errorf("%s has mode %04o, want 0700", path, perm)
		}
	}

	again, err := RuntimeDir()
	if err != nil {
		t.Fatalf("second RuntimeDir: %v", err)
	}
	if again != dir {
		t.Errorf("second RuntimeDir = %q, want %q", again, dir)
	}
}

func TestEnsureRuntimeDirValidation(t *testing.T) {
	base := t.TempDir()

	fresh := filepath.Join(base, "fresh")
	if err := ensureRuntimeDir(fresh); err != nil {
		t.Fatalf("ensureRuntimeDir(fresh): %v", err)
	}
	fi, err := os.Stat(fresh)
	if err != nil {
		t.Fatalf("stat %s: %v", fresh, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Errorf("fresh folder has mode %04o, want 0700", perm)
	}
	if err := ensureRuntimeDir(fresh); err != nil {
		t.Errorf("ensureRuntimeDir on existing private folder: %v", err)
	}

	badMode := filepath.Join(base, "bad-mode")
	if err := os.Mkdir(badMode, 0o755); err != nil { // #nosec G301 -- deliberately insecure, to test refusal
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(badMode, 0o755); err != nil { // #nosec G302 -- deliberately insecure, to test refusal
		t.Fatalf("chmod: %v", err)
	}
	if err := ensureRuntimeDir(badMode); err == nil {
		t.Error("ensureRuntimeDir accepted a folder with group/other bits")
	}

	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := ensureRuntimeDir(link); err == nil {
		t.Error("ensureRuntimeDir accepted a symlink")
	}

	regular := filepath.Join(base, "regular")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if err := ensureRuntimeDir(regular); err == nil {
		t.Error("ensureRuntimeDir accepted a regular file")
	}

	if os.Geteuid() == 0 {
		owned := filepath.Join(base, "owned")
		if err := os.Mkdir(owned, 0o700); err != nil {
			t.Fatalf("mkdir owned: %v", err)
		}
		if err := os.Chown(owned, 65534, 65534); err != nil {
			t.Fatalf("chown: %v", err)
		}
		if err := ensureRuntimeDir(owned); err == nil {
			t.Error("ensureRuntimeDir accepted a folder owned by another uid")
		}
	}
}

func TestListEmptyRuntimeDir(t *testing.T) {
	metas, err := List(t.TempDir())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 0 {
		t.Errorf("List returned %d sessions, want 0", len(metas))
	}
}

func TestListLiveSession(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	metas, err := List(h.runtimeDir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 1 {
		t.Fatalf("List returned %d sessions, want 1", len(metas))
	}
	meta := metas[0]
	if meta.ID != spec.ID {
		t.Errorf("ID = %q, want %q", meta.ID, spec.ID)
	}
	if meta.Name != spec.Name {
		t.Errorf("Name = %q, want %q", meta.Name, spec.Name)
	}
	if len(meta.Argv) == 0 || meta.Argv[0] != spec.Argv[0] {
		t.Errorf("Argv = %v, want it to start with %q", meta.Argv, spec.Argv[0])
	}
	if meta.Dir != spec.Dir {
		t.Errorf("Dir = %q, want %q", meta.Dir, spec.Dir)
	}
	if meta.HolderPID <= 0 {
		t.Errorf("HolderPID = %d, want a positive PID", meta.HolderPID)
	}
	if meta.HarnessPID <= 0 {
		t.Errorf("HarnessPID = %d, want a positive PID", meta.HarnessPID)
	}
	if meta.Started.IsZero() {
		t.Error("Started is zero")
	}

	h.cancel()
	if res := h.wait(t, 15*time.Second); res.err != nil {
		t.Fatalf("Host error: %v", res.err)
	}

	metas, err = List(h.runtimeDir)
	if err != nil {
		t.Fatalf("List after exit: %v", err)
	}
	if len(metas) != 0 {
		t.Errorf("List after exit returned %d sessions, want 0", len(metas))
	}
}

func TestListRemovesDeadEntriesAndTheirSockets(t *testing.T) {
	runtimeDir, sessionsDir := newSessionsDir(t)

	dead := Meta{
		ID:        "0123456789abcdef",
		Name:      "dead",
		Started:   time.Now().Add(-time.Hour),
		HolderPID: 1 << 30,
	}
	deadJSON := writeMetaFile(t, sessionsDir, dead)
	deadSock := writeSockFile(t, sessionsDir, dead.ID)

	invalidPath := filepath.Join(sessionsDir, "invalid.json")
	if err := os.WriteFile(invalidPath, []byte("not json"), 0o600); err != nil {
		t.Fatalf("write invalid meta: %v", err)
	}

	metas, err := List(runtimeDir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 0 {
		t.Fatalf("List = %v, want no live sessions", metas)
	}

	for _, path := range []string{deadJSON, deadSock} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was not removed (stat error: %v)", path, err)
		}
	}
	if _, err := os.Stat(invalidPath); err != nil {
		t.Errorf("invalid metadata file should be skipped, not removed: %v", err)
	}
}

func TestListSkipsEntriesWhoseSocketIsMissing(t *testing.T) {
	runtimeDir, sessionsDir := newSessionsDir(t)

	orphan := Meta{
		ID:        "fedcba9876543210",
		Name:      "orphan",
		Started:   time.Now(),
		HolderPID: os.Getpid(),
	}
	orphanJSON := writeMetaFile(t, sessionsDir, orphan)

	live := Meta{
		ID:        "1111222233334444",
		Name:      "live",
		Started:   time.Now().Add(-time.Minute),
		HolderPID: os.Getpid(),
	}
	liveJSON := writeMetaFile(t, sessionsDir, live)
	liveSock := writeSockFile(t, sessionsDir, live.ID)

	metas, err := List(runtimeDir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 1 || metas[0].ID != live.ID {
		t.Fatalf("List = %v, want only the entry with a socket %q", metas, live.ID)
	}

	if _, err := os.Stat(orphanJSON); err != nil {
		t.Errorf("metadata for an entry without a socket should be left in place: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionsDir, orphan.ID+".sock")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("List should not create a missing socket (stat error: %v)", err)
	}
	if _, err := os.Stat(liveJSON); err != nil {
		t.Errorf("live metadata was removed: %v", err)
	}
	if _, err := os.Stat(liveSock); err != nil {
		t.Errorf("live socket was removed: %v", err)
	}
}

func newSessionsDir(t *testing.T) (runtimeDir, sessionsDir string) {
	t.Helper()
	runtimeDir = filepath.Join(t.TempDir(), "runtime")
	sessionsDir = filepath.Join(runtimeDir, sessionsDirName)
	if err := ensureRuntimeDir(runtimeDir); err != nil {
		t.Fatalf("ensure runtime dir: %v", err)
	}
	if err := ensureRuntimeDir(sessionsDir); err != nil {
		t.Fatalf("ensure sessions dir: %v", err)
	}
	return runtimeDir, sessionsDir
}

func writeMetaFile(t *testing.T, sessionsDir string, meta Meta) string {
	t.Helper()
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	path := filepath.Join(sessionsDir, meta.ID+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	return path
}

func writeSockFile(t *testing.T, sessionsDir, id string) string {
	t.Helper()
	path := filepath.Join(sessionsDir, id+".sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write socket placeholder: %v", err)
	}
	return path
}

func TestValidID(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{"0123456789abcdef", true},
		{"0123456789ABCDEF", false},
		{"0123456789abcde", false},
		{"0123456789abcdef0", false},
		{"../0123456789ab", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := validID(tc.id); got != tc.want {
			t.Errorf("validID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

func TestHostRejectsInvalidID(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	spec.ID = "../../escape"
	if _, err := Host(t.Context(), t.TempDir(), spec); err == nil {
		t.Fatal("Host accepted an invalid ID")
	}
}

func TestListenUnixReplacesStaleSocket(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")
	if err := ensureRuntimeDir(dir); err != nil {
		t.Fatalf("ensure runtime dir: %v", err)
	}
	path := filepath.Join(dir, "stale.sock")

	// Leave a socket file behind without a listener.
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatalf("close stale socket: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stale socket was not left behind: %v", err)
	}

	ln, err := listenUnix(path)
	if err != nil {
		t.Fatalf("listenUnix over stale socket: %v", err)
	}
	defer func() { _ = ln.Close() }()

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat fresh socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket has mode %04o, want 0600", perm)
	}
}

func TestListenUnixRefusesLiveSocket(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")
	if err := ensureRuntimeDir(dir); err != nil {
		t.Fatalf("ensure runtime dir: %v", err)
	}
	path := filepath.Join(dir, "live.sock")

	ln, err := listenUnix(path)
	if err != nil {
		t.Fatalf("listenUnix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	if _, err := listenUnix(path); err == nil {
		t.Fatal("listenUnix accepted a path with a live listener")
	}
}

func TestHostRefusesDuplicateSession(t *testing.T) {
	spec := harnessSpec(t, "echo", Size{Cols: 80, Rows: 24})
	h := startHost(t, spec)

	if _, err := Host(t.Context(), h.runtimeDir, spec); err == nil {
		t.Fatal("Host started a second holder on a live socket")
	}
}

func TestResolveExecutable(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil { // #nosec G301 -- test fixture directory
		t.Fatalf("mkdir bin: %v", err)
	}
	exe := filepath.Join(binDir, "harness")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil { // #nosec G306 -- test fixture must be executable
		t.Fatalf("write harness: %v", err)
	}

	spec := Spec{
		Argv: []string{"harness"},
		Dir:  dir,
		Env:  []string{"PATH=bin"},
	}
	got, err := resolveExecutable(spec)
	if err != nil {
		t.Fatalf("resolveExecutable through PATH: %v", err)
	}
	if got != exe {
		t.Errorf("resolveExecutable = %q, want %q", got, exe)
	}

	spec.Argv = []string{"bin/harness"}
	spec.Env = nil
	got, err = resolveExecutable(spec)
	if err != nil {
		t.Fatalf("resolveExecutable with a relative path: %v", err)
	}
	if got != exe {
		t.Errorf("resolveExecutable = %q, want %q", got, exe)
	}

	spec.Argv = []string{"missing"}
	if _, err := resolveExecutable(spec); err == nil {
		t.Error("resolveExecutable found a missing executable")
	}
}

func TestHarnessEnvOverridesSessionID(t *testing.T) {
	spec := Spec{
		ID:  "0123456789abcdef",
		Env: []string{"PATH=/bin", "CRUCIBLE_SESSION_ID=inherited", "HOME=/home/x"},
	}
	env := harnessEnv(spec)

	var got []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "CRUCIBLE_SESSION_ID=") {
			got = append(got, kv)
		}
	}
	if len(got) != 1 || got[0] != "CRUCIBLE_SESSION_ID="+spec.ID {
		t.Errorf("CRUCIBLE_SESSION_ID entries = %v, want exactly one with the spec ID", got)
	}
}
