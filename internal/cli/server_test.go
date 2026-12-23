package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/avislash/crucible/internal/server/hubkey"
)

func TestIsLoopbackListen(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8800": true,
		"127.0.0.2:8800": true,
		"[::1]:8800":     true,
		"localhost:8800": true,
		"LOCALHOST:8800": true,
		"0.0.0.0:8800":   false,
		":8800":          false,
		"192.168.1.5:80": false,
		"[::]:8800":      false,
		"127.0.0.1":      false, // no port
		"not-an-address": false,
	}
	for address, want := range cases {
		if got := isLoopbackListen(address); got != want {
			t.Errorf("isLoopbackListen(%q) = %v, want %v", address, got, want)
		}
	}
}

func TestServerAPIRequiresDatabaseURL(t *testing.T) {
	t.Setenv("CRUCIBLE_DATABASE_URL", "")
	code, _, stderr := run("server", "api", "--listen", "127.0.0.1:0")
	if code != 1 {
		t.Fatalf("Execute(server api) = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "CRUCIBLE_DATABASE_URL") {
		t.Errorf("stderr = %q, want it to mention CRUCIBLE_DATABASE_URL", stderr)
	}
}

func TestServerAPIRejectsInvalidListenAddress(t *testing.T) {
	t.Setenv("CRUCIBLE_DATABASE_URL", "postgres://user:secret@127.0.0.1:1/crucible")
	code, _, stderr := run("server", "api", "--listen", "not-an-address")
	if code != 1 {
		t.Fatalf("Execute(server api) = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "invalid --listen") {
		t.Errorf("stderr = %q, want it to say the listen address is invalid", stderr)
	}
	if strings.Contains(stderr, "secret") {
		t.Errorf("stderr leaks the database password: %q", stderr)
	}
}

func TestServerAPIRefusesNonLoopbackByDefault(t *testing.T) {
	t.Setenv("CRUCIBLE_DATABASE_URL", "postgres://user:secret@127.0.0.1:1/crucible")
	code, _, stderr := run("server", "api", "--listen", "0.0.0.0:8800")
	if code != 1 {
		t.Fatalf("Execute(server api) = %d, want 1; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "--allow-non-loopback") {
		t.Errorf("stderr = %q, want it to mention --allow-non-loopback", stderr)
	}
	if strings.Contains(stderr, "secret") {
		t.Errorf("stderr leaks the database password: %q", stderr)
	}
}

func TestServerAPIDatabaseErrorDoesNotLeakPassword(t *testing.T) {
	// Port 1 on loopback refuses immediately; the point is the error path, not
	// the connection.
	t.Setenv("CRUCIBLE_DATABASE_URL",
		"postgres://user:supersecret@127.0.0.1:1/crucible?connect_timeout=1&sslmode=disable")
	code, _, stderr := run("server", "api", "--listen", "127.0.0.1:0")
	if code != 1 {
		t.Fatalf("Execute(server api) = %d, want 1; stderr = %q", code, stderr)
	}
	if strings.Contains(stderr, "supersecret") {
		t.Errorf("stderr leaks the database password: %q", stderr)
	}
	if strings.Contains(stderr, "postgres://user:supersecret") {
		t.Errorf("stderr leaks the database URL: %q", stderr)
	}
}

func TestLoadAPIEventKeyWithoutKeyLogsPlaintextRemain(t *testing.T) {
	t.Setenv("CRUCIBLE_PAYLOAD_KEY_FILE", "")
	var log bytes.Buffer
	if key := loadAPIEventKey(&log); key != nil {
		t.Fatal("loadAPIEventKey returned a key with no key file configured")
	}
	line := log.String()
	if strings.Count(line, "\n") != 1 {
		t.Errorf("log = %q, want exactly one line", line)
	}
	if !strings.Contains(line, "plaintext rows remain") {
		t.Errorf("log = %q, want it to say plaintext rows remain", line)
	}
}

func TestLoadAPIEventKeyRefusesUnsafeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payload.key")
	if err := os.WriteFile(path, []byte("synthetic-not-a-real-key-material"), 0o644); err != nil { //nolint:gosec // the test needs a wide mode
		t.Fatalf("write key file: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // the test needs a wide mode
		t.Fatalf("chmod key file: %v", err)
	}
	t.Setenv("CRUCIBLE_PAYLOAD_KEY_FILE", path)
	var log bytes.Buffer
	if key := loadAPIEventKey(&log); key != nil {
		t.Fatal("loadAPIEventKey accepted a wide-mode key file")
	}
	line := log.String()
	if strings.Count(line, "\n") != 1 {
		t.Errorf("log = %q, want exactly one line", line)
	}
	if !strings.Contains(line, "plaintext rows remain") {
		t.Errorf("log = %q, want it to say plaintext rows remain", line)
	}
	if strings.Contains(line, "synthetic-not-a-real-key-material") {
		t.Errorf("log leaks key file contents: %q", line)
	}
}

func TestLoadAPIEventKeyLoadsUsableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payload.key")
	if err := hubkey.WritePayloadKey(path); err != nil {
		t.Fatalf("WritePayloadKey: %v", err)
	}
	t.Setenv("CRUCIBLE_PAYLOAD_KEY_FILE", path)
	var log bytes.Buffer
	if key := loadAPIEventKey(&log); key == nil {
		t.Fatalf("loadAPIEventKey returned nil for a usable key; log = %q", log.String())
	}
	if log.Len() != 0 {
		t.Errorf("log = %q, want no line for a usable key", log.String())
	}
}
