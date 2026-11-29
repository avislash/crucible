//go:build !unix

package setup

import (
	"fmt"
	"os"
)

// checkOwner refuses to use a file whose owner cannot be verified on this
// platform. Crucible targets Linux and macOS; this keeps other builds honest
// rather than silently skipping the check.
func checkOwner(path string, _ os.FileInfo) error {
	return fmt.Errorf("setup: cannot verify the owner of %s on this platform; refusing to use it", path)
}
