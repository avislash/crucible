package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// ScopeStarter builds the command that starts a holder in its own transient
// systemd user scope. Returning (nil, nil) means no scope applies on this
// platform (for example macOS, where launchd's AbandonProcessGroup already
// keeps holders out of the service's process group and stopping the service
// leaves them alone). A non-nil error means a scope was expected or attempted
// but is unavailable; the caller logs one fallback line and starts the holder
// directly in the service's cgroup. The held process is configured with Setsid,
// the working directory, stdio and the command environment by the service.
type ScopeStarter func(unit string, holder *exec.Cmd) (*exec.Cmd, error)

const scopeUnitPrefix = "crucible-session-"

// scopeUnitName returns the transient scope unit name for a session ID.
func scopeUnitName(id string) string {
	return scopeUnitPrefix + id
}

// scopeArgs builds the systemd-run argument list that runs exe with argv in a
// transient user scope named unit. exe and argv are passed as the holder
// command, who receives the session spec on stdin like any other holder.
func scopeArgs(unit, exe string, argv []string) []string {
	args := make([]string, 0, 8+len(argv))
	args = append(args,
		"--user",
		"--scope",
		"--collect",
		"--unit="+unit,
		"--quiet",
		"--",
		exe,
	)
	if len(argv) > 1 {
		args = append(args, argv[1:]...)
	}
	return args
}

// scopeEnv supplies the environment facts the scope decision uses. It is a
// seam so tests never touch the host's systemd.
type scopeEnv struct {
	goos     string
	getenv   func(string) string
	stat     func(string) (os.FileInfo, error)
	lookPath func(string) (string, error)
}

func defaultScopeEnv() scopeEnv {
	return scopeEnv{
		goos:     runtime.GOOS,
		getenv:   os.Getenv,
		stat:     os.Stat,
		lookPath: exec.LookPath,
	}
}

var (
	// errNoUserManager explains why holders fall back to the service cgroup.
	errNoUserManager = errors.New("no systemd user manager is reachable")
)

// systemdRunPath decides whether a user manager is reachable and returns the
// systemd-run executable. Non-Linux platforms use no scopes.
func (e scopeEnv) systemdRunPath() (string, bool, error) {
	if e.goos != "linux" {
		return "", false, nil
	}
	runtimeDir := e.getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return "", true, fmt.Errorf("%w: XDG_RUNTIME_DIR is not set", errNoUserManager)
	}
	bus := filepath.Join(runtimeDir, "bus")
	private := filepath.Join(runtimeDir, "systemd", "private")
	busErr := errNoUserManager
	if e.stat != nil {
		if _, err := e.stat(bus); err == nil {
			busErr = nil
		} else if _, err := e.stat(private); err == nil {
			busErr = nil
		}
	}
	if busErr != nil {
		return "", true, fmt.Errorf("%w: %s is missing", errNoUserManager, bus)
	}
	if e.lookPath == nil {
		return "", true, fmt.Errorf("%w: systemd-run is not installed", errNoUserManager)
	}
	path, err := e.lookPath("systemd-run")
	if err != nil {
		return "", true, fmt.Errorf("%w: systemd-run is not installed", errNoUserManager)
	}
	return path, true, nil
}

// scopeCommand builds the scoped holder command with env and runner injected.
// nonLinux returns (nil, nil), telling the caller to keep the plain command.
func scopeCommand(env scopeEnv, unit string, base *exec.Cmd, runner func(name string, args ...string) *exec.Cmd) (*exec.Cmd, error) {
	runPath, linux, err := env.systemdRunPath()
	if err != nil {
		return nil, err
	}
	if !linux || runPath == "" {
		return nil, nil
	}
	if base == nil || base.Path == "" {
		return nil, errors.New("service: holder command has no executable")
	}
	args := scopeArgs(unit, base.Path, base.Args)
	cmd := runner(runPath, args...)
	if base.Env != nil {
		cmd.Env = append([]string(nil), base.Env...)
	}
	return cmd, nil
}

// defaultScopeStarter returns the systemd-run wrapper command when a user
// manager is reachable. On macOS it returns (nil, nil); on Linux without a
// user manager or systemd-run it returns an explanatory error for the fallback
// log line.
func defaultScopeStarter(unit string, base *exec.Cmd) (*exec.Cmd, error) {
	return scopeCommand(defaultScopeEnv(), unit, base, func(name string, args ...string) *exec.Cmd {
		// #nosec G204 -- name and args are the fixed systemd-run invocation
		// built by scopeArgs from the holder's own executable and arguments.
		return exec.CommandContext(context.Background(), name, args...)
	})
}
