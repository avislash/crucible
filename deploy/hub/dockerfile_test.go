package hub_test

import (
	"context"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// TestDockerfileCopiesBuildDependencies guards the hub image build. The build
// context is the repository root, but the Dockerfile copies only the paths the
// binary needs. If a package imported by ./cmd/crucible (directly or
// transitively) lives outside every copied path, `docker build` fails with
// "no required module provides package". This test resolves the real import
// graph with `go list -deps` and checks each module-local package's source and
// embedded files against the Dockerfile's COPY sources.
func TestDockerfileCopiesBuildDependencies(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH; cannot resolve the build dependency graph")
	}

	root := repoRoot(t)

	module, err := goListModule(t.Context(), root)
	if err != nil {
		t.Fatalf("go list -m: %v", err)
	}

	dockerfile := filepath.Join(root, "deploy", "hub", "Dockerfile")
	sources := dockerfileBuildCopySources(t, dockerfile)
	if len(sources) == 0 {
		t.Fatalf("%s: no COPY sources found in the build stage", dockerfile)
	}

	listCmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f",
		"{{.ImportPath}}|{{.Dir}}|{{join .GoFiles \",\"}}|{{join .EmbedFiles \",\"}}",
		"./cmd/crucible")
	listCmd.Dir = root
	out, err := listCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps ./cmd/crucible: %v\n%s", err, out)
	}

	prefix := module + "/"
	checked := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			t.Fatalf("unexpected go list output line %q", line)
		}
		importPath, dir, goFiles, embedFiles := parts[0], parts[1], parts[2], parts[3]
		if importPath != module && !strings.HasPrefix(importPath, prefix) {
			continue // standard library or another module
		}
		checked++

		for _, name := range splitList(goFiles) {
			rel, err := filepath.Rel(root, filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("relativize %s: %v", filepath.Join(dir, name), err)
			}
			rel = filepath.ToSlash(rel)
			if !coveredByCopy(rel, sources) {
				t.Errorf("package %s file %s is not copied by any build-stage COPY source %v; the hub image build will fail",
					importPath, rel, sources)
			}
		}
		for _, name := range splitList(embedFiles) {
			rel, err := filepath.Rel(root, filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("relativize %s: %v", filepath.Join(dir, name), err)
			}
			rel = filepath.ToSlash(rel)
			if !coveredByCopy(rel, sources) {
				t.Errorf("package %s embeds %s, which is not copied by any build-stage COPY source %v; the hub image build will fail",
					importPath, rel, sources)
			}
		}
	}
	if checked == 0 {
		t.Fatal("go list -deps returned no module-local packages")
	}
}

// repoRoot walks up from the test's working directory to the directory holding
// go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

func goListModule(ctx context.Context, root string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-m")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// dockerfileBuildCopySources returns the source paths of every COPY
// instruction in the first (build) stage of the Dockerfile. COPY --from
// instructions are ignored: they copy from another stage, not from the build
// context.
func dockerfileBuildCopySources(t *testing.T, dockerfile string) []string {
	t.Helper()
	//nolint:gosec // path is derived from the repository root, not user input
	data, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatalf("read %s: %v", dockerfile, err)
	}

	var sources []string
	inStage := false
	for _, line := range logicalLines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			if inStage {
				// The build stage is the first stage; stop at the next FROM.
				return sources
			}
			inStage = true
		case "COPY":
			if !inStage {
				continue
			}
			var args []string
			fromStage := false
			for _, arg := range fields[1:] {
				if strings.HasPrefix(arg, "--") {
					if strings.HasPrefix(arg, "--from") {
						fromStage = true
					}
					continue
				}
				args = append(args, arg)
			}
			if fromStage || len(args) < 2 {
				continue
			}
			// The final argument is the destination; the rest are sources.
			sources = append(sources, args[:len(args)-1]...)
		}
	}
	return sources
}

// logicalLines joins Dockerfile continuation lines (trailing backslash) and
// drops comment-only lines.
func logicalLines(data string) []string {
	var lines []string
	var current strings.Builder
	for _, line := range strings.Split(data, "\n") {
		trimmed := strings.TrimRight(line, " \t\r")
		if strings.HasSuffix(trimmed, "\\") {
			current.WriteString(strings.TrimSuffix(trimmed, "\\"))
			current.WriteString(" ")
			continue
		}
		current.WriteString(line)
		lines = append(lines, current.String())
		current.Reset()
	}
	if current.Len() > 0 {
		lines = append(lines, current.String())
	}
	return lines
}

// coveredByCopy reports whether a repository-relative file is provided by one
// of the COPY sources. A source matches when it is the file itself, a parent
// directory of it, or a glob that matches it.
func coveredByCopy(rel string, sources []string) bool {
	for _, src := range sources {
		src = path.Clean(filepath.ToSlash(src))
		if src == "." || src == rel {
			return true
		}
		if strings.HasPrefix(rel, src+"/") {
			return true
		}
		if strings.ContainsAny(src, "*?[") {
			if ok, err := path.Match(src, rel); err == nil && ok {
				return true
			}
		}
	}
	return false
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}
