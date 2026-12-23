package harness

import (
	"errors"
	"time"

	"github.com/avislash/crucible/internal/setup"
)

// ErrNotInstalled reports that none of crucible's recorded entries are present
// in the target file.
var ErrNotInstalled = errors.New("harness: crucible's entries are not present")

// Detection says whether a harness is installed and where its configuration
// lives.
type Detection struct {
	Installed bool
	Location  string
}

// AddOptions are the inputs to Adapter.PlanAdd.
type AddOptions struct {
	// SettingsPath is the target file. Empty means the adapter's default.
	SettingsPath string
	// Previous is the saved record for SettingsPath, if any.
	Previous *Target
	// Answers records the choices the user made.
	Answers Answers
	// RemoveBaseURL removes a previously recorded route (the legacy base URL
	// or the proxy key set) when no route answer is selected. It has no effect
	// when there is no recorded route.
	RemoveBaseURL bool
	// Now is the time recorded with the new target. Zero means time.Now.
	Now time.Time
}

// RemoveOptions are the inputs to Adapter.PlanRemove.
type RemoveOptions struct {
	// SettingsPath is the target file. Empty means the adapter's default.
	SettingsPath string
	// Note is optional. When the saved backup cannot be used, PlanRemove sets
	// it to a one-line explanation so the preview can say why removal falls
	// back to content.
	Note *string
}

// StateKind is the health of one recorded target.
type StateKind int

const (
	// StateSetUp means every recorded entry is present and current.
	StateSetUp StateKind = iota
	// StateNotSetUp means the harness is installed but has no recorded target.
	StateNotSetUp
	// StateMissing means a recorded entry was removed by hand, or the file is
	// gone.
	StateMissing
	// StateDamaged means the file no longer parses, or its hooks have the wrong
	// shape.
	StateDamaged
	// StateOutOfDate means the entries are present but were installed by a
	// different crucible binary.
	StateOutOfDate
)

// String returns the human-readable status name.
func (s StateKind) String() string {
	switch s {
	case StateSetUp:
		return "set up"
	case StateNotSetUp:
		return "not set up"
	case StateMissing:
		return "missing"
	case StateDamaged:
		return "damaged"
	case StateOutOfDate:
		return "out of date"
	default:
		return "unknown"
	}
}

// Status is the health of one recorded target.
type Status struct {
	State  StateKind
	Detail string
}

// TargetStatus pairs a target's path with its health.
type TargetStatus struct {
	Path   string
	Status Status
}

// Adapter is the per-harness integration used by `crucible harness`, by
// `crucible init client` (M3) and by Hermes (M7).
type Adapter interface {
	// Name is the harness name used on the command line.
	Name() string
	// Detect reports whether the harness is installed and where.
	Detect() Detection
	// DefaultSettingsPath is the file used when no --file is given.
	DefaultSettingsPath() string
	// PlanAdd returns the file changes needed to install the harness's
	// integration, and the record to save once they are applied. It returns no
	// changes when the integration is already current.
	PlanAdd(opts AddOptions) ([]setup.Change, Record, error)
	// PlanRemove returns the file changes needed to undo the record's target.
	// It returns ErrNotInstalled when none of the recorded entries are present.
	PlanRemove(record Record, opts RemoveOptions) ([]setup.Change, error)
	// Check reports the health of every target in record, sorted by path.
	Check(record Record) []TargetStatus
}

// Known returns the harness names crucible can set up, in a stable order.
func Known() []string {
	return []string{claudeName}
}

// Lookup returns the adapter for name, if there is one.
func Lookup(env Env, name string) (Adapter, bool) {
	switch name {
	case claudeName:
		return NewClaude(env), true
	default:
		return nil, false
	}
}

// All returns one adapter for every known harness.
func All(env Env) []Adapter {
	return []Adapter{NewClaude(env)}
}
