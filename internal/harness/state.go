package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// StateVersion is the version of the saved state file format.
const StateVersion = 1

// State is the contents of harnesses.json.
type State struct {
	Version   int                `json:"version"`
	Harnesses map[string]*Record `json:"harnesses"`
}

// Record is the saved state for one harness: one target per settings file.
type Record struct {
	Targets map[string]*Target `json:"targets"`
	// Reformat is a planning hint, not saved state: the preview should say the
	// file will be re-indented because the user's formatting changes outside
	// crucible's groups.
	Reformat bool `json:"-"`
}

// Target records one settings file that crucible changed.
type Target struct {
	// Path is the settings file.
	Path string `json:"path"`
	// ExistedBefore says whether the file was present before crucible's first
	// change. When false, BeforeSHA256 is empty and removing the target deletes
	// the file instead of restoring a backup.
	ExistedBefore bool `json:"existed_before"`
	// BeforeSHA256 is the SHA-256 of the file before crucible's change.
	BeforeSHA256 string `json:"before_sha256,omitempty"`
	// AfterSHA256 is the SHA-256 of the file after crucible's change.
	AfterSHA256 string `json:"after_sha256"`
	// BackupPath is the backup setup.Apply made of the file before the change.
	BackupPath string `json:"backup_path,omitempty"`
	// Entries lists exactly the hook entries crucible added.
	Entries []Entry `json:"entries"`
	// CreatedHooksObject says crucible created the top-level "hooks" object.
	CreatedHooksObject bool `json:"created_hooks_object"`
	// CreatedEventGroups lists the event arrays crucible created.
	CreatedEventGroups []string `json:"created_event_groups,omitempty"`
	// Answers records the choices the user made.
	Answers Answers `json:"answers"`
	// At is when the target was recorded.
	At time.Time `json:"at"`
}

// Entry is one hook entry crucible added to a settings file.
type Entry struct {
	Event   string `json:"event"`
	Matcher string `json:"matcher,omitempty"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// Answers records the user's choices for one harness.
type Answers struct {
	Hooks bool `json:"hooks"`
}

// LoadState reads harnesses.json. A missing file is an empty state.
func LoadState(env Env) (*State, error) {
	path := env.StatePath()
	data, err := os.ReadFile(path) // #nosec G304 -- path comes from the injected environment.
	if errors.Is(err, fs.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("harness: read state %s: %w", path, err)
	}

	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("harness: parse state %s: %w", path, err)
	}
	if st.Version != StateVersion {
		return nil, fmt.Errorf("harness: state %s has version %d, want %d", path, st.Version, StateVersion)
	}
	if st.Harnesses == nil {
		st.Harnesses = map[string]*Record{}
	}
	// A hand-edited null harness or target is treated as absent, not as a nil
	// pointer that would panic later.
	for name, rec := range st.Harnesses {
		if rec == nil {
			delete(st.Harnesses, name)
			continue
		}
		if rec.Targets == nil {
			rec.Targets = map[string]*Target{}
			continue
		}
		for targetPath, target := range rec.Targets {
			if target == nil {
				delete(rec.Targets, targetPath)
			}
		}
	}
	return &st, nil
}

func newState() *State {
	return &State{Version: StateVersion, Harnesses: map[string]*Record{}}
}

// SaveState writes harnesses.json atomically with mode 0600 inside a 0700
// folder, even when the process umask would otherwise loosen it.
func SaveState(env Env, st *State) error {
	st.Version = StateVersion
	if st.Harnesses == nil {
		st.Harnesses = map[string]*Record{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(st); err != nil {
		return fmt.Errorf("harness: encode state: %w", err)
	}
	return writeStateFile(env, buf.Bytes())
}

// Target returns the saved target for one settings path, if any.
func (s *State) Target(name, path string) *Target {
	rec := s.Harnesses[name]
	if rec == nil {
		return nil
	}
	return rec.Targets[path]
}

// PutRecord merges record's targets into the state, leaving other targets of
// the same harness untouched.
func (s *State) PutRecord(name string, record Record) {
	if s.Harnesses == nil {
		s.Harnesses = map[string]*Record{}
	}
	rec := s.Harnesses[name]
	if rec == nil {
		rec = &Record{Targets: map[string]*Target{}}
		s.Harnesses[name] = rec
	}
	if rec.Targets == nil {
		rec.Targets = map[string]*Target{}
	}
	for path, target := range record.Targets {
		if target == nil {
			continue
		}
		clone := *target
		rec.Targets[path] = &clone
	}
}

// DeleteTarget drops one target, and the harness record when it becomes empty.
func (s *State) DeleteTarget(name, path string) {
	rec := s.Harnesses[name]
	if rec == nil {
		return
	}
	delete(rec.Targets, path)
	if len(rec.Targets) == 0 {
		delete(s.Harnesses, name)
	}
}

// ensureStateDir creates crucible's configuration folder with mode 0700. The
// parent (often ~/.config) is left at the usual mode.
func ensureStateDir(env Env) error {
	dir := env.ConfigDir()
	parent := filepath.Dir(dir)
	if mkErr := os.MkdirAll(parent, 0o755); mkErr != nil { // #nosec G301 -- standard user config folder.
		return fmt.Errorf("harness: create %s: %w", parent, mkErr)
	}
	if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
		return fmt.Errorf("harness: create state directory %s: %w", dir, mkErr)
	}
	if chErr := os.Chmod(dir, 0o700); chErr != nil { // #nosec G302 -- 0700 is the required directory mode.
		return fmt.Errorf("harness: set mode on state directory %s: %w", dir, chErr)
	}
	return nil
}

// writeStateFile creates the configuration folder with mode 0700 and writes
// data through a temporary file and a rename.
func writeStateFile(env Env, data []byte) (err error) {
	if dirErr := ensureStateDir(env); dirErr != nil {
		return dirErr
	}
	path := env.StatePath()
	dir := filepath.Dir(path)

	tmp, err := os.CreateTemp(dir, ".harnesses.json.tmp-*")
	if err != nil {
		return fmt.Errorf("harness: create temporary state file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err = tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("harness: set mode on %s: %w", tmpPath, err)
	}
	if _, err = tmp.Write(data); err != nil {
		return fmt.Errorf("harness: write %s: %w", tmpPath, err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("harness: sync %s: %w", tmpPath, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("harness: close %s: %w", tmpPath, err)
	}
	if err = os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("harness: rename %s to %s: %w", tmpPath, path, err)
	}
	return nil
}
