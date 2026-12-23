//go:build unix

package cli

import (
	"io/fs"
	"os"
	"syscall"
)

// fileOwnerIsCurrentUser reports whether info belongs to the current user.
func fileOwnerIsCurrentUser(info fs.FileInfo) bool {
	if info == nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int64(stat.Uid) == int64(os.Getuid())
}
