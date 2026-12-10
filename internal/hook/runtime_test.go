package hook

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

func TestRuntimeDirPathDoesNotCreate(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("runtime folder rules are defined for linux and darwin")
	}

	dir := t.TempDir()
	// Linux reads XDG_RUNTIME_DIR; macOS reads TMPDIR. Set both so the test
	// is meaningful on either platform.
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("TMPDIR", dir)

	got, err := RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}

	want := filepath.Join(dir, "crucible")
	if runtime.GOOS == "darwin" {
		want = filepath.Join(dir, "crucible-"+strconv.Itoa(os.Geteuid()))
	}
	if got != want {
		t.Errorf("RuntimeDirPath = %q, want %q", got, want)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("RuntimeDirPath created %v in %q", names, dir)
	}
}

// makePrivateRuntimeDir creates the runtime folder with mode 0700 in a private
// temp base and returns the base and the folder path.
func makePrivateRuntimeDir(t *testing.T) (base, path string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("runtime folder rules are defined for linux and darwin")
	}
	base = t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { // #nosec G302 -- private test base
		t.Fatalf("chmod base: %v", err)
	}
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)

	path, err := RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}
	return base, path
}

func TestCheckRuntimeDirAcceptsPrivateFolder(t *testing.T) {
	_, path := makePrivateRuntimeDir(t)
	if err := CheckRuntimeDir(path); err != nil {
		t.Fatalf("CheckRuntimeDir rejected a private folder: %v", err)
	}
}

func TestCheckRuntimeDirAcceptsPrivateFolderUnderInsecureParent(t *testing.T) {
	base := t.TempDir() // deliberately 0755, like a shared XDG_RUNTIME_DIR
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	path, err := RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("create runtime folder: %v", err)
	}
	if err := CheckRuntimeDir(path); err != nil {
		t.Fatalf("CheckRuntimeDir rejected a private crucible folder under a 0755 parent: %v", err)
	}
}

func TestCheckRuntimeDirRejectsWorldWritableFolder(t *testing.T) {
	_, path := makePrivateRuntimeDir(t)
	if err := os.Chmod(path, 0o777); err != nil { // #nosec G302 -- deliberately insecure for the test
		t.Fatalf("chmod: %v", err)
	}
	if err := CheckRuntimeDir(path); err == nil {
		t.Fatal("CheckRuntimeDir accepted a 0777 folder")
	}
}

func TestCheckRuntimeDirRejectsGroupReadableFolder(t *testing.T) {
	_, path := makePrivateRuntimeDir(t)
	if err := os.Chmod(path, 0o750); err != nil { // #nosec G302 -- deliberately insecure for the test
		t.Fatalf("chmod: %v", err)
	}
	if err := CheckRuntimeDir(path); err == nil {
		t.Fatal("CheckRuntimeDir accepted a 0750 folder with a group bit")
	}
}

func TestCheckRuntimeDirRejectsOtherOwner(t *testing.T) {
	_, path := makePrivateRuntimeDir(t)

	original := effectiveUID
	effectiveUID = func() int { return original() + 1 }
	t.Cleanup(func() { effectiveUID = original })

	if err := CheckRuntimeDir(path); err == nil {
		t.Fatal("CheckRuntimeDir accepted a folder owned by another uid")
	}
}

func TestCheckRuntimeDirRejectsSymlink(t *testing.T) {
	base, path := makePrivateRuntimeDir(t)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove runtime folder: %v", err)
	}
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("create real folder: %v", err)
	}
	if err := os.Symlink(realDir, path); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	if err := CheckRuntimeDir(path); err == nil {
		t.Fatal("CheckRuntimeDir accepted a symlinked runtime folder")
	}
}

func TestCheckRuntimeDirRejectsMissingFolder(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)
	path, err := RuntimeDirPath()
	if err != nil {
		t.Fatalf("RuntimeDirPath: %v", err)
	}
	if err := CheckRuntimeDir(path); err == nil {
		t.Fatal("CheckRuntimeDir accepted a missing folder")
	}
}
