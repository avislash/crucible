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

// PlanAdd plans the hooks for one settings file. It is idempotent, replaces
// older crucible entries, and leaves the user's own hooks and every unrelated
// key and value in place.
func (a *Claude) PlanAdd(opts AddOptions) ([]setup.Change, Record, error) {
	path := a.settingsPath(opts.SettingsPath)
	command, err := a.hookCommand()
	if err != nil {
		return nil, Record{}, err
	}
	if err := a.refuseTemporaryBinary(); err != nil {
		return nil, Record{}, err
	}

	original, existed, err := readFile(path)
	if err != nil {
		return nil, Record{}, fmt.Errorf("harness: read %s: %w", path, err)
	}

	var doc *jsonValue
	if existed {
		doc, err = parseSettings(original)
		if err != nil {
			return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
		}
		if _, err := settingsHooks(doc); err != nil {
			return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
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
		return nil, recordFor(path, target), nil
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
	record := recordFor(path, target)
	record.Reformat = reformatted
	return []setup.Change{{Path: path, Old: old, New: newData, Mode: 0o600}}, record, nil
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
			case containsCrucibleEntries(backup, target):
				setRemoveNote(opts, fmt.Sprintf(
					"Note: the saved backup %s still contains crucible hooks; removing crucible's hooks by content instead.",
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
	if !removed {
		return nil, ErrNotInstalled
	}
	return []setup.Change{{Path: path, Old: currentData, New: encodeJSON(doc)}}, nil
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
	if len(target.Entries) == 0 {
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
	if isTemporaryBinaryPath(a.env.BinaryPath) {
		return fmt.Errorf(
			"harness: the running binary %s is a temporary build; install crucible first (for example with \"go install\" or a release) and run it from there",
			a.env.BinaryPath)
	}
	return nil
}

// temporaryDirs are the usual temporary folders, in addition to os.TempDir().
// TMPDIR can point elsewhere, so /tmp and the macOS folder roots are checked
// explicitly. Entries are checked as given and after EvalSymlinks.
var temporaryDirs = []string{
	"/tmp",
	"/var/tmp",
	"/private/tmp",
	"/private/var/folders",
	"/var/folders",
}

// isTemporaryBinaryPath reports whether path is under a temporary folder (as
// given or after resolving symlinks) or contains a go-build path element.
func isTemporaryBinaryPath(path string) bool {
	dirs := append([]string{os.TempDir()}, temporaryDirs...)
	if underAnyDir(path, dirs) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && underAnyDir(resolved, dirs) {
		return true
	}
	if hasGoBuildElement(path) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && hasGoBuildElement(resolved) {
		return true
	}
	return false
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
// shape: a single-quoted absolute path whose base name is crucible (or
// crucible.exe), followed by the fail-open suffix. An unquoted command, or a
// quoted path to another program, is the user's even if it ends the same way.
func isCrucibleCommand(command string) bool {
	path, ok := crucibleHookPath(command)
	if !ok {
		return false
	}
	base := filepath.Base(path)
	return base == "crucible" || base == "crucible.exe"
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
