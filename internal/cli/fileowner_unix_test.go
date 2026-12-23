//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

type fakeFileInfo struct {
	sys any
}

func (fakeFileInfo) Name() string       { return "fake" }
func (fakeFileInfo) Size() int64        { return 1 }
func (fakeFileInfo) Mode() os.FileMode  { return 0o600 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (f fakeFileInfo) Sys() any         { return f.sys }

func TestFileOwnerIsCurrentUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owned")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if !fileOwnerIsCurrentUser(info) {
		t.Error("file created by this user reported as not owned")
	}
	other := fakeFileInfo{sys: &syscall.Stat_t{Uid: uint32(os.Getuid() + 1)}} // #nosec G115 -- test converts a small UID.
	if fileOwnerIsCurrentUser(other) {
		t.Error("file owned by another UID reported as owned by current user")
	}
	if fileOwnerIsCurrentUser(nil) {
		t.Error("nil FileInfo reported as owned")
	}
}
