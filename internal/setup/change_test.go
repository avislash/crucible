package setup

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	//nolint:gosec // The path comes from the test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func TestDiff(t *testing.T) {
	t.Parallel()

	const path = "/home/user/.bashrc"

	tests := []struct {
		name string
		old  []byte
		new  []byte
		want string
	}{
		{
			name: "identical",
			old:  []byte("a\nb\n"),
			new:  []byte("a\nb\n"),
			want: "",
		},
		{
			name: "both nil",
			old:  nil,
			new:  nil,
			want: "",
		},
		{
			name: "nil old and empty new",
			old:  nil,
			new:  []byte{},
			want: "",
		},
		{
			name: "modified middle line",
			old:  []byte("a\nb\nc\n"),
			new:  []byte("a\nB\nc\n"),
			want: "--- " + path + "\n" +
				"+++ " + path + "\n" +
				"@@ -1,3 +1,3 @@\n" +
				" a\n" +
				"-b\n" +
				"+B\n" +
				" c\n",
		},
		{
			name: "inserted line",
			old:  []byte("a\nb\n"),
			new:  []byte("a\nx\nb\n"),
			want: "--- " + path + "\n" +
				"+++ " + path + "\n" +
				"@@ -1,2 +1,3 @@\n" +
				" a\n" +
				"+x\n" +
				" b\n",
		},
		{
			name: "new file",
			old:  nil,
			new:  []byte("one\ntwo\n"),
			want: "--- /dev/null\n" +
				"+++ " + path + "\n" +
				"@@ -0,0 +1,2 @@\n" +
				"+one\n" +
				"+two\n",
		},
		{
			name: "existing empty file",
			old:  []byte{},
			new:  []byte("x\n"),
			want: "--- " + path + "\n" +
				"+++ " + path + "\n" +
				"@@ -0,0 +1 @@\n" +
				"+x\n",
		},
		{
			name: "lost final newline",
			old:  []byte("a\n"),
			new:  []byte("a"),
			want: "--- " + path + "\n" +
				"+++ " + path + "\n" +
				"@@ -1 +1 @@\n" +
				"-a\n" +
				"+a\n" +
				"\\ No newline at end of file\n",
		},
		{
			name: "both sides without final newline",
			old:  []byte("a\nb"),
			new:  []byte("a\nc"),
			want: "--- " + path + "\n" +
				"+++ " + path + "\n" +
				"@@ -1,2 +1,2 @@\n" +
				" a\n" +
				"-b\n" +
				"\\ No newline at end of file\n" +
				"+c\n" +
				"\\ No newline at end of file\n",
		},
		{
			name: "deleted all content",
			old:  []byte("a\nb\n"),
			new:  nil,
			want: "--- " + path + "\n" +
				"+++ " + path + "\n" +
				"@@ -1,2 +0,0 @@\n" +
				"-a\n" +
				"-b\n",
		},
		{
			name: "two separate hunks",
			old:  []byte("0\n1\n2\n3\n4\n5\n6\n7\n8\n9\n"),
			new:  []byte("A\n1\n2\n3\n4\n5\n6\n7\n8\nB\n"),
			want: "--- " + path + "\n" +
				"+++ " + path + "\n" +
				"@@ -1,4 +1,4 @@\n" +
				"-0\n" +
				"+A\n" +
				" 1\n" +
				" 2\n" +
				" 3\n" +
				"@@ -7,4 +7,4 @@\n" +
				" 6\n" +
				" 7\n" +
				" 8\n" +
				"-9\n" +
				"+B\n",
		},
		{
			name: "crlf content",
			old:  []byte("a\r\nb\r\n"),
			new:  []byte("a\r\nB\r\n"),
			want: "--- " + path + "\n" +
				"+++ " + path + "\n" +
				"@@ -1,2 +1,2 @@\n" +
				" a\r\n" +
				"-b\r\n" +
				"+B\r\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := (Change{Path: path, Old: tt.old, New: tt.new}).Diff()
			if got != tt.want {
				t.Errorf("Diff() =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestApplyWritesBackupAndNewContent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "bashrc")
	old := []byte("export PATH=/bin\n")
	newContent := []byte("export PATH=/bin\nalias claude='crucible run claude'\n")
	writeTestFile(t, path, old, 0o644)

	backupDir := filepath.Join(root, "backups", "nested")
	now := time.Date(2026, 11, 25, 15, 4, 5, 123456789, time.UTC)

	backupPath, err := Apply(Change{Path: path, Old: old, New: newContent}, backupDir, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if backupPath == "" {
		t.Fatal("Apply returned an empty backup path for an existing file")
	}

	if got := readTestFile(t, path); !bytes.Equal(got, newContent) {
		t.Errorf("target content = %q, want %q", got, newContent)
	}
	assertMode(t, path, 0o644)

	if got := readTestFile(t, backupPath); !bytes.Equal(got, old) {
		t.Errorf("backup content = %q, want %q", got, old)
	}
	assertMode(t, backupPath, 0o600)
	assertMode(t, backupDir, 0o700)

	base := filepath.Base(backupPath)
	if !strings.Contains(base, "bashrc") {
		t.Errorf("backup name %q does not contain the base name", base)
	}
	if !strings.Contains(base, "20261125T150405") {
		t.Errorf("backup name %q does not contain the timestamp", base)
	}
	if filepath.Dir(backupPath) != backupDir {
		t.Errorf("backup path %q is not in %q", backupPath, backupDir)
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".bashrc.tmp-") {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestApplyReplacesFileAtomically(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte("old\n"), 0o644)

	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}
	if _, err := Apply(Change{Path: path, Old: []byte("old\n"), New: []byte("new\n")},
		filepath.Join(root, "backups"), time.Now()); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}

	// A rename installs a new inode; an in-place write keeps the old one.
	if os.SameFile(before, after) {
		t.Error("target was written in place, not replaced by rename")
	}
	if got := readTestFile(t, path); string(got) != "new\n" {
		t.Errorf("content = %q, want %q", got, "new\n")
	}
}

func TestApplyFailsIfBackupCannotBeCreated(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte("old\n"), 0o644)

	// A regular file in the way makes the backup directory impossible.
	blocked := filepath.Join(root, "blocked")
	writeTestFile(t, blocked, []byte("not a directory\n"), 0o644)
	backupDir := filepath.Join(blocked, "backups")

	_, err := Apply(Change{Path: path, Old: []byte("old\n"), New: []byte("new\n")}, backupDir, time.Now())
	if err == nil {
		t.Fatal("Apply succeeded although the backup directory could not be created")
	}
	if got := readTestFile(t, path); string(got) != "old\n" {
		t.Errorf("target was modified although the backup failed: %q", got)
	}
}

func TestApplyPreservesPermissions(t *testing.T) {
	t.Parallel()

	for _, mode := range []os.FileMode{0o600, 0o640, 0o755} {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "rc")
			old := []byte("old\n")
			writeTestFile(t, path, old, mode)

			if _, err := Apply(Change{Path: path, Old: old, New: []byte("new\n")},
				filepath.Join(root, "backups"), time.Now()); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			assertMode(t, path, mode)
		})
	}
}

func TestApplyCreatesMissingFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "newrc")
	backupDir := filepath.Join(root, "backups")
	newContent := []byte("alias claude='crucible run claude'\n")

	backupPath, err := Apply(Change{Path: path, Old: nil, New: newContent}, backupDir, time.Now())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if backupPath != "" {
		t.Errorf("backup path = %q, want empty for a new file", backupPath)
	}
	if got := readTestFile(t, path); !bytes.Equal(got, newContent) {
		t.Errorf("content = %q, want %q", got, newContent)
	}
	assertMode(t, path, 0o644)

	if _, err := os.Stat(backupDir); !os.IsNotExist(err) {
		t.Errorf("backup directory %q should not exist for a new file (err = %v)", backupDir, err)
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".newrc.tmp-") {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestApplyRefusesChangedFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte("changed\n"), 0o644)
	backupDir := filepath.Join(root, "backups")

	_, err := Apply(Change{Path: path, Old: []byte("old\n"), New: []byte("new\n")}, backupDir, time.Now())
	if err == nil {
		t.Fatal("Apply succeeded after the file changed; want error")
	}
	if got := readTestFile(t, path); string(got) != "changed\n" {
		t.Errorf("file was modified despite the refusal: %q", got)
	}
	if _, statErr := os.Stat(backupDir); !os.IsNotExist(statErr) {
		t.Errorf("a backup was made despite the refusal (err = %v)", statErr)
	}
}

func TestApplyRefusesUnexpectedExistingFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte("surprise\n"), 0o644)

	_, err := Apply(Change{Path: path, Old: nil, New: []byte("new\n")},
		filepath.Join(root, "backups"), time.Now())
	if err == nil {
		t.Fatal("Apply created over an existing file; want error")
	}
	if got := readTestFile(t, path); string(got) != "surprise\n" {
		t.Errorf("file was modified despite the refusal: %q", got)
	}
}

func TestApplyRefusesMissingFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "gone")

	_, err := Apply(Change{Path: path, Old: []byte("old\n"), New: []byte("new\n")},
		filepath.Join(root, "backups"), time.Now())
	if err == nil {
		t.Fatal("Apply wrote to a file that vanished; want error")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("file was created despite the refusal (err = %v)", statErr)
	}
}

func TestApplyRefusesEmptyPath(t *testing.T) {
	t.Parallel()

	if _, err := Apply(Change{Path: "", Old: nil, New: []byte("x")}, t.TempDir(), time.Now()); err == nil {
		t.Fatal("Apply with an empty path succeeded; want error")
	}
}

func TestApplyThroughSymlink(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		target func(root string) string
	}{
		{
			name: "absolute symlink",
			target: func(root string) string {
				return filepath.Join(root, "real", "rc")
			},
		},
		{
			name: "relative symlink",
			target: func(_ string) string {
				return filepath.Join("real", "rc")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			realPath := filepath.Join(root, "real", "rc")
			if err := os.MkdirAll(filepath.Dir(realPath), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			old := []byte("old\n")
			writeTestFile(t, realPath, old, 0o640)

			linkPath := filepath.Join(root, "rc-link")
			linkText := tt.target(root)
			if err := os.Symlink(linkText, linkPath); err != nil {
				t.Fatalf("symlink: %v", err)
			}

			backupPath, err := Apply(Change{Path: linkPath, Old: old, New: []byte("new\n")},
				filepath.Join(root, "backups"), time.Now())
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if backupPath == "" {
				t.Error("expected a backup for an existing file")
			}

			info, err := os.Lstat(linkPath)
			if err != nil {
				t.Fatalf("lstat: %v", err)
			}
			if info.Mode()&os.ModeSymlink == 0 {
				t.Error("the symlink was replaced by a regular file")
			}
			if got, err := os.Readlink(linkPath); err != nil || got != linkText {
				t.Errorf("symlink target = %q, %v; want %q", got, err, linkText)
			}
			if got := readTestFile(t, realPath); string(got) != "new\n" {
				t.Errorf("real file content = %q, want %q", got, "new\n")
			}
			assertMode(t, realPath, 0o640)
			if got := readTestFile(t, backupPath); !bytes.Equal(got, old) {
				t.Errorf("backup content = %q, want %q", got, old)
			}
		})
	}
}

func TestApplyThroughDanglingSymlinkCreatesTarget(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	realPath := filepath.Join(root, "real", "rc")
	linkPath := filepath.Join(root, "rc-link")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	backupPath, err := Apply(Change{Path: linkPath, Old: nil, New: []byte("new\n")},
		filepath.Join(root, "backups"), time.Now())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if backupPath != "" {
		t.Errorf("backup path = %q, want empty for a new file", backupPath)
	}
	if got := readTestFile(t, realPath); string(got) != "new\n" {
		t.Errorf("real file content = %q, want %q", got, "new\n")
	}
	assertMode(t, realPath, 0o644)

	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced by a regular file")
	}
}

func TestApplyBackupNameCollision(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	backupDir := filepath.Join(root, "backups")
	now := time.Date(2026, 11, 25, 15, 4, 5, 0, time.UTC)

	writeTestFile(t, path, []byte("v1\n"), 0o644)
	first, err := Apply(Change{Path: path, Old: []byte("v1\n"), New: []byte("v2\n")}, backupDir, now)
	if err != nil {
		t.Fatalf("first Apply: %v", err)
	}

	second, err := Apply(Change{Path: path, Old: []byte("v2\n"), New: []byte("v3\n")}, backupDir, now)
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if first == second {
		t.Fatalf("both backups used the same path %q", first)
	}
	if got := readTestFile(t, first); string(got) != "v1\n" {
		t.Errorf("first backup = %q, want %q", got, "v1\n")
	}
	if got := readTestFile(t, second); string(got) != "v2\n" {
		t.Errorf("second backup = %q, want %q", got, "v2\n")
	}
}

func TestEnsureBackupDir(t *testing.T) {
	t.Parallel()

	t.Run("empty path", func(t *testing.T) {
		t.Parallel()
		if err := ensureBackupDir(""); err == nil {
			t.Fatal("ensureBackupDir(\"\") succeeded; want error")
		}
	})

	t.Run("missing directory is created", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "a", "b")
		if err := ensureBackupDir(dir); err != nil {
			t.Fatalf("ensureBackupDir: %v", err)
		}
		assertMode(t, dir, 0o700)
	})

	t.Run("existing owner-only directory is accepted", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "backups")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := ensureBackupDir(dir); err != nil {
			t.Fatalf("ensureBackupDir: %v", err)
		}
	})

	for _, mode := range []os.FileMode{0o750, 0o755, 0o704, 0o701} {
		t.Run(fmt.Sprintf("mode %04o", mode), func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "backups")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			//nolint:gosec // Test fixture: a loose mode is the input.
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			if err := ensureBackupDir(dir); err == nil {
				t.Fatalf("ensureBackupDir accepted a directory with mode %04o; want error", mode)
			}
			assertMode(t, dir, mode) // It must not be chmodded.
		})
	}

	t.Run("symlink is rejected", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		dir := filepath.Join(root, "link")
		if err := os.Symlink(realDir, dir); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if err := ensureBackupDir(dir); err == nil {
			t.Fatal("ensureBackupDir accepted a symlink; want error")
		}
	})

	t.Run("regular file is rejected", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "backups")
		if err := os.WriteFile(dir, []byte("not a directory\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := ensureBackupDir(dir); err == nil {
			t.Fatal("ensureBackupDir accepted a regular file; want error")
		}
	})
}

func TestApplyRejectsLooseBackupDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte("old\n"), 0o644)
	backupDir := filepath.Join(root, "backups")
	//nolint:gosec // Test fixture: a group/world-readable directory is the input.
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	//nolint:gosec // Test fixture: a group/world-readable directory is the input.
	if err := os.Chmod(backupDir, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	_, err := Apply(Change{Path: path, Old: []byte("old\n"), New: []byte("new\n")},
		backupDir, time.Now())
	if err == nil {
		t.Fatal("Apply used a group/world-accessible backup directory; want error")
	}
	if got := readTestFile(t, path); string(got) != "old\n" {
		t.Errorf("target was modified despite the refusal: %q", got)
	}
	// Apply must never chmod an existing directory.
	assertMode(t, backupDir, 0o755)
}

func TestApplyRejectsSymlinkBackupDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte("old\n"), 0o644)
	realDir := filepath.Join(root, "real-backups")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	backupDir := filepath.Join(root, "backups")
	if err := os.Symlink(realDir, backupDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	_, err := Apply(Change{Path: path, Old: []byte("old\n"), New: []byte("new\n")},
		backupDir, time.Now())
	if err == nil {
		t.Fatal("Apply used a symlinked backup directory; want error")
	}
	if got := readTestFile(t, path); string(got) != "old\n" {
		t.Errorf("target was modified despite the refusal: %q", got)
	}
	info, err := os.Lstat(backupDir)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("the backup symlink was replaced")
	}
}

func TestApplyRejectsFileBackupDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte("old\n"), 0o644)
	backupDir := filepath.Join(root, "backups")
	writeTestFile(t, backupDir, []byte("not a directory\n"), 0o600)

	_, err := Apply(Change{Path: path, Old: []byte("old\n"), New: []byte("new\n")},
		backupDir, time.Now())
	if err == nil {
		t.Fatal("Apply used a regular file as the backup directory; want error")
	}
	if got := readTestFile(t, path); string(got) != "old\n" {
		t.Errorf("target was modified despite the refusal: %q", got)
	}
}

func TestApplyExistingEmptyFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte{}, 0o644)

	backupPath, err := Apply(Change{Path: path, Old: []byte{}, New: []byte("new\n")},
		filepath.Join(root, "backups"), time.Now())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if backupPath == "" {
		t.Fatal("expected a backup for an existing empty file")
	}
	if got := readTestFile(t, backupPath); len(got) != 0 {
		t.Errorf("backup content = %q, want empty", got)
	}
	if got := readTestFile(t, path); string(got) != "new\n" {
		t.Errorf("content = %q, want %q", got, "new\n")
	}
	assertMode(t, path, 0o644)
}

func TestApplyNilOldRefusesExistingEmptyFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "rc")
	writeTestFile(t, path, []byte{}, 0o644)

	_, err := Apply(Change{Path: path, Old: nil, New: []byte("new\n")},
		filepath.Join(root, "backups"), time.Now())
	if err == nil {
		t.Fatal("Apply treated an existing empty file as absent; want error")
	}
	if got := readTestFile(t, path); len(got) != 0 {
		t.Errorf("file was modified despite the refusal: %q", got)
	}
}

func TestApplyCreatesMissingFileWithMode(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "settings.json")
	backupDir := filepath.Join(root, "backups")
	newContent := []byte("{}\n")

	backupPath, err := Apply(Change{Path: path, Old: nil, New: newContent, Mode: 0o600}, backupDir, time.Now())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if backupPath != "" {
		t.Errorf("backup path = %q, want empty for a new file", backupPath)
	}
	if got := readTestFile(t, path); !bytes.Equal(got, newContent) {
		t.Errorf("content = %q, want %q", got, newContent)
	}
	assertMode(t, path, 0o600)
}

func TestApplyDelete(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "settings.json")
	old := []byte("{\"hooks\":{}}\n")
	writeTestFile(t, path, old, 0o640)
	backupDir := filepath.Join(root, "backups")

	backupPath, err := Apply(Change{Path: path, Old: old, Delete: true}, backupDir, time.Now())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("file still exists after delete (err = %v)", statErr)
	}
	if backupPath == "" {
		t.Fatal("Apply returned an empty backup path for a deleted existing file")
	}
	if got := readTestFile(t, backupPath); !bytes.Equal(got, old) {
		t.Errorf("backup content = %q, want %q", got, old)
	}
	assertMode(t, backupPath, 0o600)
}

func TestApplyDeleteRefusesChangedFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "settings.json")
	writeTestFile(t, path, []byte("changed\n"), 0o640)
	backupDir := filepath.Join(root, "backups")

	_, err := Apply(Change{Path: path, Old: []byte("old\n"), Delete: true}, backupDir, time.Now())
	if err == nil {
		t.Fatal("Apply deleted a file that changed since the preview; want error")
	}
	if got := readTestFile(t, path); string(got) != "changed\n" {
		t.Errorf("file was removed despite the refusal: %q", got)
	}
	if _, statErr := os.Stat(backupDir); !os.IsNotExist(statErr) {
		t.Errorf("a backup was made despite the refusal (err = %v)", statErr)
	}
}

func TestApplyDeleteRequiresOldContent(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	if _, err := Apply(Change{Path: path, Delete: true}, t.TempDir(), time.Now()); err == nil {
		t.Fatal("Apply deleted a file with no old content; want error")
	}
}

func numberedContent(n int, prefix string) []byte {
	var b strings.Builder
	for i := 0; i < n; i++ {
		_, _ = fmt.Fprintf(&b, "%s%04d\n", prefix, i)
	}
	return []byte(b.String())
}

func TestDiffLargeFileChangeAtEnd(t *testing.T) {
	t.Parallel()

	const n = 5000
	old := numberedContent(n, "line")
	newContent := numberedContent(n-1, "line")
	newContent = append(newContent, []byte("changed\n")...)

	got := (Change{Path: "rc", Old: old, New: newContent}).Diff()
	want := "--- rc\n" +
		"+++ rc\n" +
		"@@ -4997,4 +4997,4 @@\n" +
		" line4996\n" +
		" line4997\n" +
		" line4998\n" +
		"-line4999\n" +
		"+changed\n"
	if got != want {
		t.Errorf("Diff() =\n%q\nwant\n%q", got, want)
	}
	if len(got) > 1000 {
		t.Errorf("diff of a one-line change in a %d-line file is %d bytes; expected a small hunk", n, len(got))
	}
}

func TestDiffLargeFileChangeAtStart(t *testing.T) {
	t.Parallel()

	const n = 5000
	old := numberedContent(n, "line")
	var b strings.Builder
	b.WriteString("changed\n")
	for i := 1; i < n; i++ {
		_, _ = fmt.Fprintf(&b, "line%04d\n", i)
	}
	newContent := []byte(b.String())

	got := (Change{Path: "rc", Old: old, New: newContent}).Diff()
	want := "--- rc\n" +
		"+++ rc\n" +
		"@@ -1,4 +1,4 @@\n" +
		"-line0000\n" +
		"+changed\n" +
		" line0001\n" +
		" line0002\n" +
		" line0003\n"
	if got != want {
		t.Errorf("Diff() =\n%q\nwant\n%q", got, want)
	}
}

func TestDiffLargeMiddleFallsBack(t *testing.T) {
	t.Parallel()

	const n = 2500 // More than maxDiffMiddle on both sides.
	old := numberedContent(n, "a")
	newContent := numberedContent(n, "b")

	got := (Change{Path: "rc", Old: old, New: newContent}).Diff()
	lines := strings.Split(got, "\n")
	if len(lines) < 4 {
		t.Fatalf("diff too short: %q", got)
	}
	if lines[2] != "@@ -1,2500 +1,2500 @@" {
		t.Errorf("hunk header = %q, want %q", lines[2], "@@ -1,2500 +1,2500 @@")
	}

	hunks, minus, plus := 0, 0, 0
	for _, line := range lines[2:] {
		switch {
		case strings.HasPrefix(line, "@@ "):
			hunks++
		case strings.HasPrefix(line, "-"):
			minus++
		case strings.HasPrefix(line, "+"):
			plus++
		}
	}
	if hunks != 1 {
		t.Errorf("hunks = %d, want 1", hunks)
	}
	if minus != n || plus != n {
		t.Errorf("removed/added lines = %d/%d, want %d/%d", minus, plus, n, n)
	}
}

func TestDiffNamesResolvedSymlink(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "dotfiles", "settings.json")
	if err := os.MkdirAll(filepath.Dir(realPath), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeTestFile(t, realPath, []byte("{}\n"), 0o600)

	linkPath := filepath.Join(dir, "settings.json")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	diff := (Change{
		Path: linkPath,
		Old:  []byte("{}\n"),
		New:  []byte("{\n  \"a\": 1\n}\n"),
	}).Diff()

	if !strings.Contains(diff, "--- "+realPath+"\n") {
		t.Errorf("diff old header does not name the resolved file:\n%s", diff)
	}
	if !strings.Contains(diff, "+++ "+realPath+"\n") {
		t.Errorf("diff new header does not name the resolved file:\n%s", diff)
	}
	if strings.Contains(diff, "--- "+linkPath+"\n") || strings.Contains(diff, "+++ "+linkPath+"\n") {
		t.Errorf("diff names the symlink instead of its target:\n%s", diff)
	}
}

func TestDiffSanitizesControlCharacters(t *testing.T) {
	const path = "/home/user/.claude/settings.json"
	change := Change{
		Path: path,
		Old:  []byte("{\n"),
		New:  []byte("{\n  \"x\": \"\x1b[31mred\x1b[0m\"\n}\n"),
	}

	diff := change.Diff()
	if strings.ContainsRune(diff, '\x1b') {
		t.Errorf("diff contains a raw escape character:\n%q", diff)
	}
	if !strings.Contains(diff, `\x1b[31mred\x1b[0m`) {
		t.Errorf("diff does not show the escaped sequence:\n%q", diff)
	}

	// A path can carry an escape sequence too, so the header is sanitised.
	evilPath := "/home/user/\x1b[2Jsettings.json"
	headerDiff := (Change{Path: evilPath, New: []byte("x\n")}).Diff()
	if strings.ContainsRune(headerDiff, '\x1b') {
		t.Errorf("diff header contains a raw escape character:\n%q", headerDiff)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("mode of %s = %04o, want %04o", path, got, want)
	}
}

func TestApplyKeepsNewestTenBackupsPerFile(t *testing.T) {
	root := t.TempDir()
	backupDir := filepath.Join(root, "backups")
	path := filepath.Join(root, "settings.json")
	other := filepath.Join(root, "other.json")
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	content := []byte("v0\n")
	writeTestFile(t, path, content, 0o600)
	var written []string
	for i := 1; i <= 12; i++ {
		next := []byte("v" + strconv.Itoa(i) + "\n")
		backup, err := Apply(Change{Path: path, Old: content, New: next}, backupDir, now.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatalf("Apply %d: %v", i, err)
		}
		written = append(written, backup)
		content = next
	}

	// The two oldest backups are gone; the newest ten remain.
	for i, backup := range written {
		_, statErr := os.Stat(backup)
		exists := statErr == nil
		if i < 2 && exists {
			t.Errorf("old backup %d (%s) still exists", i, backup)
		}
		if i >= 2 && !exists {
			t.Errorf("new backup %d (%s) was deleted: %v", i, backup, statErr)
		}
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatalf("read backups: %v", err)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "settings.json.") && strings.HasSuffix(entry.Name(), ".bak") {
			count++
		}
	}
	if count != 10 {
		t.Errorf("settings.json backups kept = %d, want 10", count)
	}

	// A backup for a different file is counted separately.
	otherContent := []byte("o0\n")
	writeTestFile(t, other, otherContent, 0o600)
	otherBackup, err := Apply(Change{Path: other, Old: otherContent, New: []byte("o1\n")}, backupDir, now)
	if err != nil {
		t.Fatalf("apply other: %v", err)
	}
	if _, err := os.Stat(otherBackup); err != nil {
		t.Errorf("other file backup missing: %v", err)
	}
	if _, err := os.Stat(written[2]); err != nil {
		t.Errorf("other file's backup pruned settings.json history: %v", err)
	}
}
