package clientcfg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

const testHub = "http://localhost:8800"

func useTempConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	return dir
}

func TestLoadNotConfigured(t *testing.T) {
	useTempConfig(t)
	if _, err := Load(); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Load() = %v, want ErrNotConfigured", err)
	}
}

func TestConfigRoundTripAndPermissions(t *testing.T) {
	dir := useTempConfig(t)
	cfg := Config{Hub: "http://localhost:8800/", Name: "laptop", TokenStore: StoreFile}
	if err := Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	path, err := ConfigPath()
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	if want := filepath.Join(dir, "crucible", "client.json"); path != want {
		t.Errorf("ConfigPath = %q, want %q", path, want)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("client.json mode = %04o, want 0600", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("stat folder: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("config folder mode = %04o, want 0700", perm)
	}

	// #nosec G304 -- the path is the test's own config file.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read client.json: %v", err)
	}
	if strings.Contains(string(data), "synthetic-token") {
		t.Error("client.json contains a machine token")
	}

	got, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Hub != "http://localhost:8800" {
		t.Errorf("hub = %q, want the trailing slash removed", got.Hub)
	}
	if got.Name != "laptop" || got.TokenStore != StoreFile {
		t.Errorf("config = %+v, want name laptop and token store file", got)
	}
}

func TestConfigRejectsUnknownTokenStore(t *testing.T) {
	useTempConfig(t)
	path, err := ConfigPath()
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"hub":"http://localhost:8800","name":"laptop","token_store":"elsewhere"}`), 0o600); err != nil {
		t.Fatalf("write client.json: %v", err)
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "unknown token store") {
		t.Fatalf("Load() = %v, want an unknown token store error", err)
	}
}

func TestKeychainAccount(t *testing.T) {
	account, err := KeychainAccount(testHub)
	if err != nil {
		t.Fatalf("KeychainAccount: %v", err)
	}
	if want := "machine-token@localhost:8800"; account != want {
		t.Errorf("account = %q, want %q", account, want)
	}
	if KeychainService != "crucible" {
		t.Errorf("KeychainService = %q, want crucible", KeychainService)
	}
	if _, err := KeychainAccount("http://example.com"); err == nil {
		t.Error("KeychainAccount accepted plain http for a non-loopback host")
	}
}

func TestKeychainTokenRoundTrip(t *testing.T) {
	useTempConfig(t)
	keyring.MockInit()

	store, err := SaveToken(testHub, "synthetic-token", true)
	if err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if store != StoreKeychain {
		t.Fatalf("store = %q, want keychain", store)
	}
	// No fallback file is left behind when the keychain works.
	if _, err := os.Stat(filepath.Join(mustDir(t), "machine-token")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("token file exists after a keychain save: %v", err)
	}

	token, err := LoadToken(testHub, StoreKeychain)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if token != "synthetic-token" {
		t.Error("token does not match the value saved to the keychain")
	}

	if err := DeleteTokens(testHub); err != nil {
		t.Fatalf("DeleteTokens: %v", err)
	}
	if _, err := LoadToken(testHub, StoreKeychain); !errors.Is(err, ErrTokenNotFound) {
		t.Errorf("LoadToken after delete = %v, want ErrTokenNotFound", err)
	}
}

func TestFileFallbackWhenKeychainErrors(t *testing.T) {
	useTempConfig(t)
	keyring.MockInitWithError(errors.New("keychain unavailable"))

	store, err := SaveToken(testHub, "fallback-token", true)
	if err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if store != StoreFile {
		t.Fatalf("store = %q, want file", store)
	}

	path, err := TokenPath()
	if err != nil {
		t.Fatalf("TokenPath: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("token file mode = %04o, want 0600", perm)
	}

	token, err := LoadToken(testHub, StoreFile)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if token != "fallback-token" {
		t.Error("token does not match the value saved to the file")
	}

	// The recorded keychain store has nothing because the save fell back.
	if _, err := LoadToken(testHub, StoreKeychain); err == nil {
		t.Error("LoadToken from the keychain succeeded after a file fallback")
	}
}

func TestTokenFileRefusesWideMode(t *testing.T) {
	useTempConfig(t)
	path := mustTokenPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// #nosec G306 -- the test deliberately writes a mode wider than 0600.
	if err := os.WriteFile(path, []byte("wide-token\n"), 0o644); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	_, err := LoadToken(testHub, StoreFile)
	if err == nil || !strings.Contains(err.Error(), "wider than 0600") {
		t.Fatalf("LoadToken() = %v, want a wider-than-0600 error", err)
	}
}

func TestTokenFileRefusesSymlink(t *testing.T) {
	useTempConfig(t)
	target := filepath.Join(mustDir(t), "real-token")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(target, []byte("symlink-token\n"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	path := mustTokenPath(t)
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	_, err := LoadToken(testHub, StoreFile)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("LoadToken() = %v, want a symlink refusal", err)
	}
}

func TestDeleteTokensRemovesBoth(t *testing.T) {
	useTempConfig(t)
	keyring.MockInit()

	// Put a token in both stores.
	if _, err := SaveToken(testHub, "keychain-token", true); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	path := mustTokenPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("file-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	if err := DeleteTokens(testHub); err != nil {
		t.Fatalf("DeleteTokens: %v", err)
	}
	if _, err := LoadToken(testHub, StoreKeychain); !errors.Is(err, ErrTokenNotFound) {
		t.Errorf("keychain token survived: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("token file survived: %v", err)
	}
}

func TestAtomicWriteLeavesNoTemporaryFile(t *testing.T) {
	useTempConfig(t)
	keyring.MockInitWithError(errors.New("keychain unavailable"))
	if _, err := SaveToken(testHub, "atomic-token", true); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}

	entries, err := os.ReadDir(mustDir(t))
	if err != nil {
		t.Fatalf("read config folder: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			t.Errorf("temporary file %q was left behind", entry.Name())
		}
	}
}

func TestLoadTokenUnknownStore(t *testing.T) {
	useTempConfig(t)
	if _, err := LoadToken(testHub, TokenStore("elsewhere")); err == nil {
		t.Fatal("LoadToken accepted an unknown store")
	}
}

func mustDir(t *testing.T) string {
	t.Helper()
	dir, err := Dir()
	if err != nil {
		t.Fatalf("Dir: %v", err)
	}
	return dir
}

func mustTokenPath(t *testing.T) string {
	t.Helper()
	path, err := TokenPath()
	if err != nil {
		t.Fatalf("TokenPath: %v", err)
	}
	return path
}

func TestNormalizeRejectsUserinfo(t *testing.T) {
	for _, address := range []string{
		"http://user:pass@localhost:8800",
		"https://user@hub.example:8443",
		"http://user:pass@localhost:8801",
	} {
		if _, err := NormalizeHub(address); err == nil || !strings.Contains(err.Error(), "username or password") {
			t.Errorf("NormalizeHub(%q) = %v, want a userinfo refusal", address, err)
		}
		if _, err := NormalizeGateway(address); err == nil || !strings.Contains(err.Error(), "username or password") {
			t.Errorf("NormalizeGateway(%q) = %v, want a userinfo refusal", address, err)
		}
	}
}
