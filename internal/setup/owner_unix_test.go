//go:build unix

package setup

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

type fakeFileInfo struct {
	mode os.FileMode
	sys  any
}

func (f fakeFileInfo) Name() string       { return "fake" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return f.sys }

func TestCheckOwner(t *testing.T) {
	t.Parallel()

	//nolint:gosec // UIDs fit in uint32 on supported platforms.
	ownUID := uint32(os.Getuid())
	if err := checkOwner("dir", fakeFileInfo{sys: &syscall.Stat_t{Uid: ownUID}}); err != nil {
		t.Errorf("checkOwner for our uid: %v", err)
	}
	if err := checkOwner("dir", fakeFileInfo{sys: &syscall.Stat_t{Uid: ownUID + 1}}); err == nil {
		t.Error("checkOwner accepted a file owned by another uid")
	}
	if err := checkOwner("dir", fakeFileInfo{sys: nil}); err == nil {
		t.Error("checkOwner accepted an unknown owner")
	}
}

func TestApplyRejectsForeignOwnerBackupDir(t *testing.T) {
	t.Parallel()

	if os.Getuid() != 0 {
		t.Skip("needs root to create a directory owned by another user")
	}
	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte("old\n"), 0o644)
	backupDir := filepath.Join(root, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chown(backupDir, 1, 1); err != nil {
		t.Skipf("cannot chown the backup directory: %v", err)
	}

	_, err := Apply(Change{Path: path, Old: []byte("old\n"), New: []byte("new\n")},
		backupDir, time.Now())
	if err == nil {
		t.Fatal("Apply used a backup directory owned by another user; want error")
	}
	if got := readTestFile(t, path); string(got) != "old\n" {
		t.Errorf("target was modified despite the refusal: %q", got)
	}
}
