//go:build unix

package relay

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// effectiveUID is a seam for tests that need to simulate a CA key owned by a
// different user.
var effectiveUID = os.Geteuid

// checkCAKeyOwner refuses a CA private key owned by a user other than the
// current effective user.
func checkCAKeyOwner(path string, info fs.FileInfo) error {
	if info == nil {
		return fmt.Errorf("relay: refusing to read %s: cannot determine its owner", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("relay: refusing to read %s: cannot determine its owner", path)
	}
	uid := effectiveUID()
	if int(stat.Uid) != uid {
		return fmt.Errorf("relay: refusing to read %s: it is owned by uid %d, not the current user (uid %d)", path, stat.Uid, uid)
	}
	return nil
}
