package session

import "net"

// ListenUnix creates a Unix socket at path with mode 0600. If path already
// holds a socket file, it is replaced when nothing answers on it, and the
// call fails when something is listening or does not answer.
//
// It is the same listener Host uses for session sockets, exported so the
// local service can use the same rules for its socket.
func ListenUnix(path string) (*net.UnixListener, error) {
	return listenUnix(path)
}

// CheckPeer verifies that the process on the other end of conn runs as the
// same user as this process, refusing connections from any other user.
func CheckPeer(conn *net.UnixConn) error {
	return checkPeer(conn)
}

// EnsureRuntimeDir creates path with mode 0700 if it does not exist, and
// otherwise refuses it unless it is a real directory (not a symlink), owned
// by the current user, with no group or other permission bits.
func EnsureRuntimeDir(path string) error {
	return ensureRuntimeDir(path)
}
