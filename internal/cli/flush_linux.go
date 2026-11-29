//go:build linux

package cli

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// flushTerminalInput discards bytes already queued on the terminal input. It is
// called after a detach so key releases or terminal query replies that arrived
// while the session was attached are not delivered to the shell.
func flushTerminalInput(fd int) {
	// x/sys/unix does not export TCIFLUSH on Linux; it is 0 (flush input only)
	// for the TCFLSH ioctl.
	_ = unix.IoctlSetInt(fd, unix.TCFLSH, syscall.TCIFLUSH)
}
