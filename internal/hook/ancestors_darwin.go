//go:build darwin

package hook

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/avislash/crucible/internal/ancestry"
)

// Ancestors returns the hook's ancestor processes, nearest first, using the
// kern.proc.pid sysctl. It stops at PID 1, after maxAncestorLevels levels, or
// on the first error.
func Ancestors() []ancestry.Ancestor {
	var ancestors []ancestry.Ancestor
	pid := os.Getppid()
	for level := 0; level < maxAncestorLevels && pid > 1; level++ {
		info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			break
		}
		command := unix.ByteSliceToString(info.Proc.P_comm[:])
		ancestors = append(ancestors, ancestry.Ancestor{PID: pid, Command: command})
		ppid := int(info.Eproc.Ppid)
		if ppid <= 1 {
			break
		}
		pid = ppid
	}
	return ancestors
}
