package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/avislash/crucible/internal/setup"
)

const (
	claudeName = "claude"

	// Claude Code's hook settings field names. These come from the Claude Code
	// hooks reference (code.claude.com/docs/en/hooks, read 2026-11-29) and are
	// confirmed against a real capture by the owner's end-of-M2 test.
	claudeHookType    = "command"
	claudeHookTimeout = 5

	// claudeHookSuffix makes the installed hook unable to affect the harness:
	// both stdout and stderr are discarded (stdout would otherwise be added to
	// Claude's context) and the command always succeeds. See internal/hook for
	// why a Go runtime fatal error must not reach Claude Code as exit 2.
	claudeHookSuffix = " hook >/dev/null 2>&1 || true"

	// claudeHookOldSuffix is the round-2 form, still recognized as crucible's so
	// add replaces it.
	claudeHookOldSuffix = " hook 2>/dev/null || true"

	// baseURLKey is the legacy Claude Code setting that points model calls at
	// the local relay.
	baseURLKey = BaseURLKey
)

// claudeEvent is one hook event crucible installs. Tool events need a matcher
// group; the others do not.
type claudeEvent struct {
	name    string
	matcher string
}

// claudeEvents is the set from architecture.md section 2, in the order new
// event arrays are appended.
var claudeEvents = []claudeEvent{
	{name: "SessionStart"},
	{name: "SessionEnd"},
	{name: "UserPromptSubmit"},
	{name: "PreToolUse", matcher: "*"},
	{name: "PostToolUse", matcher: "*"},
	{name: "PostToolUseFailure", matcher: "*"},
	{name: "SubagentStart"},
	{name: "SubagentStop"},
	{name: "Stop"},
}

// Claude is the Claude Code adapter.
type Claude struct {
	env Env
}

// NewClaude returns the Claude Code adapter for env.
func NewClaude(env Env) *Claude {
	return &Claude{env: env}
}

// Name returns the harness name.
func (*Claude) Name() string {
	return claudeName
}

// DefaultSettingsPath returns ~/.claude/settings.json.
func (a *Claude) DefaultSettingsPath() string {
	return filepath.Join(a.env.Home, ".claude", "settings.json")
}

// Detect reports whether ~/.claude is present.
func (a *Claude) Detect() Detection {
	dir := filepath.Join(a.env.Home, ".claude")
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return Detection{Installed: true, Location: dir}
	}
	return Detection{Installed: false, Location: dir}
}

// hooksPlan is the result of planning only the hooks part of an add.
type hooksPlan struct {
	change   *setup.Change
	after    []byte
	target   Target
	reformat bool
	existed  bool
	original []byte
}

// PlanAdd plans the hooks and, when Answers.BaseURL is set, the
// env.ANTHROPIC_BASE_URL setting for one settings file. It is idempotent,
// replaces older crucible entries, and leaves the user's own hooks and every
// unrelated key and value in place.
//
// The returned changes are ordered: the hooks change first (when needed), then
// the base-URL change (when needed). The target records both, so remove and
// route-off can restore the file byte for byte.
func (a *Claude) PlanAdd(opts AddOptions) ([]setup.Change, Record, error) {
	hooks, err := a.planHooks(opts)
	if err != nil {
		return nil, Record{}, err
	}
	if keys := opts.Answers.RouteKeys(); len(keys) > 0 {
		return a.planAddWithProxyRoute(opts, hooks, keys)
	}
	if opts.Answers.BaseURL != "" {
		return a.planAddWithRoute(opts, hooks)
	}
	if opts.RemoveBaseURL && opts.Previous != nil && opts.Previous.Route != nil {
		if opts.Previous.Route.IsProxy() {
			return a.planAddRemoveProxyRoute(opts, hooks)
		}
		return a.planAddRemoveRoute(opts, hooks)
	}
	var changes []setup.Change
	if hooks.change != nil {
		changes = append(changes, *hooks.change)
	}
	record := recordFor(a.settingsPath(opts.SettingsPath), hooks.target)
	record.Reformat = hooks.reformat
	return changes, record, nil
}

// planHooks plans the hook entries for one settings file.
func (a *Claude) planHooks(opts AddOptions) (hooksPlan, error) {
	path := a.settingsPath(opts.SettingsPath)
	command, err := a.hookCommand()
	if err != nil {
		return hooksPlan{}, err
	}
	if err := a.refuseTemporaryBinary(); err != nil {
		return hooksPlan{}, err
	}

	original, existed, err := readFile(path)
	if err != nil {
		return hooksPlan{}, fmt.Errorf("harness: read %s: %w", path, err)
	}

	// Remember whether crucible will create the settings file's parent folder,
	// so remove can delete that empty folder afterwards.
	createdParent := false
	if !existed {
		if _, statErr := os.Stat(filepath.Dir(path)); errors.Is(statErr, fs.ErrNotExist) {
			createdParent = true
		}
	}

	var doc *jsonValue
	if existed {
		doc, err = parseSettings(original)
		if err != nil {
			return hooksPlan{}, fmt.Errorf("harness: %s: %w", path, err)
		}
		if _, err := settingsHooks(doc); err != nil {
			return hooksPlan{}, fmt.Errorf("harness: %s: %w", path, err)
		}
	} else {
		doc = objectValue()
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	expected := expectedEntries(command)

	if current(doc, command, opts.Previous) {
		target := Target{
			Path:          path,
			ExistedBefore: existed,
			Entries:       currentEntries(doc, command),
			Answers:       opts.Answers,
			At:            now,
		}
		if existed {
			target.BeforeSHA256 = hashBytes(original)
			target.AfterSHA256 = hashBytes(original)
		}
		// An existing record keeps its backup and hashes so a later remove can
		// still restore the original bytes; the entries are refreshed to the
		// commands actually present in the file.
		if opts.Previous != nil {
			target = *opts.Previous
			target.Entries = currentEntries(doc, command)
		}
		return hooksPlan{after: original, target: target, existed: existed, original: original}, nil
	}

	// An empty or whitespace-only file is filled rather than reformatted, so it
	// gets no reformat note.
	reformatted := existed && len(bytes.TrimSpace(original)) > 0 &&
		formattingChangesOutsideCrucible(original, doc, opts.Previous)
	hooksExisted, createdEvents := createdStructure(doc)
	applyAdd(doc, command, opts.Previous)
	newData := encodeJSON(doc)

	target := Target{
		Path:               path,
		ExistedBefore:      existed,
		Entries:            expected,
		CreatedHooksObject: !hooksExisted,
		CreatedEventGroups: createdEvents,
		CreatedParentDir:   createdParent,
		Answers:            opts.Answers,
		At:                 now,
		AfterSHA256:        hashBytes(newData),
	}
	if existed {
		target.BeforeSHA256 = hashBytes(original)
	}

	// The record is per target, so a later add must remember the structures an
	// earlier add created. Without this, a content-based remove after a second
	// add cannot tell crucible's empty event arrays from the user's own.
	if opts.Previous != nil {
		target.CreatedHooksObject = target.CreatedHooksObject || opts.Previous.CreatedHooksObject
		target.CreatedEventGroups = unionStrings(target.CreatedEventGroups, opts.Previous.CreatedEventGroups)
		target.CreatedParentDir = target.CreatedParentDir || opts.Previous.CreatedParentDir
	}

	// When the file has not changed since the previous add, its backup is the
	// pre-crucible file and is still the right thing to restore. Keeping it
	// means replacing an old binary path does not lose the original bytes.
	if opts.Previous != nil && existed && opts.Previous.AfterSHA256 == target.BeforeSHA256 {
		target.ExistedBefore = opts.Previous.ExistedBefore
		target.BeforeSHA256 = opts.Previous.BeforeSHA256
		target.BackupPath = opts.Previous.BackupPath
	}

	var old []byte
	if existed {
		old = original
	}
	return hooksPlan{
		change:   &setup.Change{Path: path, Old: old, New: newData, Mode: 0o600},
		after:    newData,
		target:   target,
		reformat: reformatted,
		existed:  existed,
		original: original,
	}, nil
}

// planAddWithRoute adds the base-URL setting after the hooks plan.
func (a *Claude) planAddWithRoute(opts AddOptions, hooks hooksPlan) ([]setup.Change, Record, error) {
	path := a.settingsPath(opts.SettingsPath)

	var doc *jsonValue
	if hooks.after != nil {
		var err error
		doc, err = parseSettings(hooks.after)
		if err != nil {
			return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
		}
	} else {
		doc = objectValue()
	}

	value := opts.Answers.BaseURL
	current, keyExists, err := envValue(doc, baseURLKey)
	if err != nil {
		return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
	}

	target := hooks.target
	target.Answers = opts.Answers

	// Replace the value only when crucible recorded setting it. A different
	// value the user set by hand is theirs; refuse like PlanSetBaseURL does.
	// A previous record still owns the value even when the hooks also need to
	// be refreshed and the new target has not carried the route over yet.
	owned := target.Route != nil && target.Route.Value == current
	if !owned && opts.Previous != nil && opts.Previous.Route != nil &&
		opts.Previous.Route.Value == current {
		owned = true
	}
	if keyExists && current != value && !owned {
		return nil, Record{}, fmt.Errorf(
			"harness: ANTHROPIC_BASE_URL is already set by someone other than crucible; refusing to overwrite it")
	}

	var routeChange *setup.Change
	if !keyExists || current != value {
		createdEnv, err := setEnvValue(doc, baseURLKey, value)
		if err != nil {
			return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
		}
		final := encodeJSON(doc)
		routeChange = &setup.Change{Path: path, Old: hooks.after, New: final, Mode: 0o600}
		target.Route = &Route{
			Key:           baseURLKey,
			Value:         value,
			ExistedBefore: hooks.existed,
			BeforeSHA256:  hashBytes(hooks.after),
			AfterSHA256:   hashBytes(final),
			CreatedEnv:    createdEnv,
		}
		target.AfterSHA256 = hashBytes(final)
	} else if target.Route == nil || target.Route.Value != value {
		// The key is already the desired value but crucible has no record of
		// setting it (for example, the user set it by hand). Record the current
		// state so a later route-off can remove only this value.
		target.Route = &Route{
			Key:           baseURLKey,
			Value:         value,
			ExistedBefore: hooks.existed,
			BeforeSHA256:  hashBytes(hooks.after),
			AfterSHA256:   hashBytes(hooks.after),
		}
	}

	// If the file changed since the previous record, the old backup is not a
	// safe baseline for this target; start a new baseline at the current bytes.
	if opts.Previous != nil && opts.Previous.AfterSHA256 != hashBytes(hooks.original) &&
		hooks.change == nil {
		target.ExistedBefore = hooks.existed
		target.BeforeSHA256 = hashBytes(hooks.original)
		target.BackupPath = ""
	}

	var changes []setup.Change
	if hooks.change != nil {
		changes = append(changes, *hooks.change)
	}
	if routeChange != nil {
		changes = append(changes, *routeChange)
	}

	record := recordFor(path, target)
	record.Reformat = hooks.reformat
	return changes, record, nil
}

// planAddRemoveRoute removes a previously recorded base-URL setting while
// keeping (or adding) the hooks.
func (a *Claude) planAddRemoveRoute(opts AddOptions, hooks hooksPlan) ([]setup.Change, Record, error) {
	path := a.settingsPath(opts.SettingsPath)
	route := opts.Previous.Route

	var doc *jsonValue
	if hooks.after != nil {
		var err error
		doc, err = parseSettings(hooks.after)
		if err != nil {
			return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
		}
	} else {
		doc = objectValue()
	}

	current, keyExists, err := envValue(doc, baseURLKey)
	if err != nil {
		return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
	}

	// If the setting is absent or no longer ours, leave the file alone; the
	// hooks plan still applies, but the route record is no longer accurate.
	if !keyExists || current != route.Value {
		var changes []setup.Change
		if hooks.change != nil {
			changes = append(changes, *hooks.change)
		}
		target := hooks.target
		target.Route = nil
		target.AfterSHA256 = hashBytes(hooks.after)
		target.Answers = opts.Answers
		if opts.Previous.AfterSHA256 != hashBytes(hooks.original) && hooks.change == nil {
			target.ExistedBefore = hooks.existed
			target.BeforeSHA256 = hashBytes(hooks.original)
			target.BackupPath = ""
		}
		record := recordFor(path, target)
		record.Reformat = hooks.reformat
		return changes, record, nil
	}

	var final []byte
	restored := false
	if hooks.change == nil && hashBytes(hooks.after) == route.AfterSHA256 && route.BackupPath != "" {
		backup, readErr := os.ReadFile(route.BackupPath) // #nosec G304 -- path comes from the saved record.
		if readErr == nil && hashBytes(backup) == route.BeforeSHA256 && !containsBaseURL(backup) {
			final = backup
			restored = true
		}
	}
	if final == nil {
		removed, removeErr := removeBaseURLSetting(doc, route)
		if removeErr != nil {
			return nil, Record{}, fmt.Errorf("harness: %s: %w", path, removeErr)
		}
		if !removed {
			var changes []setup.Change
			if hooks.change != nil {
				changes = append(changes, *hooks.change)
			}
			record := recordFor(path, hooks.target)
			record.Reformat = hooks.reformat
			return changes, record, nil
		}
		final = encodeJSON(doc)
	}

	target := hooks.target
	target.Route = nil
	target.AfterSHA256 = hashBytes(final)
	target.Answers = opts.Answers

	if !restored {
		// The bytes this operation started from may still contain the relay
		// base URL, so they are not a safe byte-exact baseline for a later
		// remove. Leave no backup so remove falls back to content removal.
		target.ExistedBefore = hooks.existed
		target.BeforeSHA256 = ""
		target.BackupPath = ""
	} else if opts.Previous.AfterSHA256 != hashBytes(hooks.original) && hooks.change == nil {
		// If the file changed since the previous record, start a new baseline
		// at the bytes this operation started from.
		target.ExistedBefore = hooks.existed
		target.BeforeSHA256 = hashBytes(hooks.original)
		target.BackupPath = ""
	}

	changes := make([]setup.Change, 0, 2)
	if hooks.change != nil {
		changes = append(changes, *hooks.change)
	}
	changes = append(changes, setup.Change{Path: path, Old: hooks.after, New: final, Mode: 0o600})

	record := recordFor(path, target)
	record.Reformat = hooks.reformat
	return changes, record, nil
}

// PlanRemove plans removing crucible's entries for one target. When the file
// still has the recorded after-hash it is restored from the backup (or
// deleted, if crucible created it); otherwise only the recorded entries, and
// the structures crucible created that are now empty, are removed.
func (a *Claude) PlanRemove(record Record, opts RemoveOptions) ([]setup.Change, error) {
	path := a.settingsPath(opts.SettingsPath)
	target := record.Targets[path]
	if target == nil {
		return nil, ErrNotInstalled
	}

	currentData, err := os.ReadFile(path) // #nosec G304 -- path comes from the saved record.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotInstalled
	}
	if err != nil {
		return nil, fmt.Errorf("harness: read %s: %w", path, err)
	}

	if hashBytes(currentData) == target.AfterSHA256 {
		if !target.ExistedBefore {
			return []setup.Change{{Path: path, Old: currentData, Delete: true}}, nil
		}
		if target.BackupPath != "" {
			backup, readErr := os.ReadFile(target.BackupPath) // #nosec G304 -- path comes from the saved record.
			switch {
			case readErr != nil:
				setRemoveNote(opts, fmt.Sprintf(
					"Note: the saved backup %s is missing or unreadable; removing crucible's hooks by content instead.",
					target.BackupPath))
			case hashBytes(backup) != target.BeforeSHA256:
				setRemoveNote(opts, fmt.Sprintf(
					"Note: the saved backup %s does not match the recorded before-hash; removing crucible's hooks by content instead.",
					target.BackupPath))
			case containsCrucibleEntries(backup, target) || (target.Route != nil && containsRouteSettings(backup, target.Route)):
				setRemoveNote(opts, fmt.Sprintf(
					"Note: the saved backup %s still contains crucible hooks or the relay route settings; removing crucible's entries by content instead.",
					target.BackupPath))
			default:
				return []setup.Change{{Path: path, Old: currentData, New: backup}}, nil
			}
		}
		// A record saved without a backup (for example, add found the entries
		// already present) falls through to removing the entries themselves.
	}

	doc, err := parseSettings(currentData)
	if err != nil {
		return nil, fmt.Errorf("harness: %s: %w", path, err)
	}
	if _, err := settingsHooks(doc); err != nil {
		return nil, fmt.Errorf("harness: %s: %w", path, err)
	}

	removed := removeEntries(doc, target)
	var routeRemoved bool
	if target.Route != nil && target.Route.IsProxy() {
		routeRemoved, err = removeRouteSettings(doc, target.Route)
	} else {
		routeRemoved, err = removeBaseURLSetting(doc, target.Route)
	}
	if err != nil {
		return nil, fmt.Errorf("harness: %s: %w", path, err)
	}
	if !removed && !routeRemoved {
		return nil, ErrNotInstalled
	}
	return []setup.Change{{Path: path, Old: currentData, New: encodeJSON(doc)}}, nil
}

// RouteOptions are the inputs to PlanSetBaseURL and PlanSetRoute.
type RouteOptions struct {
	// SettingsPath is the target file. Empty means the adapter's default.
	SettingsPath string
	// Value is the legacy relay Anthropic base URL, for example
	// http://127.0.0.1:8803/anthropic.
	Value string
	// Enable adds the setting; false removes it.
	Enable bool
	// Mode "proxy" selects the proxy key set. Keys may supply it directly, or
	// ProxyURL and CAPath build the standard HTTPS_PROXY/NO_PROXY/
	// NODE_EXTRA_CA_CERTS set.
	Mode     string
	Keys     map[string]string
	ProxyURL string
	CAPath   string
}

// PlanSetBaseURL plans adding or removing env.ANTHROPIC_BASE_URL for one
// target. It changes only that key, refuses to overwrite a different value, and
// restores the file byte for byte when the setting was the only change since
// crucible last wrote it.
//
// The returned target is nil when the setting was removed from a file crucible
// had created for it and the file should be deleted.
func (a *Claude) PlanSetBaseURL(target *Target, opts RouteOptions) ([]setup.Change, *Target, error) {
	path := a.settingsPath(opts.SettingsPath)
	original, existed, err := readFile(path)
	if err != nil {
		return nil, target, fmt.Errorf("harness: read %s: %w", path, err)
	}

	createdParent := false
	if !existed {
		if _, statErr := os.Stat(filepath.Dir(path)); errors.Is(statErr, fs.ErrNotExist) {
			createdParent = true
		}
	}

	var doc *jsonValue
	if existed {
		doc, err = parseSettings(original)
		if err != nil {
			return nil, target, fmt.Errorf("harness: %s: %w", path, err)
		}
	} else {
		doc = objectValue()
	}

	current, keyExists, err := envValue(doc, baseURLKey)
	if err != nil {
		return nil, target, fmt.Errorf("harness: %s: %w", path, err)
	}

	if opts.Enable {
		if keyExists && current == opts.Value {
			return nil, target, nil
		}
		if keyExists && current != opts.Value {
			return nil, target, fmt.Errorf(
				"harness: ANTHROPIC_BASE_URL is already set by someone other than crucible; refusing to overwrite it")
		}

		createdEnv, err := setEnvValue(doc, baseURLKey, opts.Value)
		if err != nil {
			return nil, target, fmt.Errorf("harness: %s: %w", path, err)
		}
		newData := encodeJSON(doc)

		updated := routeTarget(target, path, existed, original)
		if createdParent {
			updated.CreatedParentDir = true
		}
		updated.Route = &Route{
			Key:           baseURLKey,
			Value:         opts.Value,
			ExistedBefore: existed,
			BeforeSHA256:  hashBytes(original),
			AfterSHA256:   hashBytes(newData),
			CreatedEnv:    createdEnv,
		}
		updated.AfterSHA256 = hashBytes(newData)

		var old []byte
		if existed {
			old = original
		}
		return []setup.Change{{Path: path, Old: old, New: newData, Mode: 0o600}}, updated, nil
	}

	if !keyExists {
		return nil, target, nil
	}
	expected := opts.Value
	if target != nil && target.Route != nil {
		expected = target.Route.Value
	}
	if current != expected {
		return nil, target, fmt.Errorf(
			"harness: ANTHROPIC_BASE_URL is not the value crucible set; leaving it unchanged")
	}

	// When nothing else changed since crucible set the key, restore the bytes
	// from before it did.
	if target != nil && target.Route != nil && hashBytes(original) == target.Route.AfterSHA256 {
		if !target.Route.ExistedBefore {
			return []setup.Change{{Path: path, Old: original, Delete: true}}, nil, nil
		}
		if target.Route.BackupPath != "" {
			backup, readErr := os.ReadFile(target.Route.BackupPath) // #nosec G304 -- path comes from the saved record.
			if readErr == nil && hashBytes(backup) == target.Route.BeforeSHA256 && !containsBaseURL(backup) {
				updated := *target
				updated.AfterSHA256 = hashBytes(backup)
				updated.Route = nil
				return []setup.Change{{Path: path, Old: original, New: backup}}, &updated, nil
			}
		}
	}

	route := targetRoute(target, opts.Value)
	removed, err := removeBaseURLSetting(doc, route)
	if err != nil {
		return nil, target, fmt.Errorf("harness: %s: %w", path, err)
	}
	if !removed {
		return nil, target, nil
	}
	newData := encodeJSON(doc)

	if target == nil {
		return []setup.Change{{Path: path, Old: original, New: newData}}, nil, nil
	}
	updated := routeTarget(target, path, existed, original)
	updated.AfterSHA256 = hashBytes(newData)
	updated.Route = nil
	// The bytes this operation started from may still contain the base URL,
	// so they are not a safe byte-exact baseline for a later remove.
	updated.ExistedBefore = existed
	updated.BeforeSHA256 = ""
	updated.BackupPath = ""
	return []setup.Change{{Path: path, Old: original, New: newData}}, updated, nil
}

// routeTarget returns a target with a baseline suitable for a route change. If
// the file changed since the target was recorded, the old backup is not a safe
// baseline, so the current bytes become the new baseline.
func routeTarget(target *Target, path string, existed bool, original []byte) *Target {
	hash := hashBytes(original)
	if target == nil {
		t := &Target{Path: path, ExistedBefore: existed}
		if existed {
			t.BeforeSHA256 = hash
		}
		return t
	}
	t := *target
	if t.AfterSHA256 != hash {
		t.ExistedBefore = existed
		t.BeforeSHA256 = hash
		t.BackupPath = ""
	}
	return &t
}

// targetRoute returns the route record to use when removing a base URL, even
// when the target has none (for example, the user set the same value by hand).
func targetRoute(target *Target, value string) *Route {
	if target != nil && target.Route != nil {
		return target.Route
	}
	return &Route{Key: baseURLKey, Value: value}
}

// envValue returns the string value of key inside the settings "env" object.
func envValue(doc *jsonValue, key string) (string, bool, error) {
	env, ok, err := settingsEnv(doc)
	if err != nil || !ok {
		return "", false, err
	}
	value, exists := env.member(key)
	if !exists {
		return "", false, nil
	}
	if value.kind != jsonString {
		return "", false, fmt.Errorf("env.%s is %s, want a string", key, kindName(value))
	}
	return value.str, true, nil
}

// setEnvValue sets a string key inside "env", creating the object when needed.
// It reports whether crucible created the env object.
func setEnvValue(doc *jsonValue, key, value string) (createdEnv bool, err error) {
	env, ok, err := settingsEnv(doc)
	if err != nil {
		return false, err
	}
	if !ok {
		env = objectValue()
		doc.setMember("env", env)
		createdEnv = true
	}
	env.setMember(key, stringValue(value))
	return createdEnv, nil
}

// removeBaseURLSetting removes env.ANTHROPIC_BASE_URL when it still holds the
// recorded value. It also removes an env object crucible created once it is
// empty. It reports whether a key was removed.
func removeBaseURLSetting(doc *jsonValue, route *Route) (bool, error) {
	if route == nil {
		return false, nil
	}
	env, ok, err := settingsEnv(doc)
	if err != nil || !ok {
		return false, err
	}
	value, exists := env.member(baseURLKey)
	if !exists {
		return false, nil
	}
	if value.kind != jsonString || value.str != route.Value {
		return false, nil
	}
	env.deleteMember(baseURLKey)
	if len(env.obj) == 0 && route.CreatedEnv {
		doc.deleteMember("env")
	}
	return true, nil
}

// settingsEnv returns the settings "env" object, validating its shape.
func settingsEnv(doc *jsonValue) (*jsonValue, bool, error) {
	if doc.kind != jsonObject {
		return nil, false, errors.New("the settings file is not a JSON object")
	}
	env, ok := doc.member("env")
	if !ok {
		return nil, false, nil
	}
	if env.kind != jsonObject {
		return nil, false, fmt.Errorf("\"env\" is %s, want an object", kindName(env))
	}
	return env, true, nil
}

// setRemoveNote stores a one-line fallback explanation for the preview.
func setRemoveNote(opts RemoveOptions, note string) {
	if opts.Note != nil {
		*opts.Note = note
	}
}

// containsCrucibleEntries reports whether data contains a hook that belongs to
// crucible by the round-2 ownership rule. An unparsable backup is treated as
// dirty, so it is never restored.
func containsCrucibleEntries(data []byte, target *Target) bool {
	doc, err := parseSettings(data)
	if err != nil {
		return true
	}
	if _, err := settingsHooks(doc); err != nil {
		return true
	}
	hooks, ok := doc.member("hooks")
	if !ok {
		return false
	}
	for _, m := range hooks.obj {
		arr := m.val
		for _, group := range arr.arr {
			groupHooks, ok := group.member("hooks")
			if !ok {
				continue
			}
			for _, hook := range groupHooks.arr {
				cmd, ok := hookCommandOf(hook)
				if !ok {
					continue
				}
				if isCrucibleCommand(cmd) || recordedEntry(target, m.key, cmd) {
					return true
				}
			}
		}
	}
	return false
}

// containsBaseURL reports whether data still has an ANTHROPIC_BASE_URL
// setting. A backup with one cannot be restored by remove or route-off,
// because doing so would turn routing back on (or restore a stale relay
// address).
func containsBaseURL(data []byte) bool {
	doc, err := parseSettings(data)
	if err != nil {
		return true
	}
	_, exists, err := envValue(doc, baseURLKey)
	if err != nil {
		return true
	}
	return exists
}

// Check reports the health of every target in record, sorted by path.
func (a *Claude) Check(record Record) []TargetStatus {
	paths := make([]string, 0, len(record.Targets))
	for path := range record.Targets {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	statuses := make([]TargetStatus, 0, len(paths))
	for _, path := range paths {
		statuses = append(statuses, TargetStatus{
			Path:   path,
			Status: a.checkTarget(*record.Targets[path]),
		})
	}
	return statuses
}

// checkTarget reports the health of one recorded target.
func (a *Claude) checkTarget(target Target) Status {
	data, err := os.ReadFile(target.Path) // #nosec G304 -- path comes from the saved record.
	if errors.Is(err, fs.ErrNotExist) {
		return Status{State: StateMissing, Detail: "the file does not exist"}
	}
	if err != nil {
		return Status{State: StateDamaged, Detail: err.Error()}
	}

	doc, err := parseSettings(data)
	if err != nil {
		return Status{State: StateDamaged, Detail: err.Error()}
	}
	if _, err := settingsHooks(doc); err != nil {
		return Status{State: StateDamaged, Detail: err.Error()}
	}
	if target.Route != nil {
		keys := target.Route.Settings()
		for key, want := range keys {
			value, exists, envErr := envValue(doc, key)
			if envErr != nil {
				return Status{State: StateDamaged, Detail: envErr.Error()}
			}
			if !exists || value != want {
				return Status{State: StateMissing, Detail: "the relay route settings are missing"}
			}
		}
	}
	if len(target.Entries) == 0 && target.Route == nil {
		return Status{State: StateMissing, Detail: "no entries are recorded"}
	}

	for _, entry := range target.Entries {
		if !hasEntry(doc, entry) {
			return Status{State: StateMissing, Detail: entry.Event + " is missing"}
		}
	}

	expected, err := a.hookCommand()
	if err != nil {
		return Status{State: StateDamaged, Detail: err.Error()}
	}
	for _, entry := range target.Entries {
		if !strings.HasSuffix(entry.Command, claudeHookSuffix) || !sameBinary(entry.Command, expected) {
			return Status{State: StateOutOfDate, Detail: "installed by a different crucible binary or an older hook form"}
		}
	}
	return Status{State: StateSetUp}
}

// settingsPath resolves the target, defaulting to the adapter's default.
func (a *Claude) settingsPath(path string) string {
	if path != "" {
		return path
	}
	return a.DefaultSettingsPath()
}

// hookCommand returns the shell-quoted binary path followed by the fail-open
// suffix.
func (a *Claude) hookCommand() (string, error) {
	if a.env.BinaryPath == "" {
		return "", errors.New("harness: the crucible binary path is not known")
	}
	if !filepath.IsAbs(a.env.BinaryPath) {
		return "", fmt.Errorf("harness: the crucible binary path %q is not absolute", a.env.BinaryPath)
	}
	return shellQuote(a.env.BinaryPath) + claudeHookSuffix, nil
}

// refuseTemporaryBinary rejects a running binary under os.TempDir() or a
// go-build path. Such a path disappears after `go run` or a test run, and an
// installed hook would then fail forever. Tests may opt out through Env.
func (a *Claude) refuseTemporaryBinary() error {
	if a.env.AllowTemporaryBinary {
		return nil
	}
	if isTemporaryBinaryPathForHome(a.env.BinaryPath, a.env.Home) {
		return fmt.Errorf(
			"harness: the running binary %s is a temporary build; install crucible first (for example with \"go install\" or a release) and run it from there",
			a.env.BinaryPath)
	}
	return nil
}

// temporaryDirs are the usual temporary folders, in addition to os.TempDir().
// TMPDIR can point elsewhere, so /tmp, /dev/shm and the macOS folder roots are
// checked explicitly. Entries are checked as given and after EvalSymlinks.
var temporaryDirs = []string{
	"/tmp",
	"/var/tmp",
	"/dev/shm",
	"/private/tmp",
	"/private/var/folders",
	"/var/folders",
}

// isTemporaryBinaryPath reports whether path is under a temporary folder (as
// given or after resolving symlinks) or contains a go-build path element. It
// uses the current user's home folder to recognise a TMPDIR that points there.
func isTemporaryBinaryPath(path string) bool {
	home, _ := os.UserHomeDir()
	return isTemporaryBinaryPathForHome(path, home)
}

// isTemporaryBinaryPathForHome is isTemporaryBinaryPath with an explicit home
// folder, so callers that inject an Env do not depend on the real home.
func isTemporaryBinaryPathForHome(path, home string) bool {
	dirs := temporaryDirsForHome(home)
	// A TMPDIR of "/" or of the home folder is anomalous. When it is set that
	// way, do not let a temp folder that contains home (for example /tmp for a
	// home that happens to live under it) make the home's own binaries
	// temporary. A temp folder inside home still applies.
	tmp := filepath.Clean(os.TempDir())
	exemptHome := tmp == string(filepath.Separator) || (home != "" && tmp == filepath.Clean(home))
	dirsForPath := dirs
	if exemptHome {
		dirsForPath = dirsOutsideHome(path, home, dirs)
	}
	if underAnyDir(path, dirsForPath) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		resolvedDirs := dirs
		if exemptHome {
			resolvedDirs = dirsOutsideHome(resolved, home, dirs)
		}
		if underAnyDir(resolved, resolvedDirs) {
			return true
		}
	}
	if hasGoBuildElement(path) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && hasGoBuildElement(resolved) {
		return true
	}
	return false
}

// dirsOutsideHome drops temporary folders that contain the home folder when
// path is itself under home. Temp folders inside home stay.
func dirsOutsideHome(path, home string, dirs []string) []string {
	if home == "" || !isUnderDir(path, home) {
		return dirs
	}
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if !isUnderDir(home, dir) {
			out = append(out, dir)
		}
	}
	return out
}

// temporaryDirsForHome returns the folders whose contents are temporary. A
// TMPDIR of "/" or of the home folder is ignored: treating either as a
// temporary folder would refuse every binary on the machine or every binary
// under the user's home. A relative TMPDIR is ignored too.
func temporaryDirsForHome(home string) []string {
	var dirs []string
	if tmp := filepath.Clean(os.TempDir()); filepath.IsAbs(tmp) &&
		tmp != string(filepath.Separator) && (home == "" || tmp != filepath.Clean(home)) {
		dirs = append(dirs, tmp)
	}
	dirs = append(dirs, temporaryDirs...)
	if uid := currentUID(); uid >= 0 {
		dirs = append(dirs, filepath.Join("/run/user", strconv.Itoa(uid)))
	}
	return dirs
}

// underAnyDir reports whether path is under any dir, as given or resolved.
func underAnyDir(path string, dirs []string) bool {
	for _, dir := range dirs {
		if isUnderDir(path, dir) {
			return true
		}
		if resolved, err := filepath.EvalSymlinks(dir); err == nil && isUnderDir(path, resolved) {
			return true
		}
	}
	return false
}

// hasGoBuildElement reports whether a path element is Go's build-cache folder:
// "go-build" followed only by digits, as in go-build1234567. A folder such as
// go-builder or a literal go-build is an ordinary name and is not refused.
func hasGoBuildElement(path string) bool {
	const prefix = "go-build"
	for _, element := range strings.Split(filepath.ToSlash(path), "/") {
		if !strings.HasPrefix(element, prefix) {
			continue
		}
		digits := element[len(prefix):]
		if digits == "" {
			continue
		}
		allDigits := true
		for _, r := range digits {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}
	return false
}

// isUnderDir reports whether path is inside dir.
func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// sameBinary reports whether two installed hook commands name the same file.
// A symlink to the same binary is healthy; a missing path is not.
func sameBinary(installedCommand, runningCommand string) bool {
	installedPath, ok := crucibleHookPath(installedCommand)
	if !ok {
		return false
	}
	runningPath, ok := crucibleHookPath(runningCommand)
	if !ok {
		return false
	}
	if installedPath == runningPath {
		return true
	}
	installedInfo, errInstalled := os.Stat(installedPath)
	runningInfo, errRunning := os.Stat(runningPath)
	return errInstalled == nil && errRunning == nil && os.SameFile(installedInfo, runningInfo)
}

// readFile reads path, reporting whether it existed. A missing file yields a
// nil slice and existed false; an existing empty file yields a non-nil empty
// slice, as setup.Change requires.
func readFile(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path comes from the caller's injected settings path.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// settingsHooks returns the top-level hooks object, validating the shape.
func settingsHooks(doc *jsonValue) (*jsonValue, error) {
	if doc.kind != jsonObject {
		return nil, errors.New("the settings file is not a JSON object")
	}
	hooks, ok := doc.member("hooks")
	if !ok {
		return nil, nil
	}
	if hooks.kind != jsonObject {
		return nil, fmt.Errorf("\"hooks\" is %s, want an object", kindName(hooks))
	}
	for _, m := range hooks.obj {
		if m.val.kind != jsonArray {
			return nil, fmt.Errorf("hooks.%s is %s, want an array", m.key, kindName(m.val))
		}
		for i, group := range m.val.arr {
			if group.kind != jsonObject {
				return nil, fmt.Errorf("hooks.%s[%d] is %s, want an object", m.key, i, kindName(group))
			}
			groupHooks, ok := group.member("hooks")
			if !ok {
				continue
			}
			if groupHooks.kind != jsonArray {
				return nil, fmt.Errorf("hooks.%s[%d].hooks is %s, want an array", m.key, i, kindName(groupHooks))
			}
			for j, hook := range groupHooks.arr {
				if hook.kind != jsonObject {
					return nil, fmt.Errorf("hooks.%s[%d].hooks[%d] is %s, want an object", m.key, i, j, kindName(hook))
				}
			}
		}
	}
	return hooks, nil
}

// current reports whether every event has a current crucible hook and no
// stale crucible hook is present.
func current(doc *jsonValue, command string, previous *Target) bool {
	hooks, ok := doc.member("hooks")
	if !ok {
		return false
	}
	for _, ev := range claudeEvents {
		arr, ok := hooks.member(ev.name)
		if !ok {
			return false
		}
		found := false
		for _, group := range arr.arr {
			groupHooks, ok := group.member("hooks")
			if !ok {
				continue
			}
			for _, hook := range groupHooks.arr {
				cmd, ok := hookCommandOf(hook)
				if !ok {
					continue
				}
				if hookIsCurrent(hook, group, cmd, command, ev.matcher) {
					found = true
					continue
				}
				if isCrucibleCommand(cmd) || previousHasEntry(previous, ev.name, cmd) {
					return false
				}
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// currentEntries returns the commands actually present in the file that
// satisfy the current hook requirement, one per event. Recording the actual
// command keeps a saved record matching the file when the running path is a
// symlink to the installed path.
func currentEntries(doc *jsonValue, command string) []Entry {
	hooks, ok := doc.member("hooks")
	if !ok {
		return nil
	}
	entries := make([]Entry, 0, len(claudeEvents))
	for _, ev := range claudeEvents {
		arr, ok := hooks.member(ev.name)
		if !ok {
			continue
		}
		found := false
		for _, group := range arr.arr {
			groupHooks, ok := group.member("hooks")
			if !ok {
				continue
			}
			for _, hook := range groupHooks.arr {
				cmd, ok := hookCommandOf(hook)
				if !ok || !hookIsCurrent(hook, group, cmd, command, ev.matcher) {
					continue
				}
				entries = append(entries, Entry{
					Event:   ev.name,
					Matcher: ev.matcher,
					Command: cmd,
					Timeout: claudeHookTimeout,
				})
				found = true
				break
			}
			if found {
				break
			}
		}
	}
	return entries
}

// createdStructure reports whether the hooks object existed and which event
// arrays crucible will create.
func createdStructure(doc *jsonValue) (hooksExisted bool, createdEvents []string) {
	hooks, ok := doc.member("hooks")
	if !ok {
		for _, ev := range claudeEvents {
			createdEvents = append(createdEvents, ev.name)
		}
		return false, createdEvents
	}
	for _, ev := range claudeEvents {
		if _, ok := hooks.member(ev.name); !ok {
			createdEvents = append(createdEvents, ev.name)
		}
	}
	return true, createdEvents
}

// applyAdd removes stale crucible hooks and appends a current group to every
// event that does not have one. Existing user groups stay first.
func applyAdd(doc *jsonValue, command string, previous *Target) {
	hooks, ok := doc.member("hooks")
	if !ok {
		hooks = objectValue()
		doc.setMember("hooks", hooks)
	}
	for _, ev := range claudeEvents {
		arr, ok := hooks.member(ev.name)
		if !ok {
			arr = arrayValue()
			hooks.setMember(ev.name, arr)
		}
		arr.arr = removeStaleHooks(arr.arr, ev.name, command, previous)
		if !hasCurrentGroup(arr, ev.matcher, command) {
			arr.arr = append(arr.arr, hookGroup(ev.matcher, command))
		}
	}
}

// removeStaleHooks drops crucible hooks that are not current, and removes
// groups that become empty.
func removeStaleHooks(groups []*jsonValue, event, command string, previous *Target) []*jsonValue {
	out := groups[:0]
	for _, group := range groups {
		groupHooks, ok := group.member("hooks")
		if !ok {
			out = append(out, group)
			continue
		}
		kept := groupHooks.arr[:0]
		removedFromGroup := 0
		for _, hook := range groupHooks.arr {
			cmd, ok := hookCommandOf(hook)
			if !ok || hookIsCurrent(hook, group, cmd, command, matcherFor(event)) {
				kept = append(kept, hook)
				continue
			}
			if isCrucibleCommand(cmd) || previousHasEntry(previous, event, cmd) {
				removedFromGroup++
				continue
			}
			kept = append(kept, hook)
		}
		groupHooks.arr = kept
		// Remove only a group crucible emptied. A user's own empty group stays.
		if removedFromGroup > 0 && len(kept) == 0 {
			continue
		}
		out = append(out, group)
	}
	return out
}

// hasCurrentGroup reports whether arr has a group whose matcher and hook are
// current.
func hasCurrentGroup(arr *jsonValue, matcher, command string) bool {
	for _, group := range arr.arr {
		groupHooks, ok := group.member("hooks")
		if !ok {
			continue
		}
		for _, hook := range groupHooks.arr {
			if cmd, ok := hookCommandOf(hook); ok && hookIsCurrent(hook, group, cmd, command, matcher) {
				return true
			}
		}
	}
	return false
}

// removeEntries removes every hook that belongs to crucible: the current
// record's entries, earlier records' crucible-shaped entries, and anything
// matching the installed command shape. It also removes only the groups,
// event arrays and hooks object that crucible emptied or created; a user's
// empty group or array is kept. It reports whether any hook was removed.
func removeEntries(doc *jsonValue, target *Target) bool {
	hooks, ok := doc.member("hooks")
	if !ok {
		return false
	}

	removed := false
	for i := 0; i < len(hooks.obj); i++ {
		event := hooks.obj[i].key
		arr := hooks.obj[i].val
		if arr.kind != jsonArray {
			continue
		}

		out := arr.arr[:0]
		for _, group := range arr.arr {
			groupHooks, ok := group.member("hooks")
			if !ok {
				out = append(out, group)
				continue
			}
			kept := groupHooks.arr[:0]
			removedFromGroup := 0
			for _, hook := range groupHooks.arr {
				cmd, ok := hookCommandOf(hook)
				if ok && (recordedEntry(target, event, cmd) || isCrucibleCommand(cmd)) {
					removed = true
					removedFromGroup++
					continue
				}
				kept = append(kept, hook)
			}
			groupHooks.arr = kept
			// Remove only a group crucible emptied.
			if removedFromGroup > 0 && len(kept) == 0 {
				continue
			}
			out = append(out, group)
		}
		arr.arr = out

		if len(arr.arr) == 0 && contains(target.CreatedEventGroups, event) {
			hooks.deleteMember(event)
			i--
		}
	}

	if len(hooks.obj) == 0 && target.CreatedHooksObject {
		doc.deleteMember("hooks")
	}
	return removed
}

// recordedEntry reports whether target recorded command under event.
func recordedEntry(target *Target, event, command string) bool {
	for _, entry := range target.Entries {
		if entry.Event == event && entry.Command == command {
			return true
		}
	}
	return false
}

// hasEntry reports whether the recorded hook command is present under the
// entry's event.
func hasEntry(doc *jsonValue, entry Entry) bool {
	hooks, ok := doc.member("hooks")
	if !ok {
		return false
	}
	arr, ok := hooks.member(entry.Event)
	if !ok {
		return false
	}
	for _, group := range arr.arr {
		groupHooks, ok := group.member("hooks")
		if !ok {
			continue
		}
		for _, hook := range groupHooks.arr {
			if cmd, ok := hookCommandOf(hook); ok && cmd == entry.Command {
				return true
			}
		}
	}
	return false
}

// hookCommandOf returns the command of a command hook, if hook is one.
func hookCommandOf(hook *jsonValue) (string, bool) {
	typ, ok := hook.member("type")
	if !ok || typ.kind != jsonString || typ.str != claudeHookType {
		return "", false
	}
	cmd, ok := hook.member("command")
	if !ok || cmd.kind != jsonString {
		return "", false
	}
	return cmd.str, true
}

// hookIsCurrent reports whether hook is crucible's current command for this
// binary with the expected timeout inside a group with the expected matcher.
func hookIsCurrent(hook, group *jsonValue, cmd, command, matcher string) bool {
	if !strings.HasSuffix(cmd, claudeHookSuffix) || !isCrucibleCommand(cmd) || !sameBinary(cmd, command) {
		return false
	}
	timeout, ok := hook.member("timeout")
	if !ok || timeout.kind != jsonNumber || timeout.number != "5" {
		return false
	}
	return groupHasMatcher(group, matcher)
}

// groupHasMatcher checks the group's matcher field. Non-tool events have no
// matcher (or an empty one); tool events require "*".
func groupHasMatcher(group *jsonValue, matcher string) bool {
	value, ok := group.member("matcher")
	if matcher == "" {
		return !ok || (value.kind == jsonString && value.str == "")
	}
	return ok && value.kind == jsonString && value.str == matcher
}

// hookGroup builds one matcher group with a single command hook.
func hookGroup(matcher, command string) *jsonValue {
	hook := objectValue(
		jsonMember{key: "type", val: stringValue(claudeHookType)},
		jsonMember{key: "command", val: stringValue(command)},
		jsonMember{key: "timeout", val: numberValue("5")},
	)
	groupHooks := arrayValue(hook)
	if matcher == "" {
		return objectValue(jsonMember{key: "hooks", val: groupHooks})
	}
	return objectValue(
		jsonMember{key: "matcher", val: stringValue(matcher)},
		jsonMember{key: "hooks", val: groupHooks},
	)
}

// expectedEntries describes the entries PlanAdd installs.
func expectedEntries(command string) []Entry {
	entries := make([]Entry, 0, len(claudeEvents))
	for _, ev := range claudeEvents {
		entries = append(entries, Entry{
			Event:   ev.name,
			Matcher: ev.matcher,
			Command: command,
			Timeout: claudeHookTimeout,
		})
	}
	return entries
}

// recordFor wraps one target in a Record keyed by its path.
func recordFor(path string, target Target) Record {
	return Record{Targets: map[string]*Target{path: &target}}
}

// previousHasEntry reports whether previous recorded this event and command.
func previousHasEntry(previous *Target, event, command string) bool {
	if previous == nil {
		return false
	}
	for _, entry := range previous.Entries {
		if entry.Event == event && entry.Command == command {
			return true
		}
	}
	return false
}

// isCrucibleCommand reports whether a command has the exact installed hook
// shape: a single-quoted absolute path to crucible's own binary, followed by
// the fail-open suffix. An unquoted command, or a quoted path to another
// program, is the user's even if it ends the same way.
func isCrucibleCommand(command string) bool {
	path, ok := crucibleHookPath(command)
	if !ok {
		return false
	}
	return isCrucibleBinaryName(filepath.Base(path))
}

// isCrucibleBinaryName reports whether base names a crucible binary. Release
// artifacts are not always called plain crucible (for example
// crucible-linux-amd64), so a hyphen or underscore suffix is accepted too. A
// different program such as not-crucible is not crucible's.
func isCrucibleBinaryName(base string) bool {
	base = strings.TrimSuffix(base, ".exe")
	return base == "crucible" ||
		strings.HasPrefix(base, "crucible-") ||
		strings.HasPrefix(base, "crucible_")
}

// crucibleHookPath returns the unquoted absolute binary path from a command
// with the installed hook shape. Both the current and round-2 suffixes are
// accepted, so older entries are recognized as crucible's.
func crucibleHookPath(command string) (string, bool) {
	suffix := ""
	switch {
	case strings.HasSuffix(command, claudeHookSuffix):
		suffix = claudeHookSuffix
	case strings.HasSuffix(command, claudeHookOldSuffix):
		suffix = claudeHookOldSuffix
	default:
		return "", false
	}
	quoted := strings.TrimSuffix(command, suffix)
	path, ok := unquoteShellSingle(quoted)
	if !ok || !filepath.IsAbs(path) {
		return "", false
	}
	return path, true
}

// unquoteShellSingle parses the single-quote quoting shellQuote produces. It
// accepts only quoted segments and backslash-quote escapes; anything else is
// not the canonical installed shape.
func unquoteShellSingle(s string) (string, bool) {
	var b strings.Builder
	inQuote := false
	sawQuote := false
	for i := 0; i < len(s); i++ {
		switch {
		case inQuote:
			if s[i] == '\'' {
				inQuote = false
				continue
			}
			b.WriteByte(s[i])
		case s[i] == '\'':
			inQuote = true
			sawQuote = true
		case s[i] == '\\' && i+1 < len(s) && s[i+1] == '\'':
			b.WriteByte('\'')
			i++
		default:
			return "", false
		}
	}
	if !sawQuote || inQuote {
		return "", false
	}
	return b.String(), true
}

// formattingChangesOutsideCrucible reports whether re-encoding the original
// with 2-space indentation would change lines outside crucible's own groups.
// It replaces each crucible group with its canonical encoding and compares the
// result with the canonical encoding of the whole document.
func formattingChangesOutsideCrucible(original []byte, doc *jsonValue, previous *Target) bool {
	spans := crucibleGroupSpans(doc, previous)
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })

	replaced := make([]byte, 0, len(original))
	last := int64(0)
	for _, span := range spans {
		if span.start < last || span.end < span.start || span.end > int64(len(original)) {
			continue
		}
		replaced = append(replaced, original[last:span.start]...)
		var b strings.Builder
		// Hook groups are array elements under hooks.<event>, at depth 3.
		span.value.write(&b, 3)
		replaced = append(replaced, b.String()...)
		last = span.end
	}
	replaced = append(replaced, original[last:]...)
	return !bytes.Equal(replaced, encodeJSON(doc))
}

// groupSpan is the source range of one hook group.
type groupSpan struct {
	start, end int64
	value      *jsonValue
}

// crucibleGroupSpans finds the groups that belong to crucible: those with a
// recorded entry or an exact installed command.
func crucibleGroupSpans(doc *jsonValue, previous *Target) []groupSpan {
	hooks, ok := doc.member("hooks")
	if !ok {
		return nil
	}
	var spans []groupSpan
	for _, ev := range claudeEvents {
		arr, ok := hooks.member(ev.name)
		if !ok {
			continue
		}
		for _, group := range arr.arr {
			if !groupIsCrucible(group, ev.name, previous) {
				continue
			}
			spans = append(spans, groupSpan{start: group.start, end: group.end, value: group})
		}
	}
	return spans
}

// groupIsCrucible reports whether a group contains a crucible hook.
func groupIsCrucible(group *jsonValue, event string, previous *Target) bool {
	groupHooks, ok := group.member("hooks")
	if !ok {
		return false
	}
	for _, hook := range groupHooks.arr {
		cmd, ok := hookCommandOf(hook)
		if !ok {
			continue
		}
		if isCrucibleCommand(cmd) || previousHasEntry(previous, event, cmd) {
			return true
		}
	}
	return false
}

// matcherFor returns the matcher for one event name.
func matcherFor(event string) string {
	for _, ev := range claudeEvents {
		if ev.name == event {
			return ev.matcher
		}
	}
	return ""
}

// contains reports whether names contains name.
func contains(names []string, name string) bool {
	for _, candidate := range names {
		if candidate == name {
			return true
		}
	}
	return false
}

// unionStrings returns a followed by every element of b that a does not have.
func unionStrings(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	out := append([]string(nil), a...)
	for _, name := range b {
		if !contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// hashBytes returns the lowercase hex SHA-256 of data.
func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// shellQuote quotes s for a POSIX shell, always with single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
