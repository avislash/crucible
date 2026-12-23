package localsvc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/version"
)

const (
	// DefaultStatusInterval is how often the service reports client status.
	DefaultStatusInterval = 30 * time.Second
	// DefaultStatusRetryInitial is the first retry delay after a failed status
	// report.
	DefaultStatusRetryInitial = time.Second
	// DefaultStatusRetryMax caps the status retry backoff.
	DefaultStatusRetryMax = 5 * time.Minute
	// DefaultStatusTimeout bounds one status report or self-check.
	DefaultStatusTimeout = 10 * time.Second
	// DefaultStatusCheckInterval is how often local settings/CA files are
	// examined for a change that should trigger an immediate report.
	DefaultStatusCheckInterval = 2 * time.Second
	// statusRecordingCheckInterval is how often the reporter asks the relay
	// whether the hub gateway would record model calls.
	statusRecordingCheckInterval = 5 * time.Minute
)

// StatusConfig configures the client status reporter in the local service.
type StatusConfig struct {
	// Interval is the normal report period. Zero means DefaultStatusInterval.
	Interval time.Duration
	// RetryInitial and RetryMax configure the failure backoff. Zero values use
	// the defaults.
	RetryInitial time.Duration
	RetryMax     time.Duration
	// Timeout bounds one report or self-check. Zero means DefaultStatusTimeout.
	Timeout time.Duration
	// CheckInterval is how often settings/CA files are checked for changes.
	// Zero means DefaultStatusCheckInterval.
	CheckInterval time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
	// Version overrides version.Get().Version (tests). The reported value is
	// always truncated to 64 characters.
	Version string
	// SettingsPath overrides the Claude Code settings file path.
	SettingsPath string
	// CAPath overrides the CA certificate path.
	CAPath string
	// Disabled turns the reporter off.
	Disabled bool
}

// ClientStatus is the exact JSON body POSTed to <hub>/v1/client/status.
type ClientStatus struct {
	RouteMode             string   `json:"route_mode"`
	RelayOK               bool     `json:"relay_ok"`
	HubReachable          bool     `json:"hub_reachable"`
	RecordingModelCalls   bool     `json:"recording_model_calls"`
	RecordingHookEvents   bool     `json:"recording_hook_events"`
	CAExpiresAt           *string  `json:"ca_expires_at"`
	CAHosts               []string `json:"ca_hosts"`
	RemoteControlPossible bool     `json:"remote_control_possible"`
	Version               string   `json:"version"`
	UptimeS               int64    `json:"uptime_s"`
}

type statusReporter struct {
	hubURL        string
	tokenSource   func() (string, error)
	relayPort     int
	log           io.Writer
	env           harness.Env
	cfg           StatusConfig
	outboxEnabled bool
	start         time.Time
	client        *http.Client
	changed       chan struct{}
	closeIdleOnce sync.Once
	versionString string
	settingsPath  string
	caDir         string
	caCertPath    string
	interval      time.Duration
	retryInitial  time.Duration
	retryMax      time.Duration
	timeout       time.Duration
	checkInterval time.Duration
	now           func() time.Time

	recordingMu        sync.Mutex
	recordingChecked   bool
	recordingCheckedAt time.Time
	recordingModelCall bool
}

func newStatusReporter(hubURL string, tokenSource func() (string, error), relayPort int, log io.Writer, env harness.Env, cfg StatusConfig, outboxEnabled bool) *statusReporter {
	if log == nil {
		log = io.Discard
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultStatusInterval
	}
	retryInitial := cfg.RetryInitial
	if retryInitial <= 0 {
		retryInitial = DefaultStatusRetryInitial
	}
	retryMax := cfg.RetryMax
	if retryMax <= 0 {
		retryMax = DefaultStatusRetryMax
	}
	if retryMax < retryInitial {
		retryMax = retryInitial
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultStatusTimeout
	}
	checkInterval := cfg.CheckInterval
	if checkInterval <= 0 {
		checkInterval = DefaultStatusCheckInterval
	}
	settingsPath := cfg.SettingsPath
	if settingsPath == "" {
		settingsPath = filepath.Join(env.Home, ".claude", "settings.json")
	}
	caCertPath := cfg.CAPath
	if caCertPath == "" {
		caCertPath = env.CACertPath()
	}
	caDir := filepath.Dir(caCertPath)
	if strings.TrimSpace(env.Home) == "" && os.Getenv("XDG_CONFIG_HOME") == "" && cfg.CAPath == "" {
		// Keep a sane path; the reporter only reads it when it exists.
		caDir = ""
	}
	ver := cfg.Version
	if ver == "" {
		ver = version.Get().Version
	}
	if ver == "" {
		ver = "dev"
	}

	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       90 * time.Second,
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		// Never let a hub redirect the machine token elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &statusReporter{
		hubURL:        strings.TrimRight(hubURL, "/"),
		tokenSource:   tokenSource,
		relayPort:     relayPort,
		log:           log,
		env:           env,
		cfg:           cfg,
		outboxEnabled: outboxEnabled,
		start:         now(),
		client:        client,
		changed:       make(chan struct{}, 1),
		versionString: truncateVersion(ver),
		settingsPath:  settingsPath,
		caDir:         caDir,
		caCertPath:    caCertPath,
		interval:      interval,
		retryInitial:  retryInitial,
		retryMax:      retryMax,
		timeout:       timeout,
		checkInterval: checkInterval,
		now:           now,
	}
}

func truncateVersion(v string) string {
	// The hub schema accepts printable ASCII only and at most 64 bytes.
	var b strings.Builder
	for _, r := range strings.TrimSpace(v) {
		if r < 0x20 || r > 0x7e {
			continue
		}
		if b.Len() >= 64 {
			break
		}
		b.WriteByte(byte(r))
	}
	if b.Len() == 0 {
		return "dev"
	}
	return b.String()
}

// NotifyTokenChanged wakes the reporter so a re-pair is reported promptly.
func (r *statusReporter) NotifyTokenChanged() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

func (r *statusReporter) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.log, "service: "+format+"\n", args...)
}

// run reports status immediately, every interval, and when local settings, CA
// or token state change. A non-2xx answer is logged once and retried with
// exponential backoff. It never blocks or affects the relay or event forwarder.
func (r *statusReporter) run(ctx context.Context) {
	defer func() {
		if rec := recover(); rec != nil {
			r.logf("status reporter stopped after panic")
		}
		r.closeIdleOnce.Do(func() {
			if tr, ok := r.client.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
		})
	}()

	backoff := r.retryInitial
	nextSend := time.Now()
	lastFailureLogged := false
	lastFingerprint := r.stateFingerprint()
	checkTicker := time.NewTicker(r.checkInterval)
	defer checkTicker.Stop()

	for {
		// Wait until the next due time, a token change, a state change or
		// cancellation.
		wait := time.Until(nextSend)
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		forced := false
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-r.changed:
			timer.Stop()
			forced = true
		case <-checkTicker.C:
			timer.Stop()
			fp := r.stateFingerprint()
			if fp != lastFingerprint {
				lastFingerprint = fp
				forced = true
			} else {
				// Not due and nothing changed: wait again.
				continue
			}
		}

		ok, failure := r.reportOnce(ctx)
		if ok {
			backoff = r.retryInitial
			lastFailureLogged = false
			nextSend = time.Now().Add(r.interval)
			lastFingerprint = r.stateFingerprint()
			continue
		}
		if !lastFailureLogged && failure != "" {
			r.logf("status report: %s; retrying with backoff", failure)
			lastFailureLogged = true
		}
		if forced {
			// On an explicit change, try promptly, but keep backoff bounded.
			nextSend = time.Now().Add(0)
		} else {
			nextSend = time.Now().Add(backoff)
		}
		backoff *= 2
		if backoff > r.retryMax {
			backoff = r.retryMax
		}
	}
}

// stateFingerprint is a cheap summary of the local settings, CA file and route
// configuration that should trigger an immediate report when it changes.
func (r *statusReporter) stateFingerprint() string {
	var b strings.Builder
	if data, err := os.ReadFile(r.settingsPath); err == nil { // #nosec G304 -- configured settings path.
		b.Write(data)
	}
	b.WriteByte(0)
	if info, err := os.Lstat(r.caCertPath); err == nil {
		b.WriteString(info.ModTime().UTC().Format(time.RFC3339Nano))
		_, _ = fmt.Fprintf(&b, ":%d", info.Size())
	}
	b.WriteByte(0)
	if token, err := r.tokenSource(); err == nil && token != "" {
		// Hash rather than keep the token in memory as a fingerprint string.
		sum := sha256.Sum256([]byte(token))
		_, _ = fmt.Fprintf(&b, "%x", sum[:8])
	}
	return b.String()
}

// reportOnce collects the status and POSTs it. It returns ok=false and a short
// non-sensitive failure reason otherwise. Missing token is not a logged
// failure.
func (r *statusReporter) reportOnce(ctx context.Context) (bool, string) {
	token, err := r.tokenSource()
	if err != nil || token == "" {
		return false, ""
	}
	status := r.collectStatus(ctx, token)
	body, err := json.Marshal(status)
	if err != nil {
		return false, "could not encode status"
	}
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, r.hubURL+"/v1/client/status", strings.NewReader(string(body)))
	if err != nil {
		return false, "could not build status request"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, ""
		}
		return false, "hub unreachable"
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if resp.StatusCode == http.StatusNotFound {
			return false, "hub has no /v1/client/status endpoint (HTTP 404)"
		}
		return false, fmt.Sprintf("hub answered HTTP %d", resp.StatusCode)
	}
	return true, ""
}

// collectStatus runs the self-checks and builds the status payload.
func (r *statusReporter) collectStatus(ctx context.Context, token string) ClientStatus {
	routeMode := r.detectRouteMode()

	var ca *relay.CA
	if r.caDir != "" {
		if loaded, err := relay.LoadCA(r.caDir); err == nil {
			ca = loaded
		}
	}
	var caExpires *string
	caHosts := []string{}
	if ca != nil {
		expires := ca.ExpiresAt().UTC().Format(time.RFC3339)
		caExpires = &expires
		if hosts := ca.Hosts(); len(hosts) > 0 {
			caHosts = hosts
		}
	}

	relayOK := false
	if ca != nil && r.relayPort > 0 {
		checkCtx, cancel := context.WithTimeout(ctx, r.timeout)
		err := relay.ProbeCONNECT(checkCtx, fmt.Sprintf("127.0.0.1:%d", r.relayPort), ca)
		cancel()
		relayOK = err == nil
	}

	hubReachable := r.hubHealth(ctx)
	recordingModelCalls := r.checkRecordingModelCalls(ctx, routeMode)
	recordingHookEvents := hubReachable && r.outboxEnabled && token != ""
	remoteControl := false
	disabledBySettings := r.remoteControlDisabledBySettings()
	switch routeMode {
	case "off":
		// No ANTHROPIC_BASE_URL: Claude Code uses its default first-party
		// endpoint, so Remote Control is not blocked by crucible unless the
		// user disabled the features it needs.
		remoteControl = !disabledBySettings
	case "proxy":
		remoteControl = relayOK && ca != nil && !disabledBySettings
	}

	uptime := int64(r.now().Sub(r.start).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	return ClientStatus{
		RouteMode:             routeMode,
		RelayOK:               relayOK,
		HubReachable:          hubReachable,
		RecordingModelCalls:   recordingModelCalls,
		RecordingHookEvents:   recordingHookEvents,
		CAExpiresAt:           caExpires,
		CAHosts:               caHosts,
		RemoteControlPossible: remoteControl,
		Version:               r.versionString,
		UptimeS:               uptime,
	}
}

// checkRecordingModelCalls asks the local relay whether the hub gateway would
// record model calls from this machine. The answer is cached for five minutes
// so status reports never hammer the gateway. Routing off means not recorded
// without asking.
func (r *statusReporter) checkRecordingModelCalls(ctx context.Context, routeMode string) bool {
	if routeMode == "off" || r.relayPort <= 0 {
		return false
	}
	now := r.now()
	r.recordingMu.Lock()
	if r.recordingChecked {
		elapsed := now.Sub(r.recordingCheckedAt)
		if elapsed >= 0 && elapsed < statusRecordingCheckInterval {
			recording := r.recordingModelCall
			r.recordingMu.Unlock()
			return recording
		}
	}
	r.recordingMu.Unlock()

	recording := r.queryRecording(ctx)
	r.recordingMu.Lock()
	r.recordingModelCall = recording
	r.recordingChecked = true
	r.recordingCheckedAt = now
	r.recordingMu.Unlock()
	return recording
}

// queryRecording calls the gateway's recording self-check through the local
// relay. The relay adds the machine token; the status reporter never needs to.
func (r *statusReporter) queryRecording(ctx context.Context) bool {
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d%s", r.relayPort, relay.RecordingPath)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil || resp.StatusCode != http.StatusOK {
		return false
	}
	var reply struct {
		Recording bool `json:"recording"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return false
	}
	return reply.Recording
}

// remoteControlDisabledBySettings reports whether Claude Code's settings env
// disables the non-essential traffic or feature flags Remote Control needs.
func (r *statusReporter) remoteControlDisabledBySettings() bool {
	data, err := os.ReadFile(r.settingsPath) // #nosec G304 -- configured settings path.
	if err != nil {
		return false
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return false
	}
	envRaw, ok := doc["env"].(map[string]any)
	if !ok {
		return false
	}
	for _, key := range []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "CLAUDE_CODE_DISABLE_FEATURE_FLAGS"} {
		if v, ok := envRaw[key].(string); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// detectRouteMode reads Claude Code's settings and classifies the route.
func (r *statusReporter) detectRouteMode() string {
	data, err := os.ReadFile(r.settingsPath) // #nosec G304 -- configured settings path.
	if err != nil {
		return "off"
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return "off"
	}
	envRaw, ok := doc["env"].(map[string]any)
	if !ok {
		return "off"
	}
	get := func(key string) string {
		v, _ := envRaw[key].(string)
		return v
	}
	httpsProxy := get(harness.HTTPSProxyKey)
	nodeCA := get(harness.NodeExtraCAKey)
	if httpsProxy != "" && nodeCA != "" && r.isRelayProxyURL(httpsProxy) {
		return "proxy"
	}
	if get(harness.BaseURLKey) != "" {
		return "base-url"
	}
	return "off"
}

func (r *statusReporter) isRelayProxyURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := u.Hostname()
	if host == "" || u.Port() == "" {
		return false
	}
	return isLoopbackStatusHost(host)
}

func isLoopbackStatusHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (r *statusReporter) hubHealth(ctx context.Context) bool {
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, r.hubURL+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode >= 200 && resp.StatusCode <= 299
}

// startStatusReporter starts the status reporter goroutine when a hub and
// token source are configured. It has its own context so it never affects the
// relay or event forwarding.
func startStatusReporter(ctx context.Context, bg *sync.WaitGroup, cfg Config, clientEnv harness.Env, outboxEnabled bool, log io.Writer) *statusReporter {
	if cfg.HubAddress == "" || cfg.TokenSource == nil || cfg.InsecureNoAuth || cfg.Status.Disabled || cfg.StatusDisabled {
		return nil
	}
	statusCfg := cfg.Status
	if statusCfg.Interval == 0 && cfg.StatusInterval > 0 {
		statusCfg.Interval = cfg.StatusInterval
	}
	if statusCfg.RetryInitial == 0 && cfg.StatusRetryInitial > 0 {
		statusCfg.RetryInitial = cfg.StatusRetryInitial
	}
	if statusCfg.RetryMax == 0 && cfg.StatusRetryMax > 0 {
		statusCfg.RetryMax = cfg.StatusRetryMax
	}
	if statusCfg.Timeout == 0 && cfg.StatusTimeout > 0 {
		statusCfg.Timeout = cfg.StatusTimeout
	}
	if statusCfg.CheckInterval == 0 && cfg.StatusCheckInterval > 0 {
		statusCfg.CheckInterval = cfg.StatusCheckInterval
	}
	reporter := newStatusReporter(cfg.HubAddress, cfg.TokenSource, cfg.Relay.Port, log, clientEnv, statusCfg, outboxEnabled)
	bg.Add(1)
	go func() {
		defer bg.Done()
		reporter.run(ctx)
	}()
	return reporter
}
