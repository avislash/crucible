package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsureRuntimeDirRequiresExistingParent checks that the folder is created
// with os.Mkdir rather than MkdirAll: a missing parent is an error.
func TestEnsureRuntimeDirRequiresExistingParent(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "missing", "runtime")
	if err := ensureRuntimeDir(path); err == nil {
		t.Fatal("ensureRuntimeDir created missing parent folders")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("path exists after the failed create (stat error: %v)", err)
	}
}

func TestListenUnixRejectsOverlongPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")
	if err := ensureRuntimeDir(dir); err != nil {
		t.Fatalf("ensure runtime dir: %v", err)
	}
	path := filepath.Join(dir, strings.Repeat("a", 200))

	_, err := listenUnix(path)
	if err == nil {
		t.Fatal("listenUnix accepted an overlong socket path")
	}
	limit := socketPathLimit()
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error = %q, want it to name the path", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d-byte limit", limit)) {
		t.Errorf("error = %q, want it to name the %d-byte limit", err, limit)
	}
}
