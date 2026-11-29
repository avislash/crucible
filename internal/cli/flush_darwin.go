//go:build darwin

package cli

import "golang.org/x/sys/unix"

// flushTerminalInput discards bytes already queued on the terminal input. It is
// called after a detach so key releases or terminal query replies that arrived
// while the session was attached are not delivered to the shell.
func flushTerminalInput(fd int) {
	// TIOCFLUSH takes an int with TCIFLUSH (flush input) on macOS.
	_ = unix.IoctlSetInt(fd, unix.TIOCFLUSH, unix.TCIFLUSH)
}
