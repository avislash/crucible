package clientcfg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

// TestCoverageDefaultAnswersAndDirPaths covers the defaults and the
// XDG_CONFIG_HOME / HOME resolution in Dir and the three path helpers.
func TestCoverageDefaultAnswersAndDirPaths(t *testing.T) {
	answers := DefaultAnswers()
	if answers.RelayPort != DefaultRelayPort || !answers.ClaudeHarness ||
		!answers.ClaudeHooks || !answers.ClaudeRouting || !answers.Service {
		t.Fatalf("DefaultAnswers() = %+v, want the documented defaults", answers)
	}

	// XDG_CONFIG_HOME wins when set.
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if dir, err := Dir(); err != nil || dir != filepath.Join(xdg, "crucible") {
		t.Errorf("Dir() = (%q, %v), want %q", dir, err, filepath.Join(xdg, "crucible"))
	}

	// Without XDG_CONFIG_HOME, the home folder is used.
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := filepath.Join(home, ".config", "crucible")
	if dir, err := Dir(); err != nil || dir != want {
		t.Errorf("Dir() = (%q, %v), want %q", dir, err, want)
	}
	for name, pathFn := range map[string]func() (string, error){
		"ConfigPath":  ConfigPath,
		"TokenPath":   TokenPath,
		"AnswersPath": AnswersPath,
	} {
		path, err := pathFn()
		if err != nil || !strings.HasPrefix(path, want) {
			t.Errorf("%s() = (%q, %v), want a path under %q", name, path, err, want)
		}
	}

	// An empty HOME makes every path helper fail, which exercises the error
	// return from Dir.
	t.Setenv("HOME", "")
	if _, err := Dir(); err == nil {
		t.Error("Dir() with an empty HOME returned no error")
	}
	for name, pathFn := range map[string]func() (string, error){
		"ConfigPath":  ConfigPath,
		"TokenPath":   TokenPath,
		"AnswersPath": AnswersPath,
	} {
		if _, err := pathFn(); err == nil {
			t.Errorf("%s() with an empty HOME returned no error", name)
		}
	}
}

// TestCoverageMarshalAnswersValidation exercises MarshalAnswers including every
// validation branch. MarshalAnswers is the pure half of SaveAnswers.
func TestCoverageMarshalAnswersValidation(t *testing.T) {
	// Success with normalization.
	data, err := MarshalAnswers(Answers{
		Hub:       "http://localhost:8800/",
		Gateway:   "http://localhost:8801/",
		RelayPort: 8803,
	})
	if err != nil {
		t.Fatalf("MarshalAnswers() error = %v", err)
	}
	if !strings.HasSuffix(string(data), "\n") {
		t.Error("MarshalAnswers() did not end with a newline")
	}
	if strings.Contains(string(data), "8800/") || strings.Contains(string(data), "8801/") {
		t.Errorf("MarshalAnswers() did not normalize addresses: %s", data)
	}

	for name, answers := range map[string]Answers{
		"bad hub":         {Hub: "ftp://localhost:8800"},
		"bad gateway":     {Gateway: "ftp://localhost:8801"},
		"gateway path":    {Gateway: "http://localhost:8801/base"},
		"bad relay port":  {RelayPort: 70000},
		"negative port":   {RelayPort: -1},
		"hub with secret": {Hub: "http://user:secret@localhost:8800"}, //nolint:gosec // synthetic test value, not a credential.
	} {
		if _, err := MarshalAnswers(answers); err == nil {
			t.Errorf("MarshalAnswers(%s) returned no error", name)
		}
	}
}

// TestCoverageDeleteTokensErrorBranches covers the error-collection paths in
// DeleteTokens and removeTokenFile.
func TestCoverageDeleteTokensErrorBranches(t *testing.T) {
	useTempConfig(t)

	// An address that KeychainAccount rejects is collected as one error.
	if err := DeleteTokens("not-a-hub-address"); err == nil {
		t.Error("DeleteTokens() with an invalid hub returned no error")
	}

	// A generic keychain delete failure is reported, and the missing file is
	// still fine.
	keyring.MockInitWithError(errors.New("synthetic keychain failure"))
	if err := DeleteTokens(testHub); err == nil {
		t.Error("DeleteTokens() with a failing keychain returned no error")
	}
	if err := DeleteTokens(testHub); err == nil || !strings.Contains(err.Error(), "keychain") {
		t.Errorf("DeleteTokens() = %v, want a keychain error", err)
	}

	// A non-empty directory where the token file should be makes os.Remove
	// fail, which exercises removeTokenFile's error return.
	keyring.MockInit()
	path := mustTokenPath(t)
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatalf("mkdir token path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "child"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write child: %v", err)
	}
	if err := DeleteTokens(testHub); err == nil || !strings.Contains(err.Error(), "delete token file") {
		t.Errorf("DeleteTokens() = %v, want a token-file delete error", err)
	}

	// removeTokenFile itself fails when the token path cannot be resolved.
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	if err := removeTokenFile(); err == nil {
		t.Error("removeTokenFile() with no config dir returned no error")
	}
}

// TestCoverageWriteAtomicErrors covers the reachable failure branches of
// writeAtomic. Failures after CreateTemp (Chmod/Write/Sync/Close on the
// temporary file) cannot be injected without a filesystem fault layer, because
// the process owns the temporary file; they are noted rather than tested.
func TestCoverageWriteAtomicErrors(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nested", "file.json")
		if err := writeAtomic(path, []byte("data\n")); err != nil {
			t.Fatalf("writeAtomic() error = %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("mode = %04o, want 0600", info.Mode().Perm())
		}
	})

	t.Run("mkdir error", func(t *testing.T) {
		dir := t.TempDir()
		blocker := filepath.Join(dir, "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		path := filepath.Join(blocker, "sub", "file.json")
		if err := writeAtomic(path, []byte("data")); err == nil || !strings.Contains(err.Error(), "create folder") {
			t.Errorf("writeAtomic() = %v, want a create-folder error", err)
		}
	})

	// writeAtomic chmods the folder to 0700 before creating the temporary file,
	// so a read-only folder does not make os.CreateTemp fail. The remaining
	// branches (Chmod on the folder or the temporary file, Write, Sync and
	// Close) can only fail through filesystem fault injection, which this
	// package has no seam for. They are left uncovered rather than asserted
	// with a fake.

	t.Run("rename error", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatalf("mkdir target: %v", err)
		}
		if err := os.WriteFile(filepath.Join(target, "child"), []byte("x"), 0o600); err != nil {
			t.Fatalf("write child: %v", err)
		}
		if err := writeAtomic(target, []byte("data")); err == nil || !strings.Contains(err.Error(), "replace") {
			t.Errorf("writeAtomic() = %v, want a replace error", err)
		}
	})
}
