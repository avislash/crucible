package setup

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// maxBackupsPerFile is the number of recent backups setup.Apply keeps for each
// target file. Older backups are removed after a successful apply.
const maxBackupsPerFile = 10

// Change is a proposed edit to one file. Old is the content the preview was
// based on and New is what Apply writes. A nil Old means the file did not
// exist when the preview was made; an existing empty file must be represented
// by a non-nil, empty Old ([]byte{}), not nil.
//
// Mode is the permission mode for a new file (Old == nil). Zero means 0644,
// which keeps the historical behaviour for callers that do not set it. The
// mode of an existing file is preserved and Mode is ignored.
//
// Delete removes Path instead of writing New. Old must be non-nil and match
// the file's current content; a backup is made as for a write, and New is
// ignored.
type Change struct {
	Path   string
	Old    []byte
	New    []byte
	Mode   os.FileMode
	Delete bool
}

// maxDiffMiddle is the largest changed region, in lines on either side, for
// which Diff builds a longest-common-subsequence table. A larger region is
// shown as one delete-all/insert-all hunk, so memory stays linear in the file
// size instead of quadratic.
const maxDiffMiddle = 2000

// Diff returns a readable unified-style diff of Old and New for showing to the
// user before anything is written. It returns an empty string when the bytes
// are identical. The old side is labelled /dev/null when Old is nil.
//
// Common leading and trailing lines are stripped before the line diff, which
// keeps an append or a block replacement cheap on large rc files. Hunk line
// numbers account for the stripped prefix.
func (c Change) Diff() string {
	if bytes.Equal(c.Old, c.New) {
		return ""
	}

	oldLines := splitLines(c.Old)
	newLines := splitLines(c.New)

	prefix := commonPrefix(oldLines, newLines)
	suffix := commonSuffix(oldLines[prefix:], newLines[prefix:])
	midOld := oldLines[prefix : len(oldLines)-suffix]
	midNew := newLines[prefix : len(newLines)-suffix]

	var midOps []diffOp
	if len(midOld) > maxDiffMiddle || len(midNew) > maxDiffMiddle {
		midOps = make([]diffOp, 0, len(midOld)+len(midNew))
		for _, line := range midOld {
			midOps = append(midOps, diffOp{kind: opDelete, line: line})
		}
		for _, line := range midNew {
			midOps = append(midOps, diffOp{kind: opInsert, line: line})
		}
	} else {
		midOps = diffOps(midOld, midNew)
	}

	ops := make([]diffOp, 0, len(oldLines)+len(newLines))
	for _, line := range oldLines[:prefix] {
		ops = append(ops, diffOp{kind: opEqual, line: line})
	}
	ops = append(ops, midOps...)
	for _, line := range oldLines[len(oldLines)-suffix:] {
		ops = append(ops, diffOp{kind: opEqual, line: line})
	}

	// Name the file Apply will actually write. A symlinked settings file (for
	// example one managed by a dotfile tool) resolves to its real target.
	headerPath := c.Path
	if resolved, err := resolveTarget(c.Path); err == nil {
		headerPath = resolved
	}
	headerPath = sanitizeTerminal(headerPath)

	var b strings.Builder
	if c.Old == nil {
		b.WriteString("--- /dev/null\n")
	} else {
		b.WriteString("--- " + headerPath + "\n")
	}
	b.WriteString("+++ " + headerPath + "\n")
	for _, hunk := range diffHunks(ops) {
		writeHunk(&b, ops, hunk)
	}
	return b.String()
}

// Apply writes c.New to c.Path, but only after checking that the file still
// holds c.Old, so a file edited since the preview is never overwritten.
//
// When c.Old is non-nil, Apply first copies c.Old into backupDir and returns
// the backup path. A missing backup directory is created with mode 0700; an
// existing one must be a real directory (not a symlink), owned by the current
// user, with no group or other permission bits, and is never modified. The
// backup file is 0600 and its name contains the target's base name and now.
// When c.Old is nil the file did not exist at preview time: it is created
// with mode c.Mode (0644 when c.Mode is zero) and the returned backup path is
// empty, because there is nothing to back up.
//
// When c.Delete is set, Apply removes the file after the same staleness check
// and after backing up c.Old; c.New is ignored.
//
// The write is atomic: a temporary file is created in the target's directory,
// fsynced and renamed over the target, keeping the original permission bits.
// If c.Path is a symlink (common with dotfile managers), the file it points to
// is written and the symlink itself is left in place.
func Apply(c Change, backupDir string, now time.Time) (backupPath string, err error) {
	if c.Path == "" {
		return "", errors.New("setup: change has an empty path")
	}

	current, readErr := os.ReadFile(c.Path)
	switch {
	case readErr == nil:
		if c.Old == nil {
			return "", fmt.Errorf("setup: %s exists but the preview expected a new file; refusing to overwrite", c.Path)
		}
		if !bytes.Equal(current, c.Old) {
			return "", fmt.Errorf("setup: %s changed since the preview; refusing to overwrite", c.Path)
		}
	case errors.Is(readErr, fs.ErrNotExist):
		if c.Old != nil {
			return "", fmt.Errorf("setup: %s no longer exists; refusing to write", c.Path)
		}
	default:
		return "", fmt.Errorf("setup: read %s: %w", c.Path, readErr)
	}

	target, err := resolveTarget(c.Path)
	if err != nil {
		return "", fmt.Errorf("setup: resolve %s: %w", c.Path, err)
	}

	if c.Delete {
		if c.Old == nil {
			return "", errors.New("setup: delete change has no old content")
		}
		backupPath, err = writeBackup(backupDir, c.Path, c.Old, now)
		if err != nil {
			return "", err
		}
		if removeErr := os.Remove(target); removeErr != nil {
			return backupPath, fmt.Errorf("setup: remove %s: %w", target, removeErr)
		}
		if pruneErr := pruneBackups(backupDir, filepath.Base(c.Path)); pruneErr != nil {
			return backupPath, pruneErr
		}
		return backupPath, nil
	}

	mode := os.FileMode(0o644)
	if c.Old != nil {
		info, statErr := os.Stat(target)
		if statErr != nil {
			return "", fmt.Errorf("setup: stat %s: %w", target, statErr)
		}
		mode = info.Mode().Perm()

		backupPath, err = writeBackup(backupDir, c.Path, c.Old, now)
		if err != nil {
			return "", err
		}
	} else if c.Mode != 0 {
		mode = c.Mode.Perm()
	}

	if err := writeAtomic(target, c.New, mode); err != nil {
		return backupPath, err
	}
	if backupPath != "" {
		if pruneErr := pruneBackups(backupDir, filepath.Base(c.Path)); pruneErr != nil {
			return backupPath, pruneErr
		}
	}
	return backupPath, nil
}

// pruneBackups keeps only the newest maxBackupsPerFile backups for base in dir,
// deleting older ones. Backup names are base.<UTC timestamp>[-N].bak; other
// files in the folder are left alone.
func pruneBackups(dir, base string) error {
	// .env backups belong to the hub setup (internal/hubsetup); leave them to
	// its own retention rules.
	if base == ".env" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("setup: read backup directory %s: %w", dir, err)
	}
	type backup struct {
		path    string
		stamp   time.Time
		attempt int
	}
	prefix := base + "."
	var backups []backup
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".bak") {
			continue
		}
		rest := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".bak")
		attempt := 0
		stampPart := rest
		if dash := strings.LastIndex(rest, "-"); dash >= 0 {
			parsedAttempt, convErr := strconv.Atoi(rest[dash+1:])
			if convErr != nil {
				continue
			}
			stampPart = rest[:dash]
			attempt = parsedAttempt
		}
		stamp, parseErr := time.Parse("20060102T150405.000000000Z", stampPart)
		if parseErr != nil {
			continue
		}
		backups = append(backups, backup{path: filepath.Join(dir, name), stamp: stamp, attempt: attempt})
	}
	sort.Slice(backups, func(i, j int) bool {
		if !backups[i].stamp.Equal(backups[j].stamp) {
			return backups[i].stamp.After(backups[j].stamp)
		}
		return backups[i].attempt > backups[j].attempt
	})
	for i := maxBackupsPerFile; i < len(backups); i++ {
		if removeErr := os.Remove(backups[i].path); removeErr != nil {
			return fmt.Errorf("setup: remove old backup %s: %w", backups[i].path, removeErr)
		}
	}
	return nil
}

// resolveTarget follows a symlink at path to the file it points to, so the
// write lands in the real file and the link stays untouched. A dangling link
// resolves to the missing file it names, which Apply then creates. A missing
// path resolves to itself.
func resolveTarget(path string) (string, error) {
	const maxDepth = 40
	for depth := 0; depth < maxDepth; depth++ {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}
		link, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(path), link)
		}
		path = filepath.Clean(link)
	}
	return "", errors.New("too many levels of symbolic links")
}

// ensureBackupDir checks or creates the directory backups go into. A missing
// directory is created with mode 0700. An existing directory is never
// modified: it must be a real directory (not a symlink), owned by the current
// user, and have no group or other permission bits. Backups can contain
// secrets from rc files, and silently tightening a caller's directory (the
// home folder, say) would be worse than refusing.
func ensureBackupDir(dir string) error {
	if dir == "" {
		return errors.New("setup: no backup directory given")
	}

	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return fmt.Errorf("setup: create backup directory %s: %w", dir, mkErr)
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("setup: inspect backup directory %s: %w", dir, err)
	}

	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("setup: backup directory %s is a symlink; refusing to use it", dir)
	case !info.IsDir():
		return fmt.Errorf("setup: backup path %s is not a directory", dir)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("setup: backup directory %s is accessible by group or others (%04o); refusing to use it", dir, perm)
	}
	return checkOwner(dir, info)
}

// writeBackup copies data into a new 0600 file in dir and returns its path.
func writeBackup(dir, target string, data []byte, now time.Time) (string, error) {
	if err := ensureBackupDir(dir); err != nil {
		return "", err
	}

	base := filepath.Base(target)
	stamp := now.UTC().Format("20060102T150405.000000000Z")
	for attempt := 0; attempt < 100; attempt++ {
		name := base + "." + stamp
		if attempt > 0 {
			name += "-" + strconv.Itoa(attempt)
		}
		name += ".bak"
		backupPath := filepath.Join(dir, name)

		//nolint:gosec // backupPath is built from the caller's backup directory and the target's base name.
		f, err := os.OpenFile(backupPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("setup: create backup %s: %w", backupPath, err)
		}
		if err := writeFile(f, backupPath, data, 0o600); err != nil {
			return "", err
		}
		return backupPath, nil
	}
	return "", fmt.Errorf("setup: no free backup name for %s in %s", base, dir)
}

// writeAtomic writes data to a temporary file next to target, fsyncs it and
// renames it over target. The temporary file is removed on any failure.
func writeAtomic(target string, data []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return fmt.Errorf("setup: create temporary file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err = writeFile(tmp, tmpPath, data, mode); err != nil {
		return err
	}
	if err = os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("setup: rename %s to %s: %w", tmpPath, target, err)
	}
	return nil
}

// writeFile sets f's mode, writes data, fsyncs and closes f. On any failure it
// closes f and removes path so no partial file is left behind.
func writeFile(f *os.File, path string, data []byte, mode os.FileMode) (err error) {
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()

	if err = f.Chmod(mode); err != nil {
		return fmt.Errorf("setup: set mode on %s: %w", path, err)
	}
	if _, err = f.Write(data); err != nil {
		return fmt.Errorf("setup: write %s: %w", path, err)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("setup: sync %s: %w", path, err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("setup: close %s: %w", path, err)
	}
	return nil
}

// diffLine is one line of a file. terminated records whether the line ended
// with a newline, so a file that only gained or lost its final newline still
// shows up as a change.
type diffLine struct {
	text       string
	terminated bool
}

func splitLines(b []byte) []diffLine {
	if len(b) == 0 {
		return nil
	}
	parts := strings.Split(string(b), "\n")
	terminated := true
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	} else {
		terminated = false
	}
	lines := make([]diffLine, len(parts))
	for i, part := range parts {
		lines[i] = diffLine{text: part, terminated: i < len(parts)-1 || terminated}
	}
	return lines
}

// commonPrefix returns the number of leading lines a and b share.
func commonPrefix(a, b []diffLine) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// commonSuffix returns the number of trailing lines a and b share.
func commonSuffix(a, b []diffLine) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[len(a)-1-i] == b[len(b)-1-i] {
		i++
	}
	return i
}

type opKind int

const (
	opEqual opKind = iota
	opDelete
	opInsert
)

type diffOp struct {
	kind opKind
	line diffLine
}

// diffOps returns an edit script from a to b using a longest-common-
// subsequence table. Rc files are small enough that the quadratic table is
// fine.
func diffOps(a, b []diffLine) []diffOp {
	n, m := len(a), len(b)
	// lcs[i][j] is the LCS length of a[i:] and b[j:].
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			switch {
			case a[i] == b[j]:
				lcs[i][j] = lcs[i+1][j+1] + 1
			case lcs[i+1][j] >= lcs[i][j+1]:
				lcs[i][j] = lcs[i+1][j]
			default:
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}

	ops := make([]diffOp, 0, n+m)
	for i, j := 0, 0; i < n || j < m; {
		switch {
		case i < n && j < m && a[i] == b[j]:
			ops = append(ops, diffOp{kind: opEqual, line: a[i]})
			i++
			j++
		case j == m || (i < n && lcs[i+1][j] >= lcs[i][j+1]):
			ops = append(ops, diffOp{kind: opDelete, line: a[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: opInsert, line: b[j]})
			j++
		}
	}
	return ops
}

const diffContext = 3

type diffHunk struct {
	lo, hi int
}

// diffHunks groups changed operations into hunks with up to diffContext
// unchanged lines on either side, merging hunks whose context overlaps.
func diffHunks(ops []diffOp) []diffHunk {
	var hunks []diffHunk
	for i, op := range ops {
		if op.kind == opEqual {
			continue
		}
		lo := max(i-diffContext, 0)
		hi := min(i+diffContext+1, len(ops))
		if n := len(hunks); n > 0 && lo <= hunks[n-1].hi {
			hunks[n-1].hi = max(hunks[n-1].hi, hi)
		} else {
			hunks = append(hunks, diffHunk{lo: lo, hi: hi})
		}
	}
	return hunks
}

func writeHunk(b *strings.Builder, ops []diffOp, hunk diffHunk) {
	oldStart, newStart := 1, 1
	for _, op := range ops[:hunk.lo] {
		switch op.kind {
		case opEqual:
			oldStart++
			newStart++
		case opDelete:
			oldStart++
		case opInsert:
			newStart++
		}
	}

	oldCount, newCount := 0, 0
	for _, op := range ops[hunk.lo:hunk.hi] {
		switch op.kind {
		case opEqual:
			oldCount++
			newCount++
		case opDelete:
			oldCount++
		case opInsert:
			newCount++
		}
	}

	b.WriteString("@@ -" + hunkRange(oldStart, oldCount) + " +" + hunkRange(newStart, newCount) + " @@\n")
	for _, op := range ops[hunk.lo:hunk.hi] {
		switch op.kind {
		case opEqual:
			b.WriteByte(' ')
		case opDelete:
			b.WriteByte('-')
		case opInsert:
			b.WriteByte('+')
		}
		b.WriteString(sanitizeTerminal(op.line.text))
		b.WriteByte('\n')
		if !op.line.terminated {
			b.WriteString("\\ No newline at end of file\n")
		}
	}
}

// sanitizeTerminal makes control characters visible, so a settings value
// containing terminal escape sequences cannot drive the user's terminal. Tabs
// and carriage returns stay as they are, so CRLF files still diff normally;
// every other C0/C1 control character is escaped.
func sanitizeTerminal(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t' || r == '\r':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r >= 0x80 && r <= 0x9f:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// hunkRange formats a unified-diff range. A zero count names the line before
// the hunk (so an insertion at the top is "-0,0"), and a count of one is
// written without the count, as diff(1) does.
func hunkRange(start, count int) string {
	switch count {
	case 0:
		return strconv.Itoa(start-1) + ",0"
	case 1:
		return strconv.Itoa(start)
	default:
		return strconv.Itoa(start) + "," + strconv.Itoa(count)
	}
}
