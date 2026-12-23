package gw

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// upstreamTestHook is the symbol SetUpstreamForTest exports when it is
// compiled in.
const upstreamTestHook = "github.com/avislash/crucible/internal/server/gw.SetUpstreamForTest"

// TestUpstreamTestHookIsNotBuilt guards the promise that the shipped gateway
// cannot be pointed anywhere but Anthropic. SetUpstreamForTest is a test hook
// and must be behind //go:build e2e, so a normal build must not contain it.
func TestUpstreamTestHookIsNotBuilt(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not on PATH")
	}
	root := moduleRoot(t, goTool)

	dir := t.TempDir()
	binary := filepath.Join(dir, "crucible")
	runGo(t, root, goTool, "build", "-o", binary, "./cmd/crucible")
	assertNoSymbol(t, goTool, binary, upstreamTestHook)

	// The linker dead-code-eliminates an exported function that nothing calls,
	// so the shipped binary does not name it even when the file is compiled in.
	// The package archive keeps every exported function, so this catches the
	// file losing its //go:build e2e constraint.
	archive := filepath.Join(dir, "gw.a")
	runGo(t, root, goTool, "build", "-buildmode=archive", "-o", archive, "./internal/server/gw")
	assertNoSymbol(t, goTool, archive, upstreamTestHook)
}

func moduleRoot(t *testing.T, goTool string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), goTool, "env", "GOMOD").Output() //nolint:gosec // goTool comes from exec.LookPath.
	if err != nil {
		t.Fatalf("go env GOMOD: %v", err)
	}
	mod := strings.TrimSpace(string(out))
	if mod == "" || mod == os.DevNull {
		t.Skip("not inside a Go module")
	}
	return filepath.Dir(mod)
}

func runGo(t *testing.T, dir, goTool string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), goTool, args...) //nolint:gosec // goTool comes from exec.LookPath and args are fixed.
	cmd.Dir = dir
	// A normal build, whatever tags the caller's environment asks for.
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func assertNoSymbol(t *testing.T, goTool, file, symbol string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), goTool, "tool", "nm", file).CombinedOutput() //nolint:gosec // goTool comes from exec.LookPath and file is a temp path.
	if err != nil {
		t.Fatalf("go tool nm %s: %v\n%s", file, err, out)
	}
	if strings.Contains(string(out), symbol) {
		t.Errorf("%s contains %s; the test hook must be behind //go:build e2e", file, symbol)
	}
}
