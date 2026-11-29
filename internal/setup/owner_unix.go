//go:build unix

package setup

import (
	"fmt"
	"os"
	"syscall"
)

// checkOwner verifies that info describes a file owned by the current user.
func checkOwner(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("setup: cannot determine the owner of %s", path)
	}
	if int64(stat.Uid) != int64(os.Getuid()) {
		return fmt.Errorf(
			"setup: %s is owned by uid %d, not the current user (uid %d); refusing to use it",
			path, stat.Uid, os.Getuid())
	}
	return nil
}
