//go:build !unix

package harness

import "time"

// DefaultLockTimeout is how long a second setup run waits for the state lock.
const DefaultLockTimeout = 10 * time.Second

// FileLock is a no-op on platforms without flock. Crucible targets Linux and
// macOS; this keeps other builds compiling.
type FileLock struct{}

// Lock is a no-op on platforms without flock.
func Lock(Env) (*FileLock, error) {
	return &FileLock{}, nil
}

// Unlock does nothing.
func (*FileLock) Unlock() error {
	return nil
}
