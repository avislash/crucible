// Package unit writes and controls the service-manager units that keep the
// local relay listening. On Linux it uses a systemd user socket/service pair so
// connections queue while the service starts or restarts. On macOS it uses a
// launchd agent with KeepAlive; launchd has no socket activation, so the relay
// listens itself and a restart can briefly refuse connections.
//
// The package never runs a service manager in tests: Manager is an interface
// and callers inject a fake.
package unit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Platform names the service manager in use.
type Platform string

const (
	// Linux uses systemd user units.
	Linux Platform = "linux"
	// Darwin uses launchd agents.
	Darwin Platform = "darwin"
	// Other has no supported service manager.
	Other Platform = "other"
)

// ErrUnsupported means this platform has no managed service unit.
var ErrUnsupported = errors.New("unit: the local relay is not supported on this platform")

// Label is the launchd job label.
const Label = "io.github.avislash.crucible"

// ServiceName is the systemd service unit name.
const ServiceName = "crucible.service"

// SocketName is the systemd socket unit name.
const SocketName = "crucible.socket"

// SystemdTimeoutStopSec is the stop timeout written to the service unit. It
// must stay above the relay's drain limit (60 s by default) so systemd does
// not SIGKILL the service while in-flight relay requests are still finishing.
const SystemdTimeoutStopSec = 75

// File is one unit file to write.
type File struct {
	Path string
	Data []byte
	Mode uint32
}

// Unit identifies one managed unit. Name is the systemd unit name or the
// launchd label; Path is the file that defines it.
type Unit struct {
	Name string
	Path string
}

// Manager controls the platform's service manager. Implementations are
// expected to be safe for one-shot calls from the setup and doctor commands.
type Manager interface {
	Platform() Platform
	// Reload asks the service manager to re-read unit definitions.
	Reload(ctx context.Context) error
	// EnableAndStart enables the units at login and starts them now.
	EnableAndStart(ctx context.Context, units []Unit) error
	// Restart restarts the unit, making it re-read files it owns.
	Restart(ctx context.Context, unit Unit) error
	// IsActive reports whether the unit is running.
	IsActive(ctx context.Context, unit Unit) (bool, error)
}

// PlatformFor maps a GOOS value to a Platform.
func PlatformFor(goos string) Platform {
	switch goos {
	case "linux":
		return Linux
	case "darwin":
		return Darwin
	default:
		return Other
	}
}

// Supported reports whether p has a managed unit.
func Supported(p Platform) bool {
	return p == Linux || p == Darwin
}

// NewManager returns the manager for p. Unsupported platforms return a manager
// whose methods report ErrUnsupported.
func NewManager(p Platform, log io.Writer) Manager {
	if log == nil {
		log = io.Discard
	}
	switch p {
	case Linux:
		return &systemdManager{log: log}
	case Darwin:
		return &launchdManager{log: log}
	default:
		return &unsupportedManager{}
	}
}

// Files returns the unit files for p. binPath must be absolute. port must be
// between 1 and 65535. configHome is normally $XDG_CONFIG_HOME; home is the
// user's home folder.
func Files(p Platform, binPath string, port int, configHome, home string) ([]File, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("unit: relay port %d is outside 1-65535", port)
	}
	switch p {
	case Linux:
		if err := validateSystemdBinPath(binPath); err != nil {
			return nil, fmt.Errorf("unit: invalid executable path: %w", err)
		}
		socket, err := SystemdSocketUnit(port)
		if err != nil {
			return nil, err
		}
		service, err := SystemdServiceUnit(binPath)
		if err != nil {
			return nil, err
		}
		socketPath, servicePath := SystemdPaths(configHome)
		return []File{
			{Path: socketPath, Data: socket, Mode: 0o644},
			{Path: servicePath, Data: service, Mode: 0o644},
		}, nil
	case Darwin:
		if err := validateCommonBinPath(binPath); err != nil {
			return nil, fmt.Errorf("unit: invalid executable path: %w", err)
		}
		plist, err := LaunchdPlist(binPath)
		if err != nil {
			return nil, err
		}
		return []File{{Path: LaunchdPath(home), Data: plist, Mode: 0o644}}, nil
	default:
		return nil, ErrUnsupported
	}
}

// Units returns the managed units matching Files. It is used to start them.
func Units(p Platform, configHome, home string) ([]Unit, error) {
	switch p {
	case Linux:
		socketPath, servicePath := SystemdPaths(configHome)
		return []Unit{
			{Name: SocketName, Path: socketPath},
			{Name: ServiceName, Path: servicePath},
		}, nil
	case Darwin:
		return []Unit{{Name: Label, Path: LaunchdPath(home)}}, nil
	default:
		return nil, ErrUnsupported
	}
}

// SystemdPaths returns the user unit paths under configHome.
func SystemdPaths(configHome string) (socketPath, servicePath string) {
	dir := filepath.Join(configHome, "systemd", "user")
	return filepath.Join(dir, SocketName), filepath.Join(dir, ServiceName)
}

// LaunchdPath returns the launchd plist path under home.
func LaunchdPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

// SystemdSocketUnit returns the socket unit that holds the relay port.
func SystemdSocketUnit(port int) ([]byte, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("unit: relay port %d is outside 1-65535", port)
	}
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=crucible relay socket\n")
	b.WriteString("\n")
	b.WriteString("[Socket]\n")
	fmt.Fprintf(&b, "ListenStream=127.0.0.1:%d\n", port)
	b.WriteString("\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=sockets.target\n")
	return []byte(b.String()), nil
}

// SystemdServiceUnit returns the user service unit that runs the local
// service, which hosts the relay. The socket is a Requires so the service
// receives the listening fd (fd 3) from systemd.
func SystemdServiceUnit(binPath string) ([]byte, error) {
	if err := validateSystemdBinPath(binPath); err != nil {
		return nil, fmt.Errorf("unit: invalid executable path: %w", err)
	}
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=crucible service\n")
	// systemd's default start limit stops restarting after five quick
	// failures. The service must keep restarting, so the limit is disabled.
	b.WriteString("StartLimitIntervalSec=0\n")
	b.WriteString("Requires=crucible.socket\n")
	b.WriteString("After=crucible.socket\n")
	b.WriteString("\n")
	b.WriteString("[Service]\n")
	b.WriteString("ExecStart=" + systemdExecArg(binPath) + " service run\n")
	b.WriteString("Restart=always\n")
	b.WriteString("RestartSec=1\n")
	fmt.Fprintf(&b, "TimeoutStopSec=%ds\n", SystemdTimeoutStopSec)
	b.WriteString("KillMode=process\n")
	b.WriteString("\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return []byte(b.String()), nil
}

// LaunchdPlist returns the launchd agent that runs the local service. There is
// no socket activation on macOS, so the relay listens itself; KeepAlive makes
// launchd start it again after an exit.
func LaunchdPlist(binPath string) ([]byte, error) {
	if err := validateCommonBinPath(binPath); err != nil {
		return nil, fmt.Errorf("unit: invalid executable path: %w", err)
	}
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + xmlEscape(Label) + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + xmlEscape(binPath) + `</string>
		<string>service</string>
		<string>run</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>AbandonProcessGroup</key>
	<true/>
	<key>ProcessType</key>
	<string>Background</string>
</dict>
</plist>
`), nil
}

// systemdManager runs systemctl --user.
type systemdManager struct {
	log io.Writer
}

func (*systemdManager) Platform() Platform { return Linux }

func (m *systemdManager) Reload(ctx context.Context) error {
	return run(ctx, m.log, "systemctl", "--user", "daemon-reload")
}

func (m *systemdManager) EnableAndStart(ctx context.Context, units []Unit) error {
	names := make([]string, 0, len(units))
	for _, u := range units {
		names = append(names, u.Name)
	}
	args := append([]string{"--user", "enable", "--now"}, names...)
	return run(ctx, m.log, "systemctl", args...)
}

func (m *systemdManager) Restart(ctx context.Context, u Unit) error {
	return run(ctx, m.log, "systemctl", "--user", "restart", u.Name)
}

func (m *systemdManager) IsActive(ctx context.Context, u Unit) (bool, error) {
	err := run(ctx, m.log, "systemctl", "--user", "is-active", "--quiet", u.Name)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 {
		return false, nil
	}
	return false, err
}

// launchdManager runs launchctl.
type launchdManager struct {
	log io.Writer
}

func (*launchdManager) Platform() Platform { return Darwin }

func (*launchdManager) Reload(context.Context) error { return nil }

func (m *launchdManager) EnableAndStart(ctx context.Context, units []Unit) error {
	for _, u := range units {
		if err := run(ctx, m.log, "launchctl", "load", "-w", u.Path); err != nil {
			return err
		}
	}
	return nil
}

func (m *launchdManager) Restart(ctx context.Context, u Unit) error {
	target := "gui/" + strconv.Itoa(os.Getuid()) + "/" + u.Name
	return run(ctx, m.log, "launchctl", "kickstart", "-k", target)
}

func (m *launchdManager) IsActive(ctx context.Context, u Unit) (bool, error) {
	err := run(ctx, m.log, "launchctl", "list", u.Name)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() != 0 {
		return false, nil
	}
	return false, err
}

// unsupportedManager reports ErrUnsupported for every operation.
type unsupportedManager struct{}

func (*unsupportedManager) Platform() Platform { return Other }
func (*unsupportedManager) Reload(context.Context) error {
	return ErrUnsupported
}
func (*unsupportedManager) EnableAndStart(context.Context, []Unit) error {
	return ErrUnsupported
}
func (*unsupportedManager) Restart(context.Context, Unit) error {
	return ErrUnsupported
}
func (*unsupportedManager) IsActive(context.Context, Unit) (bool, error) {
	return false, ErrUnsupported
}

// run executes one service-manager command. Output is discarded: it can name
// paths, and nothing here carries a secret.
func run(ctx context.Context, log io.Writer, name string, args ...string) error {
	// #nosec G204 -- name and args are service-manager commands and unit
	// names, never user-provided shell text.
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(log, "unit: %s %s: %v\n", name, strings.Join(args, " "), err)
		return err
	}
	return nil
}

// validateCommonBinPath applies the checks both unit formats need.
func validateCommonBinPath(binPath string) error {
	switch {
	case binPath == "":
		return errors.New("path is empty")
	case !filepath.IsAbs(binPath):
		return fmt.Errorf("path %q is not absolute", binPath)
	case strings.ContainsAny(binPath, "\n\r\x00"):
		return fmt.Errorf("path %q contains a line break or NUL byte", binPath)
	}
	return nil
}

// validateSystemdBinPath rejects characters systemd refuses in an ExecStart
// executable path, whatever the quoting.
func validateSystemdBinPath(binPath string) error {
	if err := validateCommonBinPath(binPath); err != nil {
		return err
	}
	for _, r := range binPath {
		if !isSystemdAllowedRune(r) {
			return fmt.Errorf(
				"systemd cannot run an executable at %q: character %q is not allowed in an ExecStart path",
				binPath, r)
		}
	}
	return nil
}

func isSystemdAllowedRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '/', r == '.', r == '_', r == '-', r == '+', r == ' ', r == '$', r == '%':
		return true
	default:
		return false
	}
}

// systemdExecArg formats one ExecStart argument. "$" and "%" are doubled
// because systemd expands them even inside quotes; a path with spaces is
// quoted.
func systemdExecArg(arg string) string {
	escaped := strings.NewReplacer("$", "$$", "%", "%%").Replace(arg)
	if strings.ContainsRune(arg, ' ') {
		return `"` + escaped + `"`
	}
	return escaped
}

// xmlEscape escapes s for use as XML text.
func xmlEscape(s string) string {
	var b strings.Builder
	b.WriteString(strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&#34;",
		"'", "&#39;",
	).Replace(s))
	return b.String()
}

// GOOS returns runtime.GOOS. It is a seam for tests.
func GOOS() string { return runtime.GOOS }
