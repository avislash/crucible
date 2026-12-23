// Package clientcfg stores a work machine's client settings: the hub address,
// the name it was paired under, and where its machine token lives.
//
// The token itself never goes in client.json. It is kept in the system
// keychain when one is available and otherwise in a private file
// ($XDG_CONFIG_HOME/crucible/machine-token, default ~/.config/crucible/).
package clientcfg

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/zalando/go-keyring"

	"github.com/avislash/crucible/internal/outbox"
)

const (
	// KeychainService is the keychain service every crucible token uses.
	KeychainService = "crucible"

	// DefaultRelayPort is the loopback port the local relay listens on. It
	// matches relay.DefaultPort.
	DefaultRelayPort = 8803

	configFileName  = "client.json"
	answersFileName = "answers.json"
	tokenFileName   = "machine-token"
	tokenAccount    = "machine-token@"

	// TerminalOn allows browser terminal access from the hub.
	TerminalOn = "on"
	// TerminalOff refuses browser terminal access from the hub.
	TerminalOff = "off"
)

// ErrNotConfigured means this machine has no client.json yet.
var ErrNotConfigured = errors.New("clientcfg: not configured")

// RevokedTokenMessage is the plain explanation shown when the hub answers 401
// to this machine's token. It names the exact command that fixes it.
const RevokedTokenMessage = "this machine's token was revoked or is unknown on the hub — run `crucible pair --force`"

// ErrTokenNotFound means the recorded store has no token for the hub.
var ErrTokenNotFound = errors.New("clientcfg: machine token not found")

// TokenStore names where a machine token is kept.
type TokenStore string

const (
	// StoreKeychain keeps the token in the system keychain.
	StoreKeychain TokenStore = "keychain"
	// StoreFile keeps the token in the private fallback file.
	StoreFile TokenStore = "file"
)

func (s TokenStore) valid() bool {
	return s == StoreKeychain || s == StoreFile
}

// Config is the content of client.json. It never contains the token.
//
// Gateway is the hub gateway base used by the local relay; RelayPort is the
// loopback port the relay listens on. Both are set by `crucible init client`
// and are the only source of the relay's hub address.
type Config struct {
	Hub        string     `json:"hub"`
	Name       string     `json:"name"`
	TokenStore TokenStore `json:"token_store"`
	Gateway    string     `json:"gateway,omitempty"`
	RelayPort  int        `json:"relay_port,omitempty"`
	// Terminal controls whether this machine allows browser terminal access
	// from the hub. It is "on" or "off"; an existing client.json without the
	// key is treated as on, so browser terminals keep working after an update.
	Terminal string `json:"terminal,omitempty"`
}

// TerminalEnabled reports whether browser terminal access from the hub is
// allowed on this machine. A missing value means on.
func (c Config) TerminalEnabled() bool {
	return c.Terminal != TerminalOff
}

func validateTerminal(value string) error {
	if value != "" && value != TerminalOn && value != TerminalOff {
		return fmt.Errorf("clientcfg: unknown terminal setting %q; use %q or %q", value, TerminalOn, TerminalOff)
	}
	return nil
}

// Answers are the choices `crucible init client` remembers between runs. They
// live next to client.json and never contain a token.
type Answers struct {
	Hub           string `json:"hub,omitempty"`
	Gateway       string `json:"gateway,omitempty"`
	RelayPort     int    `json:"relay_port,omitempty"`
	ClaudeHarness bool   `json:"claude_harness"`
	ClaudeHooks   bool   `json:"claude_hooks"`
	ClaudeRouting bool   `json:"claude_routing"`
	ClaudeAlias   bool   `json:"claude_alias"`
	// ClaudeAliasAsked distinguishes a recorded alias answer ("yes" or "no")
	// from an old answers.json that predates the alias question. Files written
	// before the question existed omit the field, so the choice is undecided.
	ClaudeAliasAsked bool `json:"claude_alias_asked,omitempty"`
	Service          bool `json:"service"`
}

// DefaultAnswers returns the answers used before anything has been saved.
func DefaultAnswers() Answers {
	return Answers{
		RelayPort:     DefaultRelayPort,
		ClaudeHarness: true,
		ClaudeHooks:   true,
		ClaudeRouting: true,
		ClaudeAlias:   true,
		Service:       true,
	}
}

// Dir returns the crucible config folder: $XDG_CONFIG_HOME/crucible when
// XDG_CONFIG_HOME is set, otherwise ~/.config/crucible.
func Dir() (string, error) {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "crucible"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("clientcfg: find home folder: %w", err)
	}
	return filepath.Join(home, ".config", "crucible"), nil
}

// ConfigPath returns the client.json path.
func ConfigPath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, configFileName), nil
}

// TokenPath returns the fallback token file path.
func TokenPath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, tokenFileName), nil
}

// AnswersPath returns the answers.json path.
func AnswersPath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, answersFileName), nil
}

// LoadAnswers reads answers.json. A missing file returns ErrNotConfigured.
func LoadAnswers() (Answers, error) {
	path, err := AnswersPath()
	if err != nil {
		return Answers{}, err
	}
	// #nosec G304 -- path is the configured client settings location.
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Answers{}, ErrNotConfigured
	}
	if err != nil {
		return Answers{}, fmt.Errorf("clientcfg: read %s: %w", path, err)
	}
	var answers Answers
	if err := json.Unmarshal(data, &answers); err != nil {
		return Answers{}, fmt.Errorf("clientcfg: decode %s: %w", path, err)
	}
	if answers.Gateway != "" {
		canonical, err := NormalizeGateway(answers.Gateway)
		if err != nil {
			return Answers{}, err
		}
		answers.Gateway = canonical
	}
	if err := validateRelayPort(answers.RelayPort); err != nil {
		return Answers{}, err
	}
	return answers, nil
}

// SaveAnswers writes answers.json atomically with mode 0600 in a 0700 folder.
func SaveAnswers(answers Answers) error {
	if answers.Hub != "" {
		canonical, err := NormalizeHub(answers.Hub)
		if err != nil {
			return err
		}
		answers.Hub = canonical
	}
	if answers.Gateway != "" {
		canonical, err := NormalizeGateway(answers.Gateway)
		if err != nil {
			return err
		}
		answers.Gateway = canonical
	}
	if err := validateRelayPort(answers.RelayPort); err != nil {
		return err
	}
	data, err := json.Marshal(answers)
	if err != nil {
		return fmt.Errorf("clientcfg: encode answers: %w", err)
	}
	data = append(data, '\n')

	path, err := AnswersPath()
	if err != nil {
		return err
	}
	return writeAtomic(path, data)
}

// MarshalAnswers returns the bytes SaveAnswers would write.
func MarshalAnswers(answers Answers) ([]byte, error) {
	if answers.Hub != "" {
		canonical, err := NormalizeHub(answers.Hub)
		if err != nil {
			return nil, err
		}
		answers.Hub = canonical
	}
	if answers.Gateway != "" {
		canonical, err := NormalizeGateway(answers.Gateway)
		if err != nil {
			return nil, err
		}
		answers.Gateway = canonical
	}
	if err := validateRelayPort(answers.RelayPort); err != nil {
		return nil, err
	}
	data, err := json.Marshal(answers)
	if err != nil {
		return nil, fmt.Errorf("clientcfg: encode answers: %w", err)
	}
	return append(data, '\n'), nil
}

// MarshalConfig returns the bytes Save would write.
func MarshalConfig(cfg Config) ([]byte, error) {
	if cfg.TokenStore != "" && !cfg.TokenStore.valid() {
		return nil, fmt.Errorf("clientcfg: unknown token store %q", cfg.TokenStore)
	}
	if err := validateTerminal(cfg.Terminal); err != nil {
		return nil, err
	}
	if cfg.Hub != "" {
		canonical, err := NormalizeHub(cfg.Hub)
		if err != nil {
			return nil, err
		}
		cfg.Hub = canonical
	}
	if cfg.Gateway != "" {
		canonical, err := NormalizeGateway(cfg.Gateway)
		if err != nil {
			return nil, err
		}
		cfg.Gateway = canonical
	}
	if err := validateRelayPort(cfg.RelayPort); err != nil {
		return nil, err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("clientcfg: encode client settings: %w", err)
	}
	return append(data, '\n'), nil
}

func validateRelayPort(port int) error {
	if port != 0 && (port < 1 || port > 65535) {
		return fmt.Errorf("clientcfg: relay port %d is outside 1-65535", port)
	}
	return nil
}

// Load reads client.json. A missing file returns ErrNotConfigured. The stored
// hub address is normalized, and an unknown token_store is rejected.
func Load() (Config, error) {
	path, err := ConfigPath()
	if err != nil {
		return Config{}, err
	}
	// #nosec G304 -- path is the configured client settings location.
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, ErrNotConfigured
	}
	if err != nil {
		return Config{}, fmt.Errorf("clientcfg: read %s: %w", path, err)
	}

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("clientcfg: decode %s: %w", path, err)
	}
	if cfg.TokenStore != "" && !cfg.TokenStore.valid() {
		return Config{}, fmt.Errorf("clientcfg: unknown token store %q", cfg.TokenStore)
	}
	if err := validateTerminal(cfg.Terminal); err != nil {
		return Config{}, err
	}
	if cfg.Hub != "" {
		canonical, err := NormalizeHub(cfg.Hub)
		if err != nil {
			return Config{}, err
		}
		cfg.Hub = canonical
	}
	if cfg.Gateway != "" {
		canonical, err := NormalizeGateway(cfg.Gateway)
		if err != nil {
			return Config{}, err
		}
		cfg.Gateway = canonical
	}
	if err := validateRelayPort(cfg.RelayPort); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// SavePairing updates only hub, name and token_store in client.json. Every
// other field already in the file (gateway, relay_port and any future fields)
// is left as it was, so `crucible pair` never drops settings it does not own.
// The hub address is normalized first; an unknown token store is rejected.
func SavePairing(hub, name string, store TokenStore) error {
	if store != "" && !store.valid() {
		return fmt.Errorf("clientcfg: unknown token store %q", store)
	}
	canonical, err := NormalizeHub(hub)
	if err != nil {
		return err
	}
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	raw := map[string]json.RawMessage{}
	data, readErr := os.ReadFile(path) // #nosec G304 -- path is the configured client settings location.
	switch {
	case readErr == nil:
		if err := json.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("clientcfg: decode %s: %w", path, err)
		}
	case errors.Is(readErr, fs.ErrNotExist):
		// Start a new file.
	default:
		return fmt.Errorf("clientcfg: read %s: %w", path, readErr)
	}
	set := func(key, value string) error {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		raw[key] = encoded
		return nil
	}
	if err := set("hub", canonical); err != nil {
		return err
	}
	if err := set("name", name); err != nil {
		return err
	}
	if err := set("token_store", string(store)); err != nil {
		return err
	}
	out, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("clientcfg: encode client settings: %w", err)
	}
	out = append(out, '\n')
	return writeAtomic(path, out)
}

// SetTerminal updates only the terminal setting in client.json. Every other
// field already in the file is left as it was, so changing terminal access
// never drops settings it does not own. A missing client.json returns
// ErrNotConfigured.
func SetTerminal(enabled bool) error {
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	// #nosec G304 -- path is the configured client settings location.
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotConfigured
	}
	if err != nil {
		return fmt.Errorf("clientcfg: read %s: %w", path, err)
	}
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("clientcfg: decode %s: %w", path, err)
	}
	value := TerminalOff
	if enabled {
		value = TerminalOn
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	raw["terminal"] = encoded
	out, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("clientcfg: encode client settings: %w", err)
	}
	out = append(out, '\n')
	return writeAtomic(path, out)
}

// Save writes client.json atomically with mode 0600 in a 0700 folder. The hub
// and gateway addresses are normalized first; an unknown token store or an
// invalid relay port is rejected.
func Save(cfg Config) error {
	data, err := MarshalConfig(cfg)
	if err != nil {
		return err
	}
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	return writeAtomic(path, data)
}

// NormalizeHub validates a hub address and returns its canonical form.
func NormalizeHub(hub string) (string, error) {
	canonical, _, err := outbox.ParseHubAddress(hub)
	if err != nil {
		return "", err
	}
	if err := rejectUserinfo(canonical); err != nil {
		return "", err
	}
	return canonical, nil
}

// NormalizeGateway validates a hub gateway base address and returns its
// canonical form. Plain http is allowed only for loopback hosts, and the
// gateway must not have a path: the relay prepends the /anthropic route
// itself.
func NormalizeGateway(gateway string) (string, error) {
	canonical, _, err := outbox.ParseHubAddress(gateway)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(canonical)
	if err != nil {
		return "", fmt.Errorf("clientcfg: invalid gateway address: %w", err)
	}
	if err := rejectUserinfo(canonical); err != nil {
		return "", err
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("clientcfg: gateway address must not have a path, got %q", u.Path)
	}
	return canonical, nil
}

// rejectUserinfo refuses an address that carries a username or password. Such
// credentials would otherwise be sent by the HTTP client and could leak from a
// config file or a log.
func rejectUserinfo(address string) error {
	u, err := url.Parse(address)
	if err != nil {
		return fmt.Errorf("clientcfg: invalid address: %w", err)
	}
	if u.User != nil {
		return errors.New("clientcfg: address must not contain a username or password")
	}
	return nil
}

// KeychainAccount returns the keychain account for a hub:
// "machine-token@<hub host:port>". The service is always KeychainService.
func KeychainAccount(hub string) (string, error) {
	_, host, err := outbox.ParseHubAddress(hub)
	if err != nil {
		return "", err
	}
	return tokenAccount + host, nil
}

// SaveToken stores a machine token, preferring the system keychain. When the
// keychain is unavailable it falls back to the private token file. It returns
// which store was used. The token is never returned or logged by callers.
func SaveToken(hub, token string, preferKeychain bool) (TokenStore, error) {
	if strings.TrimSpace(token) == "" {
		return "", errors.New("clientcfg: machine token is empty")
	}

	if preferKeychain {
		account, err := KeychainAccount(hub)
		if err == nil {
			if err := keyring.Set(KeychainService, account, token); err == nil {
				// Do not leave a stale fallback copy when the keychain works.
				_ = removeTokenFile()
				return StoreKeychain, nil
			}
		}
	}

	path, err := TokenPath()
	if err != nil {
		return "", err
	}
	if err := writeAtomic(path, []byte(token+"\n")); err != nil {
		return "", err
	}
	return StoreFile, nil
}

// LoadToken reads the token from the recorded store. A keychain that cannot be
// read (for example because it is locked at login) and a missing or unsafe
// file both return an error.
func LoadToken(hub string, store TokenStore) (string, error) {
	switch store {
	case StoreKeychain:
		account, err := KeychainAccount(hub)
		if err != nil {
			return "", err
		}
		token, err := keyring.Get(KeychainService, account)
		if errors.Is(err, keyring.ErrNotFound) {
			return "", ErrTokenNotFound
		}
		if err != nil {
			return "", fmt.Errorf("clientcfg: read keychain token: %w", err)
		}
		if token == "" {
			return "", ErrTokenNotFound
		}
		return token, nil
	case StoreFile:
		path, err := TokenPath()
		if err != nil {
			return "", err
		}
		return readTokenFile(path)
	default:
		return "", fmt.Errorf("clientcfg: unknown token store %q", store)
	}
}

// DeleteTokens removes the token from both the keychain and the fallback file.
// Missing entries are not an error. Keychain failures are reported but do not
// stop the file from being removed.
func DeleteTokens(hub string) error {
	var errs []error

	if account, err := KeychainAccount(hub); err != nil {
		errs = append(errs, err)
	} else if err := keyring.Delete(KeychainService, account); err != nil &&
		!errors.Is(err, keyring.ErrNotFound) && !errors.Is(err, keyring.ErrUnsupportedPlatform) {
		errs = append(errs, fmt.Errorf("clientcfg: delete keychain token: %w", err))
	}

	if err := removeTokenFile(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func removeTokenFile() error {
	path, err := TokenPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("clientcfg: delete token file %s: %w", path, err)
	}
	return nil
}

// readTokenFile reads the fallback token file. It refuses a symlink, anything
// that is not a regular file, and a mode with any bit outside 0600.
func readTokenFile(path string) (string, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrTokenNotFound
	}
	if err != nil {
		return "", fmt.Errorf("clientcfg: inspect token file %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("clientcfg: refusing to read %s: it is a symlink", path)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("clientcfg: refusing to read %s: it is not a regular file", path)
	}
	if perm := fi.Mode().Perm(); perm&^0o600 != 0 {
		return "", fmt.Errorf("clientcfg: refusing to read %s: mode %04o is wider than 0600", path, perm)
	}
	// #nosec G304 -- path is the configured token location.
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("clientcfg: read token file %s: %w", path, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", ErrTokenNotFound
	}
	return token, nil
}

// writeAtomic writes data to path through a temporary file in the same folder
// and renames it into place. The folder is 0700 and the file is 0600.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("clientcfg: create folder %s: %w", dir, err)
	}
	// #nosec G302 -- this is a folder, and 0700 (owner-only) is its private mode.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("clientcfg: set mode on folder %s: %w", dir, err)
	}

	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("clientcfg: create temporary file in %s: %w", dir, err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()

	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("clientcfg: set mode on %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("clientcfg: write %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("clientcfg: sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("clientcfg: close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("clientcfg: replace %s: %w", path, err)
	}
	return nil
}
