//go:build linux

package hook

import (
	"os"
	"testing"
)

func TestAncestorsStartsAtParent(t *testing.T) {
	ancestors := Ancestors()
	if len(ancestors) == 0 {
		t.Fatal("Ancestors returned no ancestors")
	}
	if ancestors[0].PID != os.Getppid() {
		t.Errorf("first ancestor PID = %d, want our parent %d", ancestors[0].PID, os.Getppid())
	}
	if ancestors[0].Command == "" {
		t.Error("first ancestor has no command name")
	}
	if len(ancestors) > maxAncestorLevels {
		t.Errorf("Ancestors returned %d levels, want at most %d", len(ancestors), maxAncestorLevels)
	}
	for i, ancestor := range ancestors {
		if ancestor.PID <= 1 {
			t.Errorf("ancestor %d has PID %d; the walk should stop at PID 1", i, ancestor.PID)
		}
	}
}

func TestProcStatReadsParentAndCommand(t *testing.T) {
	ppid, command, err := procStat(os.Getpid())
	if err != nil {
		t.Fatalf("procStat: %v", err)
	}
	if ppid != os.Getppid() {
		t.Errorf("ppid = %d, want %d", ppid, os.Getppid())
	}
	if command == "" {
		t.Error("command is empty")
	}
}

func TestProcStatRejectsMissingProcess(t *testing.T) {
	// PID 0 never has a /proc entry.
	if _, _, err := procStat(0); err == nil {
		t.Error("procStat(0) succeeded")
	}
}
