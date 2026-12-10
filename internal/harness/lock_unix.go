//go:build unix

package harness

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// DefaultLockTimeout is how long a second setup run waits for the state lock.
const DefaultLockTimeout = 10 * time.Second

// lockPollInterval is how often Lock retries a non-blocking flock.
const lockPollInterval = 25 * time.Millisecond

// FileLock holds the exclusive harness state lock.
type FileLock struct {
	file *os.File
}

// Lock takes the exclusive state lock, waiting up to env.LockTimeout (10
// seconds by default). The lock file is 0600 inside the 0700 state folder.
func Lock(env Env) (*FileLock, error) {
	if err := env.Validate(); err != nil {
		return nil, err
	}
	if err := ensureStateDir(env); err != nil {
		return nil, err
	}

	path := env.LockPath()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- path comes from the injected environment.
	if err != nil {
		return nil, fmt.Errorf("harness: open lock %s: %w", path, err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("harness: set mode on lock %s: %w", path, err)
	}

	timeout := env.LockTimeout
	if timeout <= 0 {
		timeout = DefaultLockTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		lockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) // #nosec G115 -- file descriptors fit in int.
		if lockErr == nil {
			return &FileLock{file: file}, nil
		}
		if !errors.Is(lockErr, syscall.EWOULDBLOCK) && !errors.Is(lockErr, syscall.EAGAIN) {
			_ = file.Close()
			return nil, fmt.Errorf("harness: lock %s: %w", path, lockErr)
		}
		if !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, errors.New("harness: another crucible setup is running; try again")
		}
		time.Sleep(lockPollInterval)
	}
}

// Unlock releases the lock. It is safe to call on a nil lock.
func (l *FileLock) Unlock() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN) // #nosec G115 -- file descriptors fit in int.
	closeErr := l.file.Close()
	l.file = nil
	if unlockErr != nil {
		return fmt.Errorf("harness: unlock: %w", unlockErr)
	}
	return closeErr
}
