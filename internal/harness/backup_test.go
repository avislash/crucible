package harness

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeBackupFixture(t *testing.T, dir, name string, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("backup\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
	return path
}

func TestPruneBackups(t *testing.T) {
	env := testEnv(t)
	if err := os.MkdirAll(env.BackupDir(), 0o700); err != nil {
		t.Fatalf("mkdir backups: %v", err)
	}

	now := time.Now()
	old := now.Add(-2 * BackupRetention)

	referencedOld := writeBackupFixture(t, env.BackupDir(), "settings.json.referenced.bak", old)
	routeOld := writeBackupFixture(t, env.BackupDir(), "settings.json.route.bak", old)
	unreferencedOld := writeBackupFixture(t, env.BackupDir(), "settings.json.stale.bak", old)
	unreferencedNew := writeBackupFixture(t, env.BackupDir(), "settings.json.new.bak", now)
	notBackup := writeBackupFixture(t, env.BackupDir(), "notes.txt", old)

	st := newState()
	st.PutRecord("claude", Record{Targets: map[string]*Target{
		"/settings.json": {
			Path:       "/settings.json",
			BackupPath: referencedOld,
			Route:      &Route{BackupPath: routeOld},
		},
	}})

	removed, err := PruneBackups(env, st, now)
	if err != nil {
		t.Fatalf("PruneBackups: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	if _, statErr := os.Stat(unreferencedOld); !os.IsNotExist(statErr) {
		t.Errorf("the unreferenced old backup still exists (err = %v)", statErr)
	}
	for _, kept := range []string{referencedOld, routeOld, unreferencedNew, notBackup} {
		if _, statErr := os.Stat(kept); statErr != nil {
			t.Errorf("backup %s was pruned: %v", kept, statErr)
		}
	}
}

func TestPruneBackupsMissingDir(t *testing.T) {
	env := testEnv(t)
	removed, err := PruneBackups(env, newState(), time.Now())
	if err != nil {
		t.Fatalf("PruneBackups: %v", err)
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0", removed)
	}
}
