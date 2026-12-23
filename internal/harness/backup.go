package harness

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// BackupRetention is how long an unreferenced backup is kept before it is
// pruned. Backups that a saved record points at are never pruned.
const BackupRetention = 30 * 24 * time.Hour

// PruneBackups removes backups in the backup folder that no saved record points
// at and that are older than BackupRetention. It returns how many files it
// removed. A missing backup folder is not an error.
func PruneBackups(env Env, st *State, now time.Time) (int, error) {
	dir := env.BackupDir()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("harness: read backup folder %s: %w", dir, err)
	}

	keep := referencedBackups(st)
	removed := 0
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".bak") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if keep[filepath.Clean(path)] {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return removed, fmt.Errorf("harness: inspect backup %s: %w", path, infoErr)
		}
		if now.Sub(info.ModTime()) < BackupRetention {
			continue
		}
		if removeErr := os.Remove(path); removeErr != nil {
			return removed, fmt.Errorf("harness: prune backup %s: %w", path, removeErr)
		}
		removed++
	}
	return removed, nil
}

// referencedBackups returns every backup path a record points at, normalized
// for comparison with directory entries.
func referencedBackups(st *State) map[string]bool {
	keep := make(map[string]bool)
	if st == nil {
		return keep
	}
	for _, rec := range st.Harnesses {
		if rec == nil {
			continue
		}
		for _, target := range rec.Targets {
			if target == nil {
				continue
			}
			if target.BackupPath != "" {
				keep[filepath.Clean(target.BackupPath)] = true
			}
			if target.Route != nil && target.Route.BackupPath != "" {
				keep[filepath.Clean(target.Route.BackupPath)] = true
			}
		}
		if rec.Alias != nil && rec.Alias.BackupPath != "" {
			keep[filepath.Clean(rec.Alias.BackupPath)] = true
		}
	}
	return keep
}
