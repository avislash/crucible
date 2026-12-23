package harness

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/avislash/crucible/internal/setup"
)

// IsBash reports whether shell names a bash executable. Only bash aliases are
// set up for now.
func IsBash(shell string) bool {
	base := filepath.Base(strings.TrimSpace(shell))
	return base == "bash" || base == "bash.exe"
}

// CrucibleOnPath reports whether a `crucible` executable resolves through PATH.
// The installed alias runs `crucible run claude` as written, so the command
// must be findable when the user's shell starts.
func CrucibleOnPath() bool {
	_, err := exec.LookPath("crucible")
	return err == nil
}

// LocalBinOnPath reports whether ~/.local/bin is listed in PATH.
func LocalBinOnPath(env Env) bool {
	localBin := filepath.Clean(filepath.Join(env.Home, ".local", "bin"))
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == "~/.local/bin" || entry == "$HOME/.local/bin" {
			return true
		}
		if filepath.Clean(entry) == localBin {
			return true
		}
	}
	return false
}

// PathInstallCommand returns a suggested install command that puts the running
// binary on PATH through ~/.local/bin. It returns "" when ~/.local/bin is not
// itself on PATH, because the command would not fix anything. Crucible never
// runs the command or copies the binary itself.
func PathInstallCommand(env Env) string {
	if env.BinaryPath == "" || !LocalBinOnPath(env) {
		return ""
	}
	binary := env.BinaryPath
	if strings.ContainsAny(binary, " \t\n'\"\\$`") {
		binary = shellQuote(binary)
	}
	return "install -m 0755 " + binary + " ~/.local/bin/crucible"
}

// AliasPath returns the bash file crucible should edit for env: ~/.bash_aliases
// when ~/.bashrc sources it, otherwise ~/.bashrc.
func AliasPath(env Env) (string, error) {
	if err := env.Validate(); err != nil {
		return "", err
	}
	bashrc, _, err := readFile(filepath.Join(env.Home, ".bashrc"))
	if err != nil {
		return "", fmt.Errorf("harness: read ~/.bashrc: %w", err)
	}
	return setup.BashAliasTarget(env.Home, bashrc), nil
}

// PlanAliasAdd plans installing crucible's alias block for harnesses into the
// user's bash startup file. It changes only the marked block and leaves every
// other line alone. Returning no changes means the block is already current.
// The returned target records the file baseline so remove can restore it byte
// for byte.
func PlanAliasAdd(env Env, previous *AliasTarget, harnesses []string, _ time.Time) ([]setup.Change, *AliasTarget, error) {
	if err := env.Validate(); err != nil {
		return nil, nil, err
	}
	targetPath, err := AliasPath(env)
	if err != nil {
		return nil, nil, err
	}
	existing, existed, err := readFile(targetPath)
	if err != nil {
		return nil, nil, fmt.Errorf("harness: read %s: %w", targetPath, err)
	}
	block, err := setup.AliasBlock(harnesses)
	if err != nil {
		return nil, nil, err
	}
	newData, err := setup.ApplyBlock(existing, block)
	if err != nil {
		return nil, nil, fmt.Errorf("harness: %s: %w", targetPath, err)
	}

	// If the block moved to a different file (for example a new bashrc source
	// line appeared), take the old block out of the old file too.
	var changes []setup.Change
	if previous != nil && previous.Path != "" && previous.Path != targetPath {
		oldChanges, removeErr := PlanAliasRemove(env, previous)
		if removeErr != nil {
			return nil, nil, removeErr
		}
		changes = append(changes, oldChanges...)
	}

	if existed && bytes.Equal(existing, newData) {
		if previous != nil && previous.Path == targetPath {
			clone := *previous
			return changes, &clone, nil
		}
		target := &AliasTarget{
			Path:          targetPath,
			ExistedBefore: existed,
			BeforeSHA256:  hashBytes(existing),
			AfterSHA256:   hashBytes(existing),
		}
		return changes, target, nil
	}

	target := &AliasTarget{
		Path:          targetPath,
		ExistedBefore: existed,
		AfterSHA256:   hashBytes(newData),
	}
	if existed {
		target.BeforeSHA256 = hashBytes(existing)
	}
	// When the file has not changed since the previous install, its backup is
	// still the pre-crucible file and is the right baseline to keep.
	if previous != nil && previous.Path == targetPath && existed &&
		previous.AfterSHA256 == target.BeforeSHA256 {
		target.ExistedBefore = previous.ExistedBefore
		target.BeforeSHA256 = previous.BeforeSHA256
		target.BackupPath = previous.BackupPath
	}
	var old []byte
	if existed {
		old = existing
	}
	changes = append(changes, setup.Change{Path: targetPath, Old: old, New: newData, Mode: 0o644})
	return changes, target, nil
}

// PlanAliasRemove plans removing crucible's alias block from the recorded file.
// When the file is unchanged since the install and a matching backup exists,
// it restores the backup so the file returns byte for byte; otherwise it
// removes only the marked block. A file crucible created is deleted when it
// would be left empty.
func PlanAliasRemove(_ Env, previous *AliasTarget) ([]setup.Change, error) {
	if previous == nil || previous.Path == "" {
		return nil, nil
	}
	current, err := os.ReadFile(previous.Path) // #nosec G304 -- path comes from the saved record.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("harness: read %s: %w", previous.Path, err)
	}

	if hashBytes(current) == previous.AfterSHA256 {
		if !previous.ExistedBefore {
			return []setup.Change{{Path: previous.Path, Old: current, Delete: true}}, nil
		}
		if previous.BackupPath != "" {
			backup, readErr := os.ReadFile(previous.BackupPath) // #nosec G304 -- path comes from the saved record.
			if readErr == nil && hashBytes(backup) == previous.BeforeSHA256 && !setup.HasBlock(backup) {
				return []setup.Change{{Path: previous.Path, Old: current, New: backup}}, nil
			}
		}
	}

	out, err := setup.RemoveBlock(current)
	if err != nil {
		return nil, fmt.Errorf("harness: %s: %w", previous.Path, err)
	}
	if bytes.Equal(out, current) {
		return nil, nil
	}
	if !previous.ExistedBefore && len(out) == 0 {
		return []setup.Change{{Path: previous.Path, Old: current, Delete: true}}, nil
	}
	return []setup.Change{{Path: previous.Path, Old: current, New: out}}, nil
}
