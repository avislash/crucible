package setup

import (
	"encoding/xml"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// LaunchdLabel is the launchd job label for crucible's local service.
const LaunchdLabel = "io.github.avislash.crucible"

// SystemdUnit returns the systemd user unit that runs the local service.
// binPath must be an absolute path made only of letters, digits, "/", ".",
// "_", "-", "+", space, "$" and "%"; systemd cannot run an executable at a
// path containing any other character, so such a path is an error. Spaces
// make the path quoted, and "$" and "%" are doubled because systemd expands
// variables and specifiers in ExecStart.
//
// KillMode=process is deliberate: stopping the service must leave session
// holder processes running.
func SystemdUnit(binPath string) (string, error) {
	if err := validateSystemdBinPath(binPath); err != nil {
		return "", fmt.Errorf("setup: invalid executable path: %w", err)
	}
	return "[Unit]\n" +
		"Description=crucible service\n" +
		"\n" +
		"[Service]\n" +
		"ExecStart=" + systemdExecArg(binPath) + " service run\n" +
		"Restart=on-failure\n" +
		"KillMode=process\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n", nil
}

// LaunchdPlist returns the launchd job that runs the local service on macOS.
// binPath must be non-empty and absolute and must not contain NUL, carriage
// return or newline; it is XML-escaped. Other characters are allowed because
// launchd takes the path as a plain argument.
//
// AbandonProcessGroup is deliberate: stopping the job must leave session
// holder processes running.
func LaunchdPlist(binPath string) (string, error) {
	if err := validateCommonBinPath(binPath); err != nil {
		return "", fmt.Errorf("setup: invalid executable path: %w", err)
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + xmlEscape(LaunchdLabel) + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + xmlEscape(binPath) + `</string>
		<string>service</string>
		<string>run</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>AbandonProcessGroup</key>
	<true/>
	<key>ProcessType</key>
	<string>Background</string>
</dict>
</plist>
`, nil
}

// SystemdUnitPath returns where the user unit belongs under configHome,
// normally $XDG_CONFIG_HOME.
func SystemdUnitPath(configHome string) string {
	return filepath.Join(configHome, "systemd", "user", "crucible.service")
}

// LaunchdPlistPath returns where the launchd job belongs under home.
func LaunchdPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", LaunchdLabel+".plist")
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

// validateSystemdBinPath additionally rejects characters systemd refuses in
// an executable path, whatever the quoting. A newline or NUL is also outside
// the allowed set and gets the same message.
func validateSystemdBinPath(binPath string) error {
	switch {
	case binPath == "":
		return errors.New("path is empty")
	case !filepath.IsAbs(binPath):
		return fmt.Errorf("path %q is not absolute", binPath)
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

// isSystemdAllowedRune reports whether r may appear in an ExecStart executable
// path. The lead verified with systemd-analyze that other characters are
// rejected by systemd itself, not merely hard to quote.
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
// because systemd expands environment variables and specifiers even inside
// quotes; a path with spaces is wrapped in double quotes. No other escapes are
// needed, because characters that would require them are rejected.
func systemdExecArg(arg string) string {
	escaped := strings.NewReplacer("$", "$$", "%", "%%").Replace(arg)
	if strings.ContainsRune(arg, ' ') {
		return `"` + escaped + `"`
	}
	return escaped
}

// xmlEscape escapes s for use as XML text. EscapeText also escapes tabs and
// line breaks as character references.
func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
