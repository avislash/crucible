//go:build unix

package harness

import (
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDefaultLockTimeout(t *testing.T) {
	if DefaultLockTimeout != 10*time.Second {
		t.Errorf("DefaultLockTimeout = %v, want 10s", DefaultLockTimeout)
	}
}

func TestLockTimeout(t *testing.T) {
	env := testEnv(t)
	env.LockTimeout = 60 * time.Millisecond

	first, err := Lock(env)
	if err != nil {
		t.Fatalf("first Lock: %v", err)
	}
	defer func() { _ = first.Unlock() }()

	start := time.Now()
	second, err := Lock(env)
	if err == nil {
		_ = second.Unlock()
		t.Fatal("second Lock succeeded while the first held the lock")
	}
	if !strings.Contains(err.Error(), "another crucible setup is running") {
		t.Errorf("error = %q, want the busy message", err)
	}
	if elapsed := time.Since(start); elapsed < env.LockTimeout {
		t.Errorf("second Lock returned after %v, want it to wait at least %v", elapsed, env.LockTimeout)
	}

	if err := first.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	third, err := Lock(env)
	if err != nil {
		t.Fatalf("Lock after unlock: %v", err)
	}
	if err := third.Unlock(); err != nil {
		t.Fatalf("Unlock third: %v", err)
	}
}

func TestLockFileMode(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)

	env := testEnv(t)
	lock, err := Lock(env)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	defer func() { _ = lock.Unlock() }()

	assertPerm(t, env.ConfigDir(), 0o700)
	assertPerm(t, env.LockPath(), 0o600)
}
