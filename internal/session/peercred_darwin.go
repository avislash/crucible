//go:build darwin

package session

import (
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// checkPeer verifies that the process on the other end of conn runs as the
// same user. It uses LOCAL_PEERCRED.
func checkPeer(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("session: get socket for peer check: %w", err)
	}

	var (
		cred    *unix.Xucred
		sockErr error
	)
	if controlErr := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED) // #nosec G115 -- fd fits in int
	}); controlErr != nil {
		return fmt.Errorf("session: peer check: %w", controlErr)
	}
	if sockErr != nil {
		return fmt.Errorf("session: read peer credentials: %w", sockErr)
	}
	if uid := os.Geteuid(); int(cred.Uid) != uid { // #nosec G115 -- uid_t is 32-bit
		return fmt.Errorf("session: peer uid %d does not match ours (%d)", cred.Uid, uid)
	}
	return nil
}
