package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/avislash/crucible/internal/version"
)

// run executes the CLI and returns the exit code, stdout and stderr.
func run(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := Execute(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestVersionCommand(t *testing.T) {
	code, stdout, stderr := run("version")
	if code != 0 {
		t.Fatalf("Execute(version) = %d, want 0; stderr = %q", code, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty", stderr)
	}
	if !strings.HasSuffix(stdout, "\n") || strings.Count(stdout, "\n") != 1 {
		t.Errorf("stdout = %q, want exactly one line ending in a newline", stdout)
	}
	if !strings.HasPrefix(stdout, "crucible ") {
		t.Errorf("stdout = %q, want it to start with %q", stdout, "crucible ")
	}
}

func TestVersionFlagMatchesCommand(t *testing.T) {
	code, fromFlag, stderr := run("--version")
	if code != 0 {
		t.Fatalf("Execute(--version) = %d, want 0; stderr = %q", code, stderr)
	}
	code, fromCommand, stderr := run("version")
	if code != 0 {
		t.Fatalf("Execute(version) = %d, want 0; stderr = %q", code, stderr)
	}
	if fromFlag != fromCommand {
		t.Errorf("--version printed %q, version printed %q; want identical", fromFlag, fromCommand)
	}
}

func TestVersionJSON(t *testing.T) {
	code, stdout, stderr := run("version", "--json")
	if code != 0 {
		t.Fatalf("Execute(version --json) = %d, want 0; stderr = %q", code, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty", stderr)
	}
	var info version.Info
	if err := json.Unmarshal([]byte(stdout), &info); err != nil {
		t.Fatalf("decoding stdout %q: %v", stdout, err)
	}
	if info.GoVersion == "" {
		t.Error("go_version is empty")
	}
	if info.Platform == "" {
		t.Error("platform is empty")
	}
}

func TestVersionRejectsExtraArg(t *testing.T) {
	code, _, stderr := run("version", "extra-arg")
	if code != 1 {
		t.Fatalf("Execute(version extra-arg) = %d, want 1", code)
	}
	if !strings.HasPrefix(stderr, "crucible: ") {
		t.Errorf("stderr = %q, want it to start with %q", stderr, "crucible: ")
	}
}

func TestUnknownCommand(t *testing.T) {
	code, _, stderr := run("no-such-command")
	if code != 1 {
		t.Fatalf("Execute(no-such-command) = %d, want 1", code)
	}
	if !strings.HasPrefix(stderr, "crucible: ") {
		t.Errorf("stderr = %q, want it to start with %q", stderr, "crucible: ")
	}
}
