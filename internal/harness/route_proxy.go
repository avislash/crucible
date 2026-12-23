package harness

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/avislash/crucible/internal/setup"
)

// Env keys of the proxy route. The legacy base-URL route uses BaseURLKey.
const (
	BaseURLKey     = "ANTHROPIC_BASE_URL"
	HTTPSProxyKey  = "HTTPS_PROXY"
	NoProxyKey     = "NO_PROXY"
	NodeExtraCAKey = "NODE_EXTRA_CA_CERTS"
	// DefaultNoProxy keeps local traffic away from the local relay.
	DefaultNoProxy = "localhost,127.0.0.1,::1"
)

// proxyKeyOrder fixes the order keys are inserted into the settings env object.
var proxyKeyOrder = []string{HTTPSProxyKey, NoProxyKey, NodeExtraCAKey}

// RouteKeys returns the env keys for Answers when proxy routing is selected.
func (a Answers) RouteKeys() map[string]string {
	if a.RouteMode != ProxyRouteMode && a.ProxyURL == "" && a.CAPath == "" {
		return nil
	}
	keys := map[string]string{}
	if a.ProxyURL != "" {
		keys[HTTPSProxyKey] = a.ProxyURL
	}
	if a.CAPath != "" {
		keys[NodeExtraCAKey] = a.CAPath
	}
	keys[NoProxyKey] = DefaultNoProxy
	return keys
}

func validateProxyKeys(keys map[string]string) error {
	if len(keys) == 0 {
		return errors.New("harness: proxy route has no keys")
	}
	proxyURL := keys[HTTPSProxyKey]
	if strings.TrimSpace(proxyURL) == "" {
		return errors.New("harness: proxy route is missing HTTPS_PROXY")
	}
	caPath := keys[NodeExtraCAKey]
	if strings.TrimSpace(caPath) == "" {
		return errors.New("harness: proxy route is missing NODE_EXTRA_CA_CERTS")
	}
	if !filepath.IsAbs(caPath) {
		return fmt.Errorf("harness: the CA path %q is not absolute", caPath)
	}
	for k, v := range keys {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return fmt.Errorf("harness: proxy route key %q has an empty value", k)
		}
	}
	return nil
}

func sortedProxyKeys(keys map[string]string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(keys))
	for _, k := range proxyKeyOrder {
		if _, ok := keys[k]; ok {
			out = append(out, k)
			seen[k] = true
		}
	}
	var rest []string
	for k := range keys {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func copyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// RouteEqual reports whether two route records are equal, including their key
// sets.
func RouteEqual(a, b *Route) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.Mode != b.Mode || a.Key != b.Key || a.Value != b.Value ||
		a.ExistedBefore != b.ExistedBefore || a.BeforeSHA256 != b.BeforeSHA256 ||
		a.AfterSHA256 != b.AfterSHA256 || a.BackupPath != b.BackupPath ||
		a.CreatedEnv != b.CreatedEnv {
		return false
	}
	return mapsEqual(a.Keys, b.Keys)
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func isLoopbackBaseHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isCrucibleBaseURL reports whether raw is a loopback /anthropic base URL of
// the kind crucible wrote before the proxy route, eligible for migration.
func isCrucibleBaseURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Hostname() == "" || u.Port() == "" || !isLoopbackBaseHost(u.Hostname()) {
		return false
	}
	return strings.TrimRight(u.Path, "/") == "/anthropic"
}

// applyRouteKeys merges the desired key set into doc. It migrates a crucible
// base URL, replaces values crucible previously owned (oldKeys) and refuses to
// overwrite any value the user set to something else. It reports whether the
// document changed and whether it created the env object.
func applyRouteKeys(doc *jsonValue, desired map[string]string, oldKeys map[string]string) (changed, createdEnv bool, err error) {
	env, hasEnv, err := settingsEnv(doc)
	if err != nil {
		return false, false, err
	}
	// Every desired key is checked before mutating anything.
	for _, key := range sortedProxyKeys(desired) {
		want := desired[key]
		cur, exists, evalErr := envValue(doc, key)
		if evalErr != nil {
			return false, false, evalErr
		}
		if exists && cur != want {
			if oldKeys[key] != cur {
				return false, false, fmt.Errorf("%s is already set in the Claude Code settings env by someone other than crucible; refusing to overwrite it", key)
			}
		}
	}
	// Any other proxy variable set in the settings env belongs to the user and
	// would compete with the relay route (for example HTTP_PROXY or lowercase
	// forms). Crucible never writes those keys.
	for _, key := range proxyConflictKeys {
		if _, wanted := desired[key]; wanted {
			continue
		}
		cur, exists, evalErr := envValue(doc, key)
		if evalErr != nil {
			return false, false, evalErr
		}
		if exists && strings.TrimSpace(cur) != "" {
			return false, false, fmt.Errorf("%s is already set in the Claude Code settings env by someone other than crucible; refusing to overwrite it", key)
		}
	}

	removeBaseURL := false
	if _, desiredBase := desired[BaseURLKey]; !desiredBase {
		cur, exists, evalErr := envValue(doc, BaseURLKey)
		if evalErr != nil {
			return false, false, evalErr
		}
		if exists {
			if oldKeys[BaseURLKey] == cur || isCrucibleBaseURL(cur) {
				removeBaseURL = true
			} else {
				return false, false, fmt.Errorf("ANTHROPIC_BASE_URL is already set by someone other than crucible; refusing to overwrite it")
			}
		}
	}

	var toSet []string
	for _, key := range sortedProxyKeys(desired) {
		cur, exists, evalErr := envValue(doc, key)
		if evalErr != nil {
			return false, false, evalErr
		}
		if !exists || cur != desired[key] {
			toSet = append(toSet, key)
		}
	}
	if len(toSet) == 0 && !removeBaseURL {
		return false, false, nil
	}
	if !hasEnv {
		env = objectValue()
		doc.setMember("env", env)
		createdEnv = true
	}
	if removeBaseURL {
		env.deleteMember(BaseURLKey)
	}
	for _, key := range toSet {
		env.setMember(key, stringValue(desired[key]))
	}
	return true, createdEnv, nil
}

// planAddWithProxyRoute is the proxy counterpart of planAddWithRoute.
func (a *Claude) planAddWithProxyRoute(opts AddOptions, hooks hooksPlan, keys map[string]string) ([]setup.Change, Record, error) {
	path := a.settingsPath(opts.SettingsPath)
	if err := validateProxyKeys(keys); err != nil {
		return nil, Record{}, err
	}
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

	oldKeys := map[string]string{}
	if opts.Previous != nil && opts.Previous.Route != nil {
		oldKeys = opts.Previous.Route.Settings()
	}
	changed, createdEnv, err := applyRouteKeys(doc, keys, oldKeys)
	if err != nil {
		return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
	}

	target := hooks.target
	target.Answers = opts.Answers

	if !changed {
		if target.Route == nil || !target.Route.IsProxy() || !mapsEqual(target.Route.Keys, keys) {
			// Keys were already present (for example set by hand or by an old
			// record); record their current state so off removes only these
			// values. No file change is needed.
			target.Route = &Route{
				Mode:          ProxyRouteMode,
				Keys:          copyStringMap(keys),
				ExistedBefore: hooks.existed,
				BeforeSHA256:  hashBytes(hooks.after),
				AfterSHA256:   hashBytes(hooks.after),
			}
		}
		var changes []setup.Change
		if hooks.change != nil {
			changes = append(changes, *hooks.change)
		}
		record := recordFor(path, target)
		record.Reformat = hooks.reformat
		return changes, record, nil
	}

	final := encodeJSON(doc)
	route := &Route{
		Mode:          ProxyRouteMode,
		Keys:          copyStringMap(keys),
		ExistedBefore: hooks.existed,
		BeforeSHA256:  hashBytes(hooks.after),
		AfterSHA256:   hashBytes(final),
		CreatedEnv:    createdEnv,
	}

	// Migrating a route in place: when the file is still byte-for-byte what the
	// previous route wrote, carry its pre-route backup forward so turning the
	// route off later restores the pre-crucible bytes.
	if opts.Previous != nil && opts.Previous.Route != nil && hooks.change == nil &&
		hashBytes(hooks.original) == opts.Previous.Route.AfterSHA256 {
		route.ExistedBefore = opts.Previous.Route.ExistedBefore
		route.BeforeSHA256 = opts.Previous.Route.BeforeSHA256
		route.BackupPath = opts.Previous.Route.BackupPath
		route.CreatedEnv = opts.Previous.Route.CreatedEnv || createdEnv
	}

	target.Route = route
	target.AfterSHA256 = hashBytes(final)

	// If the file changed since the previous record, the old top-level backup
	// is not a safe baseline for this target; start a new baseline.
	if opts.Previous != nil && opts.Previous.AfterSHA256 != hashBytes(hooks.original) && hooks.change == nil {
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

// planAddRemoveProxyRoute removes a previously recorded proxy route while
// keeping (or adding) hooks. It mirrors planAddRemoveRoute: if any recorded key
// is missing or was changed by hand, the file is left alone and the route record
// is dropped.
func (a *Claude) planAddRemoveProxyRoute(opts AddOptions, hooks hooksPlan) ([]setup.Change, Record, error) {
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

	keys := route.Settings()
	allOurs := true
	anyPresent := false
	for key, want := range keys {
		cur, exists, err := envValue(doc, key)
		if err != nil {
			return nil, Record{}, fmt.Errorf("harness: %s: %w", path, err)
		}
		if !exists {
			allOurs = false
			continue
		}
		anyPresent = true
		if cur != want {
			allOurs = false
		}
	}

	if !allOurs || !anyPresent {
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
		if readErr == nil && hashBytes(backup) == route.BeforeSHA256 && !containsRouteSettings(backup, route) {
			final = backup
			restored = true
		}
	}
	if final == nil {
		removed, removeErr := removeRouteSettings(doc, route)
		if removeErr != nil {
			return nil, Record{}, fmt.Errorf("harness: %s: %w", path, removeErr)
		}
		if !removed {
			var changes []setup.Change
			if hooks.change != nil {
				changes = append(changes, *hooks.change)
			}
			target := hooks.target
			target.Route = nil
			target.AfterSHA256 = hashBytes(hooks.after)
			record := recordFor(path, target)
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
		target.ExistedBefore = hooks.existed
		target.BeforeSHA256 = ""
		target.BackupPath = ""
	} else if opts.Previous.AfterSHA256 != hashBytes(hooks.original) && hooks.change == nil {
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

// PlanSetRoute adds or removes the proxy route key set (or delegates to
// PlanSetBaseURL when no proxy mode/keys are supplied). The three env keys are
// written in one atomic settings change.
func (a *Claude) PlanSetRoute(target *Target, opts RouteOptions) ([]setup.Change, *Target, error) {
	if opts.Mode != ProxyRouteMode && len(opts.Keys) == 0 && opts.ProxyURL == "" && opts.CAPath == "" && (target == nil || target.Route == nil || !target.Route.IsProxy()) {
		return a.PlanSetBaseURL(target, opts)
	}
	if !opts.Enable {
		return a.planSetProxyRouteOff(target, opts)
	}

	keys := opts.Keys
	if len(keys) == 0 {
		if opts.ProxyURL == "" && opts.CAPath == "" {
			return nil, target, errors.New("harness: proxy route needs HTTPS_PROXY and the CA path")
		}
		keys = Answers{RouteMode: ProxyRouteMode, ProxyURL: opts.ProxyURL, CAPath: opts.CAPath}.RouteKeys()
	}
	if err := validateProxyKeys(keys); err != nil {
		return nil, target, err
	}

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
	oldKeys := map[string]string{}
	if target != nil && target.Route != nil {
		oldKeys = target.Route.Settings()
	}
	changed, createdEnv, err := applyRouteKeys(doc, keys, oldKeys)
	if err != nil {
		return nil, target, fmt.Errorf("harness: %s: %w", path, err)
	}
	if !changed {
		if target != nil && target.Route != nil && target.Route.IsProxy() && mapsEqual(target.Route.Keys, keys) {
			return nil, target, nil
		}
		updated := routeTarget(target, path, existed, original)
		if createdParent {
			updated.CreatedParentDir = true
		}
		updated.Route = &Route{
			Mode:          ProxyRouteMode,
			Keys:          copyStringMap(keys),
			ExistedBefore: existed,
			BeforeSHA256:  hashBytes(original),
			AfterSHA256:   hashBytes(original),
		}
		updated.AfterSHA256 = hashBytes(original)
		return nil, updated, nil
	}

	newData := encodeJSON(doc)
	updated := routeTarget(target, path, existed, original)
	if createdParent {
		updated.CreatedParentDir = true
	}
	route := &Route{
		Mode:          ProxyRouteMode,
		Keys:          copyStringMap(keys),
		ExistedBefore: existed,
		BeforeSHA256:  hashBytes(original),
		AfterSHA256:   hashBytes(newData),
		CreatedEnv:    createdEnv,
	}
	if target != nil && target.Route != nil && hashBytes(original) == target.Route.AfterSHA256 && target.Route.BackupPath != "" {
		route.ExistedBefore = target.Route.ExistedBefore
		route.BeforeSHA256 = target.Route.BeforeSHA256
		route.BackupPath = target.Route.BackupPath
		route.CreatedEnv = target.Route.CreatedEnv || createdEnv
	}
	updated.Route = route
	updated.AfterSHA256 = hashBytes(newData)

	var old []byte
	if existed {
		old = original
	}
	return []setup.Change{{Path: path, Old: old, New: newData, Mode: 0o600}}, updated, nil
}

func (a *Claude) planSetProxyRouteOff(target *Target, opts RouteOptions) ([]setup.Change, *Target, error) {
	if target == nil || target.Route == nil {
		return nil, target, nil
	}
	if !target.Route.IsProxy() {
		return a.PlanSetBaseURL(target, RouteOptions{SettingsPath: opts.SettingsPath, Enable: false})
	}
	route := target.Route
	path := a.settingsPath(opts.SettingsPath)
	original, existed, err := readFile(path)
	if err != nil {
		return nil, target, fmt.Errorf("harness: read %s: %w", path, err)
	}
	if !existed {
		return nil, target, nil
	}
	doc, err := parseSettings(original)
	if err != nil {
		return nil, target, fmt.Errorf("harness: %s: %w", path, err)
	}
	env, hasEnv, err := settingsEnv(doc)
	if err != nil {
		return nil, target, fmt.Errorf("harness: %s: %w", path, err)
	}
	if !hasEnv {
		return nil, target, nil
	}

	keys := route.Settings()
	var present []string
	for key, want := range keys {
		cur, exists, evalErr := envValue(doc, key)
		if evalErr != nil {
			return nil, target, fmt.Errorf("harness: %s: %w", path, evalErr)
		}
		if !exists {
			continue
		}
		if cur != want {
			return nil, target, fmt.Errorf("harness: %s is not the value crucible set; leaving it unchanged", key)
		}
		present = append(present, key)
	}
	if len(present) == 0 {
		return nil, target, nil
	}

	if hashBytes(original) == route.AfterSHA256 {
		if route.BackupPath != "" {
			backup, readErr := os.ReadFile(route.BackupPath) // #nosec G304 -- path comes from the saved record.
			if readErr == nil && hashBytes(backup) == route.BeforeSHA256 && !containsRouteSettings(backup, route) {
				updated := *target
				updated.AfterSHA256 = hashBytes(backup)
				updated.Route = nil
				return []setup.Change{{Path: path, Old: original, New: backup}}, &updated, nil
			}
		}
		if !route.ExistedBefore && targetHasNoEntries(target) && route.BackupPath == "" {
			return []setup.Change{{Path: path, Old: original, Delete: true}}, nil, nil
		}
	}

	for _, key := range present {
		env.deleteMember(key)
	}
	if len(env.obj) == 0 && route.CreatedEnv {
		doc.deleteMember("env")
	}
	newData := encodeJSON(doc)
	updated := *target
	updated.AfterSHA256 = hashBytes(newData)
	updated.Route = nil
	updated.ExistedBefore = existed
	updated.BeforeSHA256 = ""
	updated.BackupPath = ""
	return []setup.Change{{Path: path, Old: original, New: newData}}, &updated, nil
}

func targetHasNoEntries(target *Target) bool {
	return target == nil || (len(target.Entries) == 0 && !target.CreatedHooksObject && len(target.CreatedEventGroups) == 0)
}

// PlanRemoveMatchingProxyKeys is the no-record fallback for turning the proxy
// route off. It removes only env keys whose current value exactly matches
// expected (the three key/value pairs crucible writes), leaving every other
// key and the rest of the file alone. It returns no changes when the file is
// missing or holds none of the matching keys.
func (a *Claude) PlanRemoveMatchingProxyKeys(settingsPath string, expected map[string]string) ([]setup.Change, error) {
	path := a.settingsPath(settingsPath)
	original, existed, err := readFile(path)
	if err != nil {
		return nil, fmt.Errorf("harness: read %s: %w", path, err)
	}
	if !existed {
		return nil, nil
	}
	doc, err := parseSettings(original)
	if err != nil {
		return nil, fmt.Errorf("harness: %s: %w", path, err)
	}
	env, hasEnv, err := settingsEnv(doc)
	if err != nil {
		return nil, fmt.Errorf("harness: %s: %w", path, err)
	}
	if !hasEnv {
		return nil, nil
	}
	removed := false
	for key, want := range expected {
		value, exists := env.member(key)
		if !exists || value.kind != jsonString || value.str != want {
			continue
		}
		env.deleteMember(key)
		removed = true
	}
	if !removed {
		return nil, nil
	}
	return []setup.Change{{Path: path, Old: original, New: encodeJSON(doc), Mode: 0o600}}, nil
}

// containsRouteSettings reports whether data still has any env key owned by
// route. Parse errors are treated as dirty so a backup is never restored.
func containsRouteSettings(data []byte, route *Route) bool {
	if route == nil {
		return false
	}
	doc, err := parseSettings(data)
	if err != nil {
		return true
	}
	keys := route.Settings()
	if len(keys) == 0 {
		_, exists, evalErr := envValue(doc, baseURLKey)
		return evalErr != nil || exists
	}
	for key := range keys {
		_, exists, evalErr := envValue(doc, key)
		if evalErr != nil || exists {
			return true
		}
	}
	return false
}

// removeRouteSettings removes every recorded key whose current value still
// matches, and removes an env object crucible created when it becomes empty.
func removeRouteSettings(doc *jsonValue, route *Route) (bool, error) {
	if route == nil {
		return false, nil
	}
	keys := route.Settings()
	if len(keys) == 0 {
		return false, nil
	}
	env, ok, err := settingsEnv(doc)
	if err != nil || !ok {
		return false, err
	}
	removed := false
	for key, want := range keys {
		value, exists := env.member(key)
		if !exists {
			continue
		}
		if value.kind != jsonString || value.str != want {
			continue
		}
		env.deleteMember(key)
		removed = true
	}
	if removed && len(env.obj) == 0 && route.CreatedEnv {
		doc.deleteMember("env")
	}
	return removed, nil
}
