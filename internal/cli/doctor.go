package cli

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/harness"
	"github.com/avislash/crucible/internal/relay"
	"github.com/avislash/crucible/internal/server/gw"
	"github.com/avislash/crucible/internal/unit"
)

// doctorDeps supplies the client checks' environment. Tests replace the HTTP
// client, direct URL, service manager and settings locations with fakes.
type doctorDeps struct {
	Env        harness.Env
	Out        io.Writer
	ErrOut     io.Writer
	Platform   unit.Platform
	Manager    unit.Manager
	HTTP       *http.Client
	DirectURL  string
	ProxyProbe func(ctx context.Context, relayBase, caCertPath string) error
	Now        func() time.Time
	// ManagedSettingsPath, ProjectDir and LookupEnv let tests supply the
	// managed settings file, current project and shell environment without
	// touching the real ones. Empty LookupEnv means os.LookupEnv.
	ManagedSettingsPath string
	ProjectDir          string
	LookupEnv           func(string) (string, bool)
}

// defaultDoctorDeps returns the real environment.
func defaultDoctorDeps(out, errOut io.Writer) doctorDeps {
	platform := unit.PlatformFor(runtime.GOOS)
	projectDir, _ := os.Getwd()
	return doctorDeps{
		Env:      harness.DefaultEnv(),
		Out:      out,
		ErrOut:   errOut,
		Platform: platform,
		Manager:  unit.NewManager(platform, errOut),
		HTTP: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				Proxy: nil,
				DialContext: (&net.Dialer{
					Timeout:   5 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout: 5 * time.Second,
				IdleConnTimeout:     90 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		DirectURL:           relay.DefaultDirectURL,
		ProxyProbe:          defaultRelayProbe,
		ManagedSettingsPath: harness.DefaultManagedSettingsPath(),
		ProjectDir:          projectDir,
		LookupEnv:           os.LookupEnv,
	}
}

// newDoctorCommand returns `crucible doctor`.
func newDoctorCommand(out, errOut io.Writer) *cobra.Command {
	return buildDoctorCommand(func() doctorDeps { return defaultDoctorDeps(out, errOut) })
}

// buildDoctorCommand builds the command with an injectable dependency supplier.
func buildDoctorCommand(deps func() doctorDeps) *cobra.Command {
	return &cobra.Command{
		Use:           "doctor",
		Short:         "Check the crucible roles configured on this machine",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDoctor(cmd.Context(), deps())
		},
	}
}

// errTokenRevoked means the hub answered 401 to this machine's token.
var errTokenRevoked = errors.New("machine token revoked or unknown on the hub")

// checkMachineToken asks the hub whether this machine's token is accepted. It
// posts an empty event batch to POST /v1/events: the hub authenticates the
// token before rejecting the empty batch, so 401 means revoked/unknown and
// 400/422 (or any 2xx) means the token was accepted. It never logs or returns
// the token.
func checkMachineToken(ctx context.Context, client *http.Client, cfg clientcfg.Config) error {
	if cfg.Hub == "" || cfg.TokenStore == "" || cfg.Name == "" {
		return errors.New("this machine is not paired")
	}
	token, err := clientcfg.LoadToken(cfg.Hub, cfg.TokenStore)
	if err != nil {
		if errors.Is(err, clientcfg.ErrTokenNotFound) {
			return errors.New("machine token not found; run crucible pair --force")
		}
		return fmt.Errorf("load machine token: %w", err)
	}
	if client == nil {
		client = &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				Proxy: nil,
				DialContext: (&net.Dialer{
					Timeout:   5 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout: 5 * time.Second,
				IdleConnTimeout:     90 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(cfg.Hub, "/")+"/v1/events", strings.NewReader(`{"events":[]}`))
	if err != nil {
		return fmt.Errorf("build machine token check: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("contact the hub: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return errTokenRevoked
	case http.StatusOK, http.StatusCreated, http.StatusNoContent,
		http.StatusBadRequest, http.StatusUnprocessableEntity:
		return nil
	default:
		return fmt.Errorf("hub answered HTTP %d to the machine token check", resp.StatusCode)
	}
}

// doctorCheck is one line of output.
type doctorCheck struct {
	Name   string
	OK     bool
	Detail string
	Fix    string
}

// runDoctor checks the client role: the managed unit, the relay, the hub path
// and the direct path.
func runDoctor(ctx context.Context, deps doctorDeps) error {
	cfg, err := clientcfg.Load()
	if errors.Is(err, clientcfg.ErrNotConfigured) {
		_, _ = fmt.Fprintln(deps.Out, "client  not configured (run crucible init client)")
		return nil
	}
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintln(deps.Out, "client")
	checks := clientChecks(ctx, deps, cfg)
	broken := false
	for _, check := range checks {
		mark := "✓"
		if !check.OK {
			mark = "✗"
			broken = true
		}
		line := fmt.Sprintf("  %s %-9s %s", mark, check.Name, check.Detail)
		if !check.OK && check.Fix != "" {
			line += " → " + check.Fix
		}
		_, _ = fmt.Fprintln(deps.Out, line)
	}
	if broken {
		return &ExitError{Code: 1}
	}
	return nil
}

// clientChecks returns the client-role checks in display order.
func clientChecks(ctx context.Context, deps doctorDeps, cfg clientcfg.Config) []doctorCheck {
	configHome := configHomeFor(deps.Env)
	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}

	unitCheck := doctorCheck{Name: "unit"}
	if !unit.Supported(deps.Platform) {
		unitCheck.Detail = "the local relay is not supported on this platform"
		unitCheck.Fix = "run Claude Code directly"
	} else {
		files, filesErr := unit.Files(deps.Platform, deps.Env.BinaryPath, cfg.RelayPort, configHome, deps.Env.Home)
		units, unitsErr := unit.Units(deps.Platform, configHome, deps.Env.Home)
		switch {
		case filesErr != nil || unitsErr != nil:
			unitCheck.Detail = "unit files are not configured"
			unitCheck.Fix = "crucible init client"
		default:
			missing := false
			for _, file := range files {
				_, exists, readErr := readOptional(file.Path)
				if readErr != nil {
					unitCheck.Detail = readErr.Error()
					unitCheck.Fix = "crucible init client"
					missing = true
					break
				}
				if !exists {
					unitCheck.Detail = file.Path + " is missing"
					unitCheck.Fix = "crucible init client"
					missing = true
					break
				}
			}
			if !missing {
				active, activeErr := deps.Manager.IsActive(ctx, units[len(units)-1])
				if (activeErr != nil || !active) && deps.Platform == unit.Linux && len(units) > 1 {
					socketActive, sockErr := deps.Manager.IsActive(ctx, units[0])
					if sockErr == nil && socketActive {
						active = true
						activeErr = nil
					}
				}
				if activeErr != nil {
					unitCheck.Detail = activeErr.Error()
					unitCheck.Fix = "crucible init client"
				} else if !active {
					unitCheck.Detail = "the service is not running"
					unitCheck.Fix = "crucible init client"
				} else {
					unitCheck.OK = true
					unitCheck.Detail = "the service is active"
				}
			}
		}
	}

	relayCheck := doctorCheck{Name: "relay"}
	if cfg.RelayPort == 0 || cfg.Gateway == "" {
		relayCheck.Detail = "the local relay is not configured"
		relayCheck.Fix = "crucible init client"
	} else {
		relayBase := fmt.Sprintf("http://127.0.0.1:%d", cfg.RelayPort)
		if err := checkURL(ctx, deps.HTTP, http.MethodHead, relayBase+"/anthropic/api/hello"); err != nil {
			relayCheck.Detail = err.Error()
			relayCheck.Fix = "crucible init client"
		} else {
			relayCheck.OK = true
			relayCheck.Detail = relayBase + "/anthropic answers"
		}
	}

	hubCheck := doctorCheck{Name: "hub path"}
	if cfg.Gateway == "" {
		hubCheck.Detail = "the hub gateway is not configured"
		hubCheck.Fix = "crucible init client"
	} else if err := checkURL(ctx, deps.HTTP, http.MethodGet, strings.TrimRight(cfg.Gateway, "/")+"/healthz"); err != nil {
		hubCheck.Detail = err.Error()
		hubCheck.Fix = "check the hub and the gateway address"
	} else {
		hubCheck.OK = true
		hubCheck.Detail = cfg.Gateway + "/healthz answers"
	}

	pairingCheck := doctorCheck{Name: "pairing"}
	if cfg.Hub == "" || cfg.Name == "" || cfg.TokenStore == "" {
		pairingCheck.Detail = "this machine is not paired"
		pairingCheck.Fix = "crucible pair --force"
	} else if err := checkMachineToken(ctx, deps.HTTP, cfg); err != nil {
		if errors.Is(err, errTokenRevoked) {
			pairingCheck.Detail = clientcfg.RevokedTokenMessage
		} else {
			pairingCheck.Detail = err.Error()
			pairingCheck.Fix = "crucible pair --force"
		}
	} else {
		pairingCheck.OK = true
		pairingCheck.Detail = "machine token accepted by the hub"
	}

	directCheck := doctorCheck{Name: "direct"}
	if err := checkURL(ctx, deps.HTTP, http.MethodHead, strings.TrimRight(deps.DirectURL, "/")+"/api/hello"); err != nil {
		directCheck.Detail = err.Error()
		directCheck.Fix = "check network access to Anthropic"
	} else {
		directCheck.OK = true
		directCheck.Detail = deps.DirectURL + " answers"
	}

	settingsPath := filepath.Join(deps.Env.Home, ".claude", "settings.json")
	settingsEnv, settingsEnvErr := claudeSettingsEnv(settingsPath)

	caCheck := doctorCACheck(deps.Env, now)

	routeCheck, routeMode := doctorRouteCheck(deps.Env, cfg)

	nodeCACheck := doctorNodeCACheck(settingsEnv, settingsEnvErr, routeMode)

	proxyCheck := doctorCheck{Name: "proxy"}
	proxyOK := false
	if cfg.RelayPort == 0 || cfg.Gateway == "" {
		proxyCheck.Detail = "the local relay is not configured"
		proxyCheck.Fix = "crucible init client"
	} else {
		relayBase := fmt.Sprintf("http://127.0.0.1:%d", cfg.RelayPort)
		probe := deps.ProxyProbe
		if probe == nil {
			probe = defaultRelayProbe
		}
		caPath := ""
		routeKeysPresent := false
		if settingsEnv != nil {
			caPath = strings.TrimSpace(settingsEnv[harness.NodeExtraCAKey])
			routeKeysPresent = strings.TrimSpace(settingsEnv[harness.HTTPSProxyKey]) != "" ||
				strings.TrimSpace(settingsEnv[harness.NoProxyKey]) != "" ||
				caPath != ""
		}
		if caPath == "" && (routeMode == "proxy" || routeKeysPresent) {
			proxyCheck.Detail = "NODE_EXTRA_CA_CERTS is not set in Claude Code settings"
			proxyCheck.Fix = "crucible route claude on"
		} else {
			if caPath == "" {
				// Route off (or legacy base URL): still check the relay against
				// the configured CA file.
				caPath = caCertPathFor(deps.Env)
			}
			if err := probe(ctx, relayBase, caPath); err != nil {
				proxyCheck.Detail = "CONNECT + TLS probe failed: " + err.Error()
				proxyCheck.Fix = "crucible route claude on"
			} else {
				proxyOK = true
				proxyCheck.OK = true
				proxyCheck.Detail = "CONNECT to api.anthropic.com presents a leaf chaining to " + caPath + " (ALPN http/1.1)"
			}
		}
	}

	expectedKeys := map[string]string{}
	if cfg.RelayPort > 0 {
		expectedKeys = proxyRouteKeys(cfg.RelayPort, caCertPathFor(deps.Env))
	}
	previousKeys := map[string]string{}
	if state, stateErr := harness.LoadState(deps.Env); stateErr == nil {
		if target := state.Target("claude", settingsPath); target != nil && target.Route != nil {
			previousKeys = target.Route.Settings()
		}
	}
	conflictsCheck := doctorCheck{Name: "proxy conflicts"}
	conflicts, conflictErr := harness.FindProxyConflicts(harness.ProxyConflictOptions{
		UserSettingsPath:    settingsPath,
		Expected:            expectedKeys,
		Previous:            previousKeys,
		ManagedSettingsPath: deps.ManagedSettingsPath,
		ProjectDir:          projectDirOrCurrent(deps.ProjectDir),
		LookupEnv:           deps.LookupEnv,
	})
	if conflictErr != nil {
		conflictsCheck.Detail = "could not check proxy settings: " + conflictErr.Error()
		conflictsCheck.Fix = "check the Claude Code settings files"
	} else if len(conflicts) > 0 {
		parts := make([]string, 0, len(conflicts))
		for _, conflict := range conflicts {
			parts = append(parts, conflict.Error())
		}
		conflictsCheck.Detail = strings.Join(parts, "; ")
		conflictsCheck.Fix = "remove the conflicting proxy settings"
	} else {
		conflictsCheck.OK = true
		conflictsCheck.Detail = "no conflicting proxy settings"
	}

	remoteCheck := doctorRemoteControlCheck(routeMode, proxyOK, caCheck.OK, settingsEnv)

	terminalCheck := doctorCheck{Name: "terminal", OK: true, Detail: "browser terminal access from the hub is off (crucible terminal on to allow)"}
	if cfg.TerminalEnabled() {
		terminalCheck.Detail = "browser terminal access from the hub is on"
	}

	noteCheck := doctorCheck{
		Name:   "note",
		OK:     true,
		Detail: "Claude Code sessions started before the last route change keep their old route until they restart",
	}

	recordingCheck := doctorRecordingCheck(ctx, deps, cfg, routeMode)

	return []doctorCheck{unitCheck, caCheck, nodeCACheck, relayCheck, proxyCheck, routeCheck, conflictsCheck, remoteCheck, terminalCheck, noteCheck, hubCheck, pairingCheck, recordingCheck, directCheck}
}

// doctorRecordingCheck asks the local relay whether the hub gateway would
// record model calls from this machine. The relay's legacy /anthropic path is
// used in both proxy and base-URL modes: it goes through the same token-adding
// code as a recorded call and works without a CONNECT/TLS round trip.
func doctorRecordingCheck(ctx context.Context, deps doctorDeps, cfg clientcfg.Config, routeMode string) doctorCheck {
	check := doctorCheck{Name: "recording"}
	if routeMode == "off" {
		check.OK = true
		check.Detail = "routing is off; model calls are not recorded"
		return check
	}
	if cfg.RelayPort == 0 || cfg.Gateway == "" {
		check.Detail = "the local relay is not configured"
		check.Fix = "crucible init client"
		return check
	}

	relayBase := fmt.Sprintf("http://127.0.0.1:%d", cfg.RelayPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, relayBase+relay.RecordingPath, nil)
	if err != nil {
		check.Detail = "hub unreachable: could not build the recording check"
		check.Fix = "check the hub and the gateway address"
		return check
	}
	resp, err := deps.HTTP.Do(req)
	if err != nil {
		check.Detail = "hub unreachable: " + err.Error()
		check.Fix = "check the hub and the gateway address"
		return check
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		check.Detail = "hub unreachable: could not read the recording check reply"
		check.Fix = "check the hub and the gateway address"
		return check
	}
	if resp.StatusCode != http.StatusOK {
		check.Detail = fmt.Sprintf("hub unreachable: HTTP %d", resp.StatusCode)
		check.Fix = "check the hub and the gateway address"
		return check
	}
	var reply struct {
		Recording bool   `json:"recording"`
		Cause     string `json:"cause"`
		Machine   string `json:"machine"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		check.Detail = "hub unreachable: the gateway gave an invalid recording reply"
		check.Fix = "check the hub and the gateway address"
		return check
	}
	if reply.Recording {
		check.OK = true
		machine := reply.Machine
		if machine == "" {
			machine = "unknown"
		}
		check.Detail = "model calls are recorded on the hub as " + machine
		return check
	}
	cause := reply.Cause
	if cause == "" {
		cause = "unknown"
	}
	check.Detail = "model calls are not recorded: " + cause
	switch cause {
	case gw.RecordingCauseMissingToken:
		check.Fix = "restart the crucible service (`systemctl --user restart crucible.service`), and update it if the hub was updated"
	case gw.RecordingCauseInvalidToken, gw.RecordingCauseRevoked, gw.RecordingCauseInternalToken:
		check.Fix = "run `crucible pair --force`"
	case gw.RecordingCauseLookupError:
		check.Fix = "check the hub gateway and its database connection"
	default:
		check.Fix = "check the hub gateway logs"
	}
	return check
}

// claudeSettingsEnv reads env values from Claude Code's settings file. A
// missing file is an empty env with no error.
func claudeSettingsEnv(path string) (map[string]string, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- configured Claude Code settings path.
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read Claude Code settings %s: %w", path, err)
	}
	var doc claudeSettingsDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse Claude Code settings %s as JSON", path)
	}
	out := make(map[string]string, len(doc.Env))
	for k, v := range doc.Env {
		switch value := v.(type) {
		case string:
			out[k] = value
		case nil:
		default:
			out[k] = fmt.Sprint(value)
		}
	}
	return out, nil
}

func doctorCACheck(env harness.Env, now time.Time) doctorCheck {
	check := doctorCheck{Name: "ca"}
	dir := caDirFor(env)
	ca, err := relay.LoadCA(dir)
	switch {
	case errors.Is(err, relay.ErrCANotFound):
		check.Detail = "no crucible CA found"
		check.Fix = "crucible route claude on"
		return check
	case err != nil:
		check.Detail = err.Error()
		check.Fix = "crucible route claude off --remove-ca, then crucible route claude on"
		return check
	}

	keyPath := relay.CAKeyPath(dir)
	keyInfo, keyErr := os.Lstat(keyPath)
	if keyErr != nil {
		check.Detail = "cannot inspect the CA key: " + keyErr.Error()
		check.Fix = "crucible route claude off --remove-ca, then crucible route claude on"
		return check
	}
	if keyInfo.Mode()&os.ModeSymlink != 0 || !keyInfo.Mode().IsRegular() {
		check.Detail = "the CA key is not a regular file (symlink or special file)"
		check.Fix = "crucible route claude off --remove-ca, then crucible route claude on"
		return check
	}
	if perm := keyInfo.Mode().Perm(); perm != 0o600 {
		check.Detail = fmt.Sprintf("the CA key mode is %04o, want 0600", perm)
		check.Fix = "chmod 600 " + keyPath
		return check
	}
	if !fileOwnerIsCurrentUser(keyInfo) {
		check.Detail = "the CA key is not owned by the current user"
		check.Fix = "crucible route claude off --remove-ca, then crucible route claude on"
		return check
	}

	certPath := relay.CACertPath(dir)
	certInfo, certErr := os.Lstat(certPath)
	if certErr != nil {
		check.Detail = "cannot inspect the CA certificate: " + certErr.Error()
		check.Fix = "crucible route claude off --remove-ca, then crucible route claude on"
		return check
	}
	if certInfo.Mode()&os.ModeSymlink != 0 || !certInfo.Mode().IsRegular() {
		check.Detail = "the CA certificate is not a readable regular file"
		check.Fix = "crucible route claude off --remove-ca, then crucible route claude on"
		return check
	}
	if _, readErr := os.ReadFile(certPath); readErr != nil { // #nosec G304 -- configured CA path.
		check.Detail = "the CA certificate is not readable: " + readErr.Error()
		check.Fix = "chmod 644 " + certPath
		return check
	}

	if err := checkCACertExact(ca.Cert()); err != nil {
		check.Detail = "the CA constraints are wrong: " + err.Error()
		check.Fix = "crucible route claude off --remove-ca, then crucible route claude on"
		return check
	}

	if ca.Expired(now) {
		check.Detail = "the CA expired at " + ca.ExpiresAt().UTC().Format(time.RFC3339)
		check.Fix = "crucible route claude off --remove-ca, then crucible route claude on"
		return check
	}
	remaining := ca.ExpiresAt().Sub(now)
	if remaining <= relay.CAExpiryWarning {
		days := int(remaining / (24 * time.Hour))
		check.OK = true
		check.Detail = fmt.Sprintf("valid until %s (warning: expires in %d days, less than 30 days; renew the CA before it expires)",
			ca.ExpiresAt().UTC().Format(time.RFC3339), days)
		return check
	}
	check.OK = true
	check.Detail = "valid until " + ca.ExpiresAt().UTC().Format(time.RFC3339) + " (constrained to api.anthropic.com)"
	return check
}

func checkCACertExact(cert *x509.Certificate) error {
	if cert == nil {
		return errors.New("missing certificate")
	}
	if !cert.PermittedDNSDomainsCritical {
		return errors.New("name constraints must be critical")
	}
	if len(cert.PermittedDNSDomains) != 1 || cert.PermittedDNSDomains[0] != relay.PermittedCAHost {
		return fmt.Errorf("permitted DNS must be exactly [%s], got %v", relay.PermittedCAHost, cert.PermittedDNSDomains)
	}
	if len(cert.ExcludedDNSDomains) != 0 || len(cert.PermittedIPRanges) != 0 ||
		len(cert.ExcludedEmailAddresses) != 0 || len(cert.PermittedEmailAddresses) != 0 ||
		len(cert.ExcludedURIDomains) != 0 || len(cert.PermittedURIDomains) != 0 {
		return errors.New("unexpected extra name constraints")
	}
	if len(cert.ExcludedIPRanges) != 2 {
		return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
	}
	seenV4, seenV6 := false, false
	for _, n := range cert.ExcludedIPRanges {
		if n == nil {
			return errors.New("excluded IP ranges contain a nil entry")
		}
		ones, bits := n.Mask.Size()
		if ones != 0 || !n.IP.IsUnspecified() {
			return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
		}
		switch bits {
		case 32:
			if seenV4 {
				return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
			}
			seenV4 = true
		case 128:
			if seenV6 {
				return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
			}
			seenV6 = true
		default:
			return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
		}
	}
	if !seenV4 || !seenV6 {
		return errors.New("excluded IP ranges must be exactly 0.0.0.0/0 and ::/0")
	}
	if cert.MaxPathLen != 0 || !cert.MaxPathLenZero {
		return errors.New("pathLenConstraint must be explicitly 0")
	}
	return nil
}

func doctorNodeCACheck(settingsEnv map[string]string, settingsErr error, routeMode string) doctorCheck {
	check := doctorCheck{Name: "node ca"}
	if settingsErr != nil {
		check.Detail = settingsErr.Error()
		check.Fix = "fix ~/.claude/settings.json"
		return check
	}
	caPath := ""
	if settingsEnv != nil {
		caPath = strings.TrimSpace(settingsEnv[harness.NodeExtraCAKey])
	}
	if caPath == "" {
		if routeMode == "off" {
			check.OK = true
			check.Detail = "NODE_EXTRA_CA_CERTS is not set (routing is off)"
			return check
		}
		check.Detail = "NODE_EXTRA_CA_CERTS is not set in Claude Code settings"
		check.Fix = "crucible route claude on"
		return check
	}
	if !filepath.IsAbs(caPath) {
		check.Detail = "NODE_EXTRA_CA_CERTS is not an absolute path: " + caPath
		check.Fix = "crucible route claude on"
		return check
	}
	if _, err := os.ReadFile(caPath); err != nil { // #nosec G304 -- path comes from Claude Code settings.
		check.Detail = "NODE_EXTRA_CA_CERTS is not readable: " + err.Error()
		check.Fix = "crucible route claude on"
		return check
	}
	check.OK = true
	check.Detail = "NODE_EXTRA_CA_CERTS is an absolute, readable path (" + caPath + ")"
	return check
}

func doctorRemoteControlCheck(routeMode string, proxyOK, caOK bool, settingsEnv map[string]string) doctorCheck {
	check := doctorCheck{Name: "remote control"}
	baseURL := ""
	if settingsEnv != nil {
		baseURL = strings.TrimSpace(settingsEnv[harness.BaseURLKey])
	}
	if baseURL != "" {
		if isCrucibleRelayBaseURL(baseURL) {
			check.Detail = "Remote Control is unavailable: ANTHROPIC_BASE_URL points at the old crucible base-URL relay"
			check.Fix = "crucible route claude on"
			return check
		}
		check.Detail = "Remote Control is unavailable: ANTHROPIC_BASE_URL points to a foreign address"
		check.Fix = "remove ANTHROPIC_BASE_URL from ~/.claude/settings.json"
		return check
	}
	var disables []string
	for _, key := range []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "CLAUDE_CODE_DISABLE_FEATURE_FLAGS"} {
		if settingsEnv != nil && strings.TrimSpace(settingsEnv[key]) != "" {
			disables = append(disables, key)
		}
	}
	if len(disables) > 0 {
		check.Detail = strings.Join(disables, " and ") + " in settings env may disable Remote Control"
		check.Fix = "unset " + strings.Join(disables, " and ") + " in ~/.claude/settings.json"
		return check
	}
	switch routeMode {
	case "off":
		check.OK = true
		check.Detail = "possible (Claude Code talks to Anthropic directly; run crucible route claude on to record model calls)"
	case "proxy":
		if proxyOK && caOK {
			check.OK = true
			check.Detail = "possible (proxy mode keeps the default api.anthropic.com endpoint)"
		} else {
			check.Detail = "not possible: proxy mode needs a working intercepting relay and a valid CA"
			check.Fix = "crucible route claude on"
		}
	case "conflict":
		check.Detail = "not possible: the Claude Code route settings conflict"
		check.Fix = "crucible route claude on"
	default:
		check.Detail = "not possible: route mode is unknown"
		check.Fix = "crucible route claude on"
	}
	return check
}

type claudeSettingsDoc struct {
	Env map[string]any `json:"env"`
}

// doctorRouteCheck inspects Claude Code's settings env and reports whether the
// proxy route, legacy base-URL route or off state is configured.
func doctorRouteCheck(env harness.Env, cfg clientcfg.Config) (doctorCheck, string) {
	check := doctorCheck{Name: "route"}
	path := filepath.Join(env.Home, ".claude", "settings.json")
	data, err := os.ReadFile(path) // #nosec G304 -- configured Claude Code settings path.
	if errors.Is(err, os.ErrNotExist) {
		check.OK = true
		check.Detail = "off (no Claude Code settings file)"
		return check, "off"
	}
	if err != nil {
		check.Detail = "cannot read Claude Code settings: " + err.Error()
		check.Fix = "check ~/.claude/settings.json"
		return check, "conflict"
	}
	var doc claudeSettingsDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		check.Detail = "Claude Code settings are not valid JSON"
		check.Fix = "fix ~/.claude/settings.json"
		return check, "conflict"
	}
	get := func(key string) string {
		v, _ := doc.Env[key].(string)
		return v
	}
	httpsProxy := get(harness.HTTPSProxyKey)
	nodeCA := get(harness.NodeExtraCAKey)
	noProxy := get(harness.NoProxyKey)
	baseURL := get(harness.BaseURLKey)

	if httpsProxy == "" && nodeCA == "" && noProxy == "" && baseURL == "" {
		check.OK = true
		check.Detail = "off (Claude Code calls Anthropic directly)"
		return check, "off"
	}
	if (httpsProxy != "" || nodeCA != "") && baseURL != "" {
		check.Detail = "both the proxy route and ANTHROPIC_BASE_URL are set"
		check.Fix = "crucible route claude on"
		return check, "conflict"
	}
	if httpsProxy != "" || nodeCA != "" {
		expectedProxy := proxyURLFor(cfg.RelayPort)
		expectedCA := caCertPathFor(env)
		if cfg.RelayPort == 0 {
			check.Detail = "proxy settings are present but the relay port is not configured"
			check.Fix = "crucible init client"
			return check, "conflict"
		}
		if httpsProxy != expectedProxy || nodeCA != expectedCA || !noProxyCoversLoopback(noProxy) || !filepath.IsAbs(nodeCA) {
			check.Detail = "proxy settings do not match the configured relay or CA path"
			check.Fix = "crucible route claude on"
			return check, "conflict"
		}
		check.OK = true
		check.Detail = "proxy mode (HTTPS_PROXY=" + expectedProxy + ", NODE_EXTRA_CA_CERTS=" + expectedCA + ")"
		return check, "proxy"
	}
	if baseURL != "" {
		if isCrucibleRelayBaseURL(baseURL) {
			check.OK = true
			check.Detail = "legacy base-URL mode (old base URL); run `crucible route claude on` to switch to the proxy route (keeps Remote Control)"
			return check, "base-url"
		}
		check.Detail = "ANTHROPIC_BASE_URL points to " + baseURL + ", not the crucible relay"
		check.Fix = "remove ANTHROPIC_BASE_URL from ~/.claude/settings.json"
		return check, "conflict"
	}
	check.OK = true
	check.Detail = "off (Claude Code calls Anthropic directly)"
	return check, "off"
}

func noProxyCoversLoopback(value string) bool {
	hasLocalhost, hasV4, hasV6 := false, false, false
	for _, entry := range strings.Split(value, ",") {
		switch strings.TrimSpace(entry) {
		case "localhost":
			hasLocalhost = true
		case "127.0.0.1":
			hasV4 = true
		case "::1", "[::1]":
			hasV6 = true
		}
	}
	return hasLocalhost && hasV4 && hasV6
}

func isCrucibleRelayBaseURL(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	if host == "" || u.Port() == "" {
		return false
	}
	if !strings.EqualFold(host, "localhost") {
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return strings.TrimRight(u.Path, "/") == "/anthropic"
}

// checkURL reports nil only when the endpoint answers with 200.
func checkURL(ctx context.Context, client *http.Client, method, url string) error {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
