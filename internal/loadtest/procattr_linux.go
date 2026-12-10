//go:build linux

package loadtest

import "syscall"

// childSysProcAttr makes the kernel kill the service when crucible-load dies,
// so a killed load run does not leave a service behind.
func childSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
