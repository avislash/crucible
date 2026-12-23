package harness

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/setup"
)

func TestPlanAliasAddRemoveRoundTrip(t *testing.T) {
	home := t.TempDir()
	bashrc := filepath.Join(home, ".bashrc")
	original := []byte("# user rc\nexport PATH=/bin:$PATH\nalias ll='ls -l'\n")
	if err := os.WriteFile(bashrc, original, 0o644); err != nil { // #nosec G306 -- shell rc fixture mode.
		t.Fatal(err)
	}
	env := Env{Home: home, Shell: "/bin/bash"}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	changes, target, err := PlanAliasAdd(env, nil, []string{"claude"}, now)
	if err != nil {
		t.Fatalf("PlanAliasAdd: %v", err)
	}
	if len(changes) != 1 || changes[0].Path != bashrc {
		t.Fatalf("changes = %+v, want one change to %s", changes, bashrc)
	}
	if target == nil || target.Path != bashrc || !target.ExistedBefore || target.BeforeSHA256 == "" {
		t.Fatalf("target = %+v", target)
	}
	if got := changes[0].New; !bytes.Contains(got, []byte("# >>> crucible >>>\nalias claude='crucible run claude'\n# <<< crucible <<<\n")) {
		t.Fatalf("new content missing plain alias block:\n%s", got)
	}
	if bytes.Contains(changes[0].New, []byte("$-")) {
		t.Fatal("alias block must not have an interactive guard")
	}
	backup, err := setup.Apply(changes[0], env.BackupDir(), now)
	if err != nil {
		t.Fatalf("apply add: %v", err)
	}
	target.BackupPath = backup

	// Applying the same block again is a no-op.
	changes2, target2, err := PlanAliasAdd(env, target, []string{"claude"}, now)
	if err != nil {
		t.Fatalf("PlanAliasAdd second: %v", err)
	}
	if len(changes2) != 0 {
		t.Errorf("second PlanAliasAdd returned changes: %+v", changes2)
	}
	if target2.AfterSHA256 != target.AfterSHA256 || target2.BackupPath != target.BackupPath {
		t.Errorf("target2 = %+v, want baseline preserved", target2)
	}

	// Removing restores the original file byte for byte.
	removeChanges, err := PlanAliasRemove(env, target)
	if err != nil {
		t.Fatalf("PlanAliasRemove: %v", err)
	}
	if len(removeChanges) != 1 {
		t.Fatalf("remove changes = %+v, want one", removeChanges)
	}
	if _, err := setup.Apply(removeChanges[0], env.BackupDir(), time.Now()); err != nil {
		t.Fatalf("apply remove: %v", err)
	}
	got, err := os.ReadFile(bashrc) // #nosec G304 -- test fixture path.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("round trip changed the file:\n got %q\nwant %q", got, original)
	}
}

func TestPlanAliasUsesBashAliasesWhenSourced(t *testing.T) {
	home := t.TempDir()
	bashrc := filepath.Join(home, ".bashrc")
	original := []byte("if [ -f ~/.bash_aliases ]; then\n    . ~/.bash_aliases\nfi\n")
	if err := os.WriteFile(bashrc, original, 0o644); err != nil { // #nosec G306 -- shell rc fixture mode.
		t.Fatal(err)
	}
	env := Env{Home: home, Shell: "/bin/bash"}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	changes, target, err := PlanAliasAdd(env, nil, []string{"claude"}, now)
	if err != nil {
		t.Fatalf("PlanAliasAdd: %v", err)
	}
	aliases := filepath.Join(home, ".bash_aliases")
	if len(changes) != 1 || changes[0].Path != aliases {
		t.Fatalf("changes target = %+v, want %s", changes, aliases)
	}
	if target.ExistedBefore {
		t.Error("new .bash_aliases should not be marked as existing")
	}
	_, _ = setup.Apply(changes[0], env.BackupDir(), now)
	gotBashrc, readErr := os.ReadFile(bashrc) //nolint:gosec // test fixture path.
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(gotBashrc, original) {
		t.Errorf(".bashrc changed: %q", gotBashrc)
	}
	gotAliases, readErr := os.ReadFile(aliases) //nolint:gosec // test fixture path.
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Contains(gotAliases, []byte("alias claude='crucible run claude'")) {
		t.Errorf(".bash_aliases = %q, want alias block", gotAliases)
	}

	removeChanges, err := PlanAliasRemove(env, target)
	if err != nil {
		t.Fatalf("PlanAliasRemove: %v", err)
	}
	if len(removeChanges) != 1 || !removeChanges[0].Delete {
		t.Fatalf("remove changes = %+v, want delete of created .bash_aliases", removeChanges)
	}
	if _, err := setup.Apply(removeChanges[0], env.BackupDir(), time.Now()); err != nil {
		t.Fatalf("apply remove: %v", err)
	}
	if _, err := os.Stat(aliases); !os.IsNotExist(err) {
		t.Errorf(".bash_aliases still exists after remove: %v", err)
	}
}

func TestPlanAliasRemoveAfterUserEditKeepsOtherLines(t *testing.T) {
	home := t.TempDir()
	rc := filepath.Join(home, ".bashrc")
	env := Env{Home: home, Shell: "/bin/bash"}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	_, target, err := PlanAliasAdd(env, nil, []string{"claude"}, now)
	if err != nil {
		t.Fatal(err)
	}
	// Apply manually and then append a user line after the block.
	addChanges, _, err := PlanAliasAdd(env, nil, []string{"claude"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.Apply(addChanges[0], env.BackupDir(), now); err != nil {
		t.Fatal(err)
	}
	current, err := os.ReadFile(rc) //nolint:gosec // test fixture path.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rc, append(current, []byte("export LATER=1\n")...), 0o644); err != nil { //nolint:gosec // test fixture path and mode.
		t.Fatal(err)
	}
	changes, err := PlanAliasRemove(env, target)
	if err != nil {
		t.Fatalf("PlanAliasRemove: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("remove changes = %+v", changes)
	}
	if _, err := setup.Apply(changes[0], env.BackupDir(), now); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(rc) //nolint:gosec // test fixture path.
	if string(got) != "export LATER=1\n" {
		t.Errorf("after remove = %q, want user line preserved", got)
	}
}

func TestStateAliasMethods(t *testing.T) {
	st := &State{}
	if st.Alias("claude") != nil {
		t.Fatal("empty state returned an alias")
	}
	alias := &AliasTarget{Path: "/home/x/.bashrc", ExistedBefore: true, AfterSHA256: "after"}
	st.SetAlias("claude", alias)
	got := st.Alias("claude")
	if got == nil || got.Path != alias.Path {
		t.Fatalf("Alias = %+v", got)
	}
	got.Path = "/mutated"
	if st.Alias("claude").Path == "/mutated" {
		t.Error("State.Alias did not return a copy")
	}
	// Clearing the alias deletes the record when there are no targets.
	st.SetAlias("claude", nil)
	if _, ok := st.Harnesses["claude"]; ok {
		t.Error("clear alias left the harness record behind")
	}
}

func TestEnvShellDefault(t *testing.T) {
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("HOME", t.TempDir())
	if env := DefaultEnv(); env.Shell != "/bin/bash" {
		t.Errorf("DefaultEnv Shell = %q, want /bin/bash", env.Shell)
	}
}
