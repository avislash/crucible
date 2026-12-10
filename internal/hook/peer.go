package hook

import (
	"net"

	"github.com/avislash/crucible/internal/session"
)

// checkPeer is a seam for tests that need to simulate a listener running as a
// different user.
var checkPeer = session.CheckPeer

// CheckPeer verifies that the process on the other end of conn runs as the
// same user as this process, reusing the M1 peer-UID check.
func CheckPeer(conn *net.UnixConn) error {
	return checkPeer(conn)
}
