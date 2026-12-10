//go:build !linux

package loadtest

import "syscall"

// childSysProcAttr has no portable equivalent outside Linux. The load tool
// refuses to run there because it reads /proc.
func childSysProcAttr() *syscall.SysProcAttr { return nil }
