package harness

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// osExecutable is a seam for the executablePath tests.
var osExecutable = os.Executable

// Env holds the paths and facts adapters need. Callers inject every value so
// tests never read or write the real home directory. Empty fields fall back to
// the current user's environment only through DefaultEnv.
type Env struct {
	// Home is the user's home directory. It must be absolute.
	Home string
	// ConfigHome is XDG_CONFIG_HOME, or empty to use Home/.config. A relative
	// value is ignored, as the XDG spec requires.
	ConfigHome string
	// BinaryPath is the absolute path of the running crucible binary, used in
	// the hook command that adapters install.
	BinaryPath string
	// Shell is the user's login shell from $SHELL, used to decide whether the
	// bash alias file can be offered. Empty means the shell is unknown.
	Shell string
	// AllowTemporaryBinary lets tests install from a binary under a temporary
	// folder or a go-build path. It is deliberately not exposed as a user flag.
	AllowTemporaryBinary bool
	// LockTimeout bounds waiting for the state lock. Zero means 10 seconds.
	LockTimeout time.Duration
}

// DefaultEnv returns Env for the current user.
func DefaultEnv() Env {
	home, _ := os.UserHomeDir()
	return Env{
		Home:       home,
		ConfigHome: os.Getenv("XDG_CONFIG_HOME"),
		BinaryPath: executablePath(),
		Shell:      os.Getenv("SHELL"),
	}
}

// Validate refuses an unusable home directory. A relative HOME would make
// every path relative to the current folder, so crucible would write into the
// working tree.
func (e Env) Validate() error {
	if e.Home == "" {
		return errors.New("harness: the home directory is not set; refusing to write outside it")
	}
	if !filepath.IsAbs(e.Home) {
		return fmt.Errorf("harness: the home directory %q is not absolute; refusing to use it", e.Home)
	}
	return nil
}

// ConfigDir returns crucible's configuration folder. A relative
// XDG_CONFIG_HOME is ignored and Home/.config is used instead.
func (e Env) ConfigDir() string {
	if e.ConfigHome != "" && filepath.IsAbs(e.ConfigHome) {
		return filepath.Join(e.ConfigHome, "crucible")
	}
	return filepath.Join(e.Home, ".config", "crucible")
}

// StatePath returns the saved harness state file.
func (e Env) StatePath() string {
	return filepath.Join(e.ConfigDir(), "harnesses.json")
}

// BackupDir returns the folder setup.Apply writes backups into.
func (e Env) BackupDir() string {
	return filepath.Join(e.ConfigDir(), "backups")
}

// CADir returns the folder holding the local relay CA. It matches
// relay.CADir(ConfigDir()) without importing the relay package.
func (e Env) CADir() string {
	return filepath.Join(e.ConfigDir(), "ca")
}

// CACertPath returns the local relay CA certificate path.
func (e Env) CACertPath() string {
	return filepath.Join(e.CADir(), "ca.crt")
}

// LockPath returns the file used for the exclusive state lock.
func (e Env) LockPath() string {
	return filepath.Join(e.ConfigDir(), "harnesses.json.lock")
}

// executablePath returns the absolute path to install in hook entries.
//
// os.Executable resolves symlinks, which would install a versioned real path
// (for example a package manager's Cellar path) and break on upgrade. When
// "crucible" is on PATH and that entry is the same file as the running binary,
// the PATH location is used unresolved. A temporary or go-build path is
// refused by PlanAdd rather than installed.
func executablePath() string {
	exe, err := osExecutable()
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(exe)
	if err != nil {
		abs = exe
	}

	if pathEntry, lookErr := exec.LookPath("crucible"); lookErr == nil {
		entryAbs, absErr := filepath.Abs(pathEntry)
		if absErr != nil {
			entryAbs = pathEntry
		}
		if sameFile(abs, entryAbs) {
			return entryAbs
		}
	}
	return abs
}

// sameFile reports whether a and b name the same file after following
// symlinks. os.Stat follows symlinks and os.SameFile compares device and inode,
// so a symlink to the same binary counts as the same file.
func sameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}
