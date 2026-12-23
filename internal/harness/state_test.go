package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestEnvPaths(t *testing.T) {
	home := t.TempDir()
	env := Env{Home: home}
	if got, want := env.ConfigDir(), filepath.Join(home, ".config", "crucible"); got != want {
		t.Errorf("ConfigDir = %q, want %q", got, want)
	}
	if got, want := env.StatePath(), filepath.Join(home, ".config", "crucible", "harnesses.json"); got != want {
		t.Errorf("StatePath = %q, want %q", got, want)
	}
	if got, want := env.BackupDir(), filepath.Join(home, ".config", "crucible", "backups"); got != want {
		t.Errorf("BackupDir = %q, want %q", got, want)
	}

	xdg := t.TempDir()
	env = Env{Home: home, ConfigHome: xdg}
	if got, want := env.ConfigDir(), filepath.Join(xdg, "crucible"); got != want {
		t.Errorf("ConfigDir with XDG = %q, want %q", got, want)
	}
}

func TestLoadStateMissingIsEmpty(t *testing.T) {
	env := testEnv(t)
	st, err := LoadState(env)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if st.Version != StateVersion {
		t.Errorf("Version = %d, want %d", st.Version, StateVersion)
	}
	if len(st.Harnesses) != 0 {
		t.Errorf("Harnesses = %v, want empty", st.Harnesses)
	}
}

func TestSaveStateModesWithUmaskZero(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)

	env := testEnv(t)
	st := newState()
	st.PutRecord("claude", Record{Targets: map[string]*Target{
		"/tmp/settings.json": {
			Path:          "/tmp/settings.json",
			ExistedBefore: true,
			AfterSHA256:   "abc",
			Answers:       Answers{Hooks: true},
			At:            time.Now().UTC(),
		},
	}})
	if err := SaveState(env, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	assertPerm(t, env.ConfigDir(), 0o700)
	assertPerm(t, env.StatePath(), 0o600)

	data, err := os.ReadFile(env.StatePath())
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var got State
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if got.Version != StateVersion {
		t.Errorf("saved Version = %d, want %d", got.Version, StateVersion)
	}
	if got.Harnesses["claude"] == nil || got.Harnesses["claude"].Targets["/tmp/settings.json"] == nil {
		t.Errorf("saved state lost the target: %+v", got)
	}
}

// TestSaveStateLeavesReadOnlyStateDir checks that a state folder the user made
// read-only is not silently set back to 0700. The save may fail, but the mode
// must stay as the user left it.
func TestSaveStateLeavesReadOnlyStateDir(t *testing.T) {
	env := testEnv(t)
	if err := os.MkdirAll(env.ConfigDir(), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(env.ConfigDir(), 0o500); err != nil { //nolint:gosec // The test deliberately makes the folder read-only.
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(env.ConfigDir(), 0o700) }) //nolint:gosec // Restore the folder so TempDir cleanup can remove it.

	_ = SaveState(env, newState())

	assertPerm(t, env.ConfigDir(), 0o500)
}

func TestLoadStateRejectsUnknownVersion(t *testing.T) {
	env := testEnv(t)
	if err := os.MkdirAll(env.ConfigDir(), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(env.StatePath(), []byte(`{"version":2,"harnesses":{}}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := LoadState(env); err == nil {
		t.Fatal("LoadState accepted an unknown version")
	}
}

func TestStatePutAndDeleteTarget(t *testing.T) {
	st := newState()
	st.PutRecord("claude", Record{Targets: map[string]*Target{
		"/a": {Path: "/a", AfterSHA256: "1"},
	}})
	st.PutRecord("claude", Record{Targets: map[string]*Target{
		"/b": {Path: "/b", AfterSHA256: "2"},
	}})
	if got := st.Target("claude", "/a"); got == nil {
		t.Error("target /a was lost when /b was added")
	}
	if got := st.Target("claude", "/b"); got == nil {
		t.Error("target /b is missing")
	}

	st.DeleteTarget("claude", "/a")
	if got := st.Target("claude", "/a"); got != nil {
		t.Error("target /a was not deleted")
	}
	st.DeleteTarget("claude", "/b")
	if _, ok := st.Harnesses["claude"]; ok {
		t.Error("the empty claude record was not removed")
	}
}

func writeRawState(t *testing.T, env Env, data string) {
	t.Helper()
	if err := os.MkdirAll(env.ConfigDir(), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(env.StatePath(), []byte(data), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
}

func TestEnvValidate(t *testing.T) {
	tests := []struct {
		name    string
		env     Env
		wantErr bool
	}{
		{"empty home", Env{}, true},
		{"relative home", Env{Home: "relative"}, true},
		{"absolute home", Env{Home: "/home/user"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.env.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestConfigDirIgnoresRelativeXDG(t *testing.T) {
	env := Env{Home: "/home/user", ConfigHome: "relative-xdg"}
	if got, want := env.ConfigDir(), "/home/user/.config/crucible"; got != want {
		t.Errorf("ConfigDir = %q, want %q", got, want)
	}
	env.ConfigHome = "/abs/xdg"
	if got, want := env.ConfigDir(), "/abs/xdg/crucible"; got != want {
		t.Errorf("ConfigDir = %q, want %q", got, want)
	}
}

func TestLoadStateNullEntries(t *testing.T) {
	env := testEnv(t)
	writeRawState(t, env, `{"version":1,"harnesses":{"claude":null,"other":{"targets":{"/x":null}}}}`)

	st, err := LoadState(env)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if _, ok := st.Harnesses["claude"]; ok {
		t.Error("LoadState kept a null harness record")
	}
	rec := st.Harnesses["other"]
	if rec == nil {
		t.Fatal("LoadState dropped the non-null record")
	}
	if _, ok := rec.Targets["/x"]; ok {
		t.Error("LoadState kept a null target")
	}
}

func TestLoadStateBadShapes(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{"harnesses array", `{"version":1,"harnesses":[]}`},
		{"targets array", `{"version":1,"harnesses":{"claude":{"targets":[]}}}`},
		{"target string", `{"version":1,"harnesses":{"claude":{"targets":{"/x":"nope"}}}}`},
		{"version string", `{"version":"1","harnesses":{}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testEnv(t)
			writeRawState(t, env, tt.data)
			_, err := LoadState(env)
			if err == nil {
				t.Fatal("LoadState accepted a malformed state file")
			}
			if !strings.Contains(err.Error(), env.StatePath()) {
				t.Errorf("error = %q, want it to name %s", err, env.StatePath())
			}
		})
	}
}

func TestPutRecordSkipsNilTargets(t *testing.T) {
	st := newState()
	st.PutRecord("claude", Record{Targets: map[string]*Target{
		"/nil": nil,
		"/ok":  {Path: "/ok", AfterSHA256: "1"},
	}})
	if _, ok := st.Harnesses["claude"].Targets["/nil"]; ok {
		t.Error("PutRecord saved a nil target")
	}
	if st.Target("claude", "/ok") == nil {
		t.Error("PutRecord dropped the non-nil target")
	}
}

func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("mode of %s = %04o, want %04o", path, got, want)
	}
}
