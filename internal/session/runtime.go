package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
)

// RuntimeDir returns the per-user crucible runtime folder, creating it and its
// sessions subfolder with mode 0700 if needed.
//
// On Linux it is $XDG_RUNTIME_DIR/crucible, or /tmp/crucible-<uid> when
// XDG_RUNTIME_DIR is unset. On macOS it is $TMPDIR/crucible-<uid>.
func RuntimeDir() (string, error) {
	base, err := runtimeBase()
	if err != nil {
		return "", err
	}
	if err := ensureRuntimeDir(base); err != nil {
		return "", err
	}
	if err := ensureRuntimeDir(filepath.Join(base, sessionsDirName)); err != nil {
		return "", err
	}
	return base, nil
}

func runtimeBase() (string, error) {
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
		return "", fmt.Errorf("session: unsupported platform %s", runtime.GOOS)
	}
}

// ensureRuntimeDir creates path with mode 0700 if it does not exist, and
// otherwise refuses it unless it is a real directory (not a symlink), owned by
// the current user, with no group or other permission bits.
func ensureRuntimeDir(path string) error {
	fi, err := os.Lstat(path) // #nosec G703 -- path is the caller-supplied runtime folder
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("session: inspect folder %s: %w", path, err)
		}
		// Mkdir, not MkdirAll, so a symlink planted between the Lstat above and
		// this call makes the create fail instead of being followed. The
		// parents of the runtime folder are expected to exist already.
		if err := os.Mkdir(path, 0o700); err != nil { // #nosec G703 -- path is the caller-supplied runtime folder
			return fmt.Errorf("session: create folder %s: %w", path, err)
		}
		fi, err = os.Lstat(path) // #nosec G703 -- path is the caller-supplied runtime folder
		if err != nil {
			return fmt.Errorf("session: inspect folder %s: %w", path, err)
		}
	}

	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("session: folder %s is a symlink", path)
	}
	if !fi.IsDir() {
		return fmt.Errorf("session: folder %s is not a directory", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("session: folder %s has group or other permission bits set (%04o)", path, perm)
	}

	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("session: cannot read owner of folder %s", path)
	}
	if uid := uint32(os.Geteuid()); stat.Uid != uid { // #nosec G115 -- uid_t is 32-bit on supported platforms
		return fmt.Errorf("session: folder %s is owned by uid %d, want %d", path, stat.Uid, uid)
	}
	return nil
}
