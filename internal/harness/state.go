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

// Record is the saved state for one harness: one target per settings file,
// plus the shell alias block when one was installed.
type Record struct {
	Targets map[string]*Target `json:"targets"`
	// Alias records the shell rc file and baseline for crucible's alias block.
	Alias *AliasTarget `json:"alias,omitempty"`
	// Reformat is a planning hint, not saved state: the preview should say the
	// file will be re-indented because the user's formatting changes outside
	// crucible's groups.
	Reformat bool `json:"-"`
}

// AliasTarget records one shell rc file crucible edited to install its alias
// block. It keeps the same before/after hashes and backup as a settings target
// so remove can restore the file byte for byte.
type AliasTarget struct {
	Path          string `json:"path"`
	ExistedBefore bool   `json:"existed_before"`
	BeforeSHA256  string `json:"before_sha256,omitempty"`
	AfterSHA256   string `json:"after_sha256"`
	BackupPath    string `json:"backup_path,omitempty"`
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
	// CreatedParentDir says crucible created the settings file's parent folder
	// (for example ~/.claude). Remove deletes it again when it is empty.
	CreatedParentDir bool `json:"created_parent_dir,omitempty"`
	// Route records the base-URL setting crucible added, if any.
	Route *Route `json:"route,omitempty"`
	// Answers records the choices the user made.
	Answers Answers `json:"answers"`
	// At is when the target was recorded.
	At time.Time `json:"at"`
}

// Route records the env settings crucible added: either the legacy single
// ANTHROPIC_BASE_URL setting (Key/Value) or the proxy route key set (Mode
// "proxy" and Keys). It keeps its own before/after hashes and backup so
// `crucible route claude off` can restore the file byte for byte when the
// setting was the only change.
type Route struct {
	// Mode is "proxy" for the HTTPS_PROXY/NODE_EXTRA_CA_CERTS/NO_PROXY route.
	// Empty with Key/Value means the legacy base-URL route.
	Mode  string            `json:"mode,omitempty"`
	Keys  map[string]string `json:"keys,omitempty"`
	Key   string            `json:"key,omitempty"`
	Value string            `json:"value,omitempty"`

	ExistedBefore bool   `json:"existed_before"`
	BeforeSHA256  string `json:"before_sha256,omitempty"`
	AfterSHA256   string `json:"after_sha256"`
	BackupPath    string `json:"backup_path,omitempty"`
	CreatedEnv    bool   `json:"created_env"`
}

// ProxyRouteMode is the Mode value for a proxy route record.
const ProxyRouteMode = "proxy"

// IsProxy reports whether the route is the proxy key set.
func (r *Route) IsProxy() bool {
	return r != nil && (r.Mode == ProxyRouteMode || len(r.Keys) > 0)
}

// Settings returns a copy of the env keys this route owns and the values it
// wrote. Legacy single-key records are returned as a one-key map.
func (r *Route) Settings() map[string]string {
	if r == nil {
		return nil
	}
	out := make(map[string]string, len(r.Keys)+1)
	for k, v := range r.Keys {
		out[k] = v
	}
	if r.Key != "" {
		out[r.Key] = r.Value
	}
	if len(out) == 0 && r.Value != "" {
		// A hand-edited/old record with only Value is the base URL route.
		out[BaseURLKey] = r.Value
	}
	return out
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
	// BaseURL, when set, is the legacy relay Anthropic base URL to write to
	// env.ANTHROPIC_BASE_URL. Empty means no base-URL routing.
	BaseURL string `json:"base_url,omitempty"`
	// RouteMode "proxy" selects the proxy route keys. ProxyURL and CAPath
	// are written with the absolute CA path.
	RouteMode string `json:"route_mode,omitempty"`
	ProxyURL  string `json:"proxy_url,omitempty"`
	CAPath    string `json:"ca_path,omitempty"`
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
	if record.Alias != nil {
		clone := *record.Alias
		rec.Alias = &clone
	}
}

// Alias returns a copy of the saved shell alias target for one harness, if any.
func (s *State) Alias(name string) *AliasTarget {
	rec := s.Harnesses[name]
	if rec == nil || rec.Alias == nil {
		return nil
	}
	clone := *rec.Alias
	return &clone
}

// SetAlias stores or clears the shell alias target for one harness. Clearing
// removes the harness record when it has no settings targets left either.
func (s *State) SetAlias(name string, alias *AliasTarget) {
	if s.Harnesses == nil {
		s.Harnesses = map[string]*Record{}
	}
	rec := s.Harnesses[name]
	if alias == nil {
		if rec == nil {
			return
		}
		rec.Alias = nil
		if len(rec.Targets) == 0 {
			delete(s.Harnesses, name)
		}
		return
	}
	if rec == nil {
		rec = &Record{Targets: map[string]*Target{}}
		s.Harnesses[name] = rec
	}
	clone := *alias
	rec.Alias = &clone
}

// DeleteTarget drops one target, and the harness record when it becomes empty.
func (s *State) DeleteTarget(name, path string) {
	rec := s.Harnesses[name]
	if rec == nil {
		return
	}
	delete(rec.Targets, path)
	if len(rec.Targets) == 0 && rec.Alias == nil {
		delete(s.Harnesses, name)
	}
}

// ensureStateDir creates crucible's configuration folder with mode 0700. The
// parent (often ~/.config) is left at the usual mode. An existing folder is
// the user's: its mode is never changed, so a folder the user made read-only
// makes the write fail instead of being silently reopened.
func ensureStateDir(env Env) error {
	dir := env.ConfigDir()
	parent := filepath.Dir(dir)
	if mkErr := os.MkdirAll(parent, 0o755); mkErr != nil { // #nosec G301 -- standard user config folder.
		return fmt.Errorf("harness: create %s: %w", parent, mkErr)
	}

	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		mkErr := os.Mkdir(dir, 0o700)
		if mkErr == nil {
			// Mkdir is subject to the process umask, so tighten a folder
			// crucible just created. An existing folder is left alone.
			if chErr := os.Chmod(dir, 0o700); chErr != nil { // #nosec G302 -- 0700 is the required directory mode.
				return fmt.Errorf("harness: set mode on state directory %s: %w", dir, chErr)
			}
			return nil
		}
		if !errors.Is(mkErr, fs.ErrExist) {
			return fmt.Errorf("harness: create state directory %s: %w", dir, mkErr)
		}
		// Another process created it between the stat and mkdir; fall through
		// to the existing-folder checks without changing its mode.
		info, err = os.Stat(dir)
	}
	if err != nil {
		return fmt.Errorf("harness: inspect state directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("harness: state path %s is not a directory", dir)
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
