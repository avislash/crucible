//go:build unix

package harness

import "os"

// currentUID returns the process's user ID, used to name the per-user runtime
// folder under /run/user.
func currentUID() int {
	return os.Getuid()
}
