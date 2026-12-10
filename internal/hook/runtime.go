package hook

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
)

// effectiveUID is a seam for tests that need to simulate a folder owned by a
// different user.
var effectiveUID = os.Geteuid

// RuntimeDirPath returns the per-user crucible runtime folder using the same
// rules as session.RuntimeDir, but only computes the path: it never creates,
// chmods or otherwise changes anything. A hook must never modify the machine,
// especially when the service is not running.
func RuntimeDirPath() (string, error) {
	uid := strconv.Itoa(os.Geteuid())

	switch runtime.GOOS {
	case "linux":
		if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
			return filepath.Join(dir, "crucible"), nil
		}
		return filepath.Join("/tmp", "crucible-"+uid), nil
	case "darwin":
		if dir := os.Getenv("TMPDIR"); dir != "" {
			return filepath.Join(dir, "crucible-"+uid), nil
		}
		return filepath.Join("/tmp", "crucible-"+uid), nil
	default:
		return "", fmt.Errorf("hook: unsupported platform %s", runtime.GOOS)
	}
}

// CheckRuntimeDir verifies that the crucible runtime folder is safe to use,
// without creating or changing anything. The folder must be a real directory
// (not a symlink), owned by the effective user, with no group or other
// permission bits. The parent is deliberately not checked: the service accepts
// a private crucible folder under a shared XDG_RUNTIME_DIR/TMPDIR, and the
// folder check plus the peer-credential check close the attack B1 described.
func CheckRuntimeDir(path string) error {
	return checkPrivateDir(path)
}

func checkPrivateDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("cannot inspect %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", path)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s is not private: mode %04o", path, perm)
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot read owner of %s", path)
	}
	if int(stat.Uid) != effectiveUID() {
		return fmt.Errorf("%s is owned by another user", path)
	}
	return nil
}
