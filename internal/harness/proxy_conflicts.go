package harness

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Proxy env keys beyond the ones crucible knows. The lowercase forms are read by
// some tools and Node.
const (
	HTTPProxyKey       = "HTTP_PROXY"
	ALLProxyKey        = "ALL_PROXY"
	HTTPSProxyLowerKey = "https_proxy"
	HTTPProxyLowerKey  = "http_proxy"
	ALLProxyLowerKey   = "all_proxy"
	NoProxyLowerKey    = "no_proxy"
)

// proxyConflictKeys are every key that can divert or break the proxy route.
var proxyConflictKeys = []string{
	HTTPSProxyKey,
	HTTPProxyKey,
	ALLProxyKey,
	NoProxyKey,
	HTTPSProxyLowerKey,
	HTTPProxyLowerKey,
	ALLProxyLowerKey,
	NoProxyLowerKey,
	NodeExtraCAKey,
}

// proxyShellKeys are the shell variables that would be silently bypassed
// because the relay dials direct. NODE_EXTRA_CA_CERTS is not a proxy variable.
var proxyShellKeys = []string{
	HTTPSProxyKey,
	HTTPProxyKey,
	ALLProxyKey,
	NoProxyKey,
	HTTPSProxyLowerKey,
	HTTPProxyLowerKey,
	ALLProxyLowerKey,
	NoProxyLowerKey,
}

// DefaultManagedSettingsPath returns Claude Code's managed settings path for
// the current platform, or empty when the platform has no known path.
func DefaultManagedSettingsPath() string {
	if runtime.GOOS == "linux" {
		return "/etc/claude-code/managed-settings.json"
	}
	return ""
}

// ProxyConflict is one foreign proxy setting that would conflict with routing
// Claude Code through the local relay.
type ProxyConflict struct {
	Key   string
	Where string
	Why   string
}

func (c ProxyConflict) Error() string {
	return fmt.Sprintf("%s is set %s and %s", c.Key, c.Where, c.Why)
}

// ProxyConflictOptions locates every place Claude Code and its shell can read
// proxy settings from.
type ProxyConflictOptions struct {
	// UserSettingsPath is Claude Code's user settings file. Empty skips it.
	UserSettingsPath string
	// Expected are the values crucible itself writes for its managed keys.
	Expected map[string]string
	// Previous are values crucible wrote in an earlier route record.
	Previous map[string]string
	// ManagedSettingsPath is the read-only managed settings file. Empty skips.
	ManagedSettingsPath string
	// ProjectDir is the current project folder. Empty skips project settings.
	ProjectDir string
	// LookupEnv reads the shell environment. Nil means os.LookupEnv.
	LookupEnv func(string) (string, bool)
}

// FindProxyConflicts reports every proxy variable set by someone other than
// crucible in Claude Code's user, managed and project settings and in the
// shell environment. It reads files only and never changes anything.
func FindProxyConflicts(opts ProxyConflictOptions) ([]ProxyConflict, error) {
	var conflicts []ProxyConflict

	if opts.UserSettingsPath != "" {
		doc, exists, err := readSettingsFile(opts.UserSettingsPath)
		if err != nil {
			return nil, err
		}
		if exists {
			for _, key := range proxyConflictKeys {
				val, present, err := envValue(doc, key)
				if err != nil {
					return nil, fmt.Errorf("harness: %s: %w", opts.UserSettingsPath, err)
				}
				if !present || strings.TrimSpace(val) == "" {
					continue
				}
				if isCrucibleOwnedKey(key) {
					if expected, ok := opts.Expected[key]; ok && expected == val {
						continue
					}
					if previous, ok := opts.Previous[key]; ok && previous == val {
						continue
					}
				}
				conflicts = append(conflicts, ProxyConflict{
					Key:   key,
					Where: fmt.Sprintf("in Claude Code user settings (%s)", opts.UserSettingsPath),
					Why:   "set by someone other than crucible; refusing to overwrite it",
				})
			}
		}
	}

	if opts.ManagedSettingsPath != "" {
		fileConflicts, err := settingsFileConflicts(opts.ManagedSettingsPath, "managed settings")
		if err != nil {
			return nil, err
		}
		conflicts = append(conflicts, fileConflicts...)
	}

	if opts.ProjectDir != "" {
		for _, name := range []string{"settings.json", "settings.local.json"} {
			path := filepath.Join(opts.ProjectDir, ".claude", name)
			fileConflicts, err := settingsFileConflicts(path, "project settings")
			if err != nil {
				return nil, err
			}
			conflicts = append(conflicts, fileConflicts...)
		}
	}

	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	for _, key := range proxyShellKeys {
		if val, ok := lookup(key); ok && strings.TrimSpace(val) != "" {
			conflicts = append(conflicts, ProxyConflict{
				Key:   key,
				Where: "in the shell environment",
				Why:   "set in the shell route claude on runs in; the relay dials direct, so this proxy would be silently bypassed; unset it before enabling the proxy route",
			})
		}
	}
	return conflicts, nil
}

// FindProxyKeySettings reports every settings scope crucible knows about where
// one of keys is present in the env object: Claude Code user settings, managed
// settings and project settings. The shell environment is not considered. Each
// entry names the key, the scope and the path.
func FindProxyKeySettings(opts ProxyConflictOptions, keys []string) ([]string, error) {
	var found []string
	check := func(path, scope string) error {
		if path == "" {
			return nil
		}
		doc, exists, err := readSettingsFile(path)
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
		for _, key := range keys {
			_, present, evalErr := envValue(doc, key)
			if evalErr != nil {
				return fmt.Errorf("harness: %s: %w", path, evalErr)
			}
			if present {
				found = append(found, fmt.Sprintf("%s in %s (%s)", key, scope, path))
			}
		}
		return nil
	}
	if err := check(opts.UserSettingsPath, "Claude Code user settings"); err != nil {
		return nil, err
	}
	if err := check(opts.ManagedSettingsPath, "managed settings"); err != nil {
		return nil, err
	}
	if opts.ProjectDir != "" {
		for _, name := range []string{"settings.json", "settings.local.json"} {
			path := filepath.Join(opts.ProjectDir, ".claude", name)
			if err := check(path, "project settings"); err != nil {
				return nil, err
			}
		}
	}
	return found, nil
}

func isCrucibleOwnedKey(key string) bool {
	switch key {
	case HTTPSProxyKey, NoProxyKey, NodeExtraCAKey:
		return true
	default:
		return false
	}
}

func readSettingsFile(path string) (*jsonValue, bool, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- configured Claude Code settings path.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("harness: read %s: %w", path, err)
	}
	doc, err := parseSettings(data)
	if err != nil {
		return nil, true, fmt.Errorf("harness: %s: %w", path, err)
	}
	return doc, true, nil
}

func settingsFileConflicts(path, scope string) ([]ProxyConflict, error) {
	doc, exists, err := readSettingsFile(path)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	var conflicts []ProxyConflict
	for _, key := range proxyConflictKeys {
		val, present, err := envValue(doc, key)
		if err != nil {
			return nil, fmt.Errorf("harness: %s: %w", path, err)
		}
		if !present || strings.TrimSpace(val) == "" {
			continue
		}
		conflicts = append(conflicts, ProxyConflict{
			Key:   key,
			Where: fmt.Sprintf("in %s (%s)", scope, path),
			Why:   "set outside crucible; remove it before enabling the proxy route",
		})
	}
	return conflicts, nil
}
