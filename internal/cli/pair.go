package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/clientcfg"
	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hubsetup"
	"github.com/avislash/crucible/internal/outbox"
	"github.com/avislash/crucible/internal/service"
)

const (
	// defaultPairPollInterval is how often `crucible pair` asks the hub for
	// approval.
	defaultPairPollInterval = 2 * time.Second
	// pairHTTPTimeout bounds one pairing request.
	pairHTTPTimeout = 30 * time.Second
	// pairExpiredMessage is shown when a pending pairing request expires.
	pairExpiredMessage = "The pairing request expired; run the same command again to get a new code (your other settings stay as they are)"
)

// pairNamePattern is the shape the hub accepts for a display name and machine
// hostname.
var pairNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

type pairCreateRequest struct {
	Name    string `json:"name"`
	Machine string `json:"machine"`
}

type pairCreateResponse struct {
	ID        string `json:"id"`
	Code      string `json:"code"`
	Secret    string `json:"secret"`
	ExpiresAt string `json:"expires_at"`
}

type pairPollResponse struct {
	Status string `json:"status"`
	Token  string `json:"token,omitempty"`
	Name   string `json:"name,omitempty"`
}

// pairOptions are the inputs to runPair. Tests call it directly with a short
// poll interval; the CLI uses the shipped default.
type pairOptions struct {
	hub          string
	name         string
	force        bool
	pollInterval time.Duration
	// hubFolder is the hub's folder on the hub machine, when known. The client
	// normally does not know it, and the approval hint then says to run the
	// command in the hub folder.
	hubFolder string
}

// newPairCommand returns the client-side pairing command.
func newPairCommand() *cobra.Command {
	var opts pairOptions
	cmd := &cobra.Command{
		Use:   "pair",
		Short: "Pair this machine with a hub",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			hub := strings.TrimSpace(opts.hub)
			if hub == "" {
				hub = strings.TrimSpace(os.Getenv("CRUCIBLE_HUB"))
			}
			if hub == "" {
				cfg, err := clientcfg.Load()
				if err == nil {
					hub = cfg.Hub
				} else if !errors.Is(err, clientcfg.ErrNotConfigured) {
					return err
				}
			}
			if hub == "" {
				return errors.New("no hub address: pass --hub <url> or set CRUCIBLE_HUB")
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			return runPair(ctx, cmd.OutOrStdout(), pairOptions{
				hub:   hub,
				name:  opts.name,
				force: opts.force,
			})
		},
	}
	cmd.Flags().StringVar(&opts.hub, "hub", "", "hub address, for example http://localhost:8800 (or set CRUCIBLE_HUB)")
	cmd.Flags().StringVar(&opts.name, "name", "", "display name for this machine (default: the short hostname)")
	cmd.Flags().BoolVar(&opts.force, "force", false, "pair again and replace the stored token")
	return cmd
}

// runPair requests pairing, prints the hub-side approval command, polls until
// the request is approved, denied or expired, then stores the token and the
// client settings. It never prints the poll secret or the token.
func runPair(ctx context.Context, out io.Writer, opts pairOptions) error {
	if opts.pollInterval <= 0 {
		opts.pollInterval = defaultPairPollInterval
	}

	hub, _, err := outbox.ParseHubAddress(opts.hub)
	if err != nil {
		return err
	}

	cfg, err := clientcfg.Load()
	if err != nil && !errors.Is(err, clientcfg.ErrNotConfigured) {
		return err
	}
	if err == nil && cfg.Hub == hub && cfg.Name != "" && !opts.force {
		_, err := fmt.Fprintf(out, "Already paired with %s as %q\n", hub, cfg.Name)
		return err
	}

	name := strings.TrimSpace(opts.name)
	if name == "" {
		name = event.Machine()
	}
	machine := event.Machine()
	if !pairNamePattern.MatchString(name) {
		return fmt.Errorf("invalid name %q: use 1-64 letters, digits, dot, underscore or hyphen", name)
	}
	if !pairNamePattern.MatchString(machine) {
		return fmt.Errorf("this machine's hostname %q cannot be paired; pass --name with a supported name", machine)
	}

	created, err := createPairRequest(ctx, hub, name, machine)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(out, "Approve on the hub:  crucible server pair approve %s\n", created.Code)
	_, _ = fmt.Fprintln(out, pairComposeApproveHint(created.Code, opts.hubFolder))
	expiresAt, _ := time.Parse(time.RFC3339, created.ExpiresAt)
	if !expiresAt.IsZero() {
		_, _ = fmt.Fprintf(out, "Code expires at:     %s (local time)\n", expiresAt.Local().Format("2006-01-02 15:04"))
	}
	_, _ = fmt.Fprintln(out, "Waiting for approval...")

	for {
		if ctx.Err() != nil {
			_, _ = fmt.Fprintln(out, "cancelled")
			return nil
		}
		if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
			return errors.New(pairExpiredMessage) //nolint:staticcheck // user-facing sentence begins with a capital letter.
		}

		reply, status, err := pollPairRequest(ctx, hub, created.ID, created.Secret)
		if err != nil {
			if ctx.Err() != nil {
				_, _ = fmt.Fprintln(out, "cancelled")
				return nil
			}
			return err
		}
		switch status {
		case http.StatusNotFound:
			return errors.New(pairExpiredMessage) //nolint:staticcheck // user-facing sentence begins with a capital letter.
		case http.StatusOK:
			switch reply.Status {
			case "pending":
				// Keep waiting.
			case "denied":
				return errors.New("pairing was denied on the hub")
			case "approved":
				return finishPairing(out, hub, name, reply)
			default:
				return fmt.Errorf("hub returned an unknown pairing status %q", reply.Status)
			}
		default:
			return fmt.Errorf("hub returned %s while polling for approval", http.StatusText(status))
		}

		timer := time.NewTimer(opts.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			_, _ = fmt.Fprintln(out, "cancelled")
			return nil
		case <-timer.C:
		}
	}
}

// finishPairing stores the approved token and the client settings, then says
// which store was used. It never prints the token.
//
// It keeps every client.json field it does not own (gateway, relay_port and
// any future settings), changing only hub, name and token_store.
func finishPairing(out io.Writer, hub, requestedName string, reply pairPollResponse) error {
	if reply.Token == "" {
		return errors.New("the hub approved the pairing but returned no token")
	}
	name := reply.Name
	if name == "" {
		name = requestedName
	}

	if _, cfgErr := clientcfg.Load(); cfgErr != nil && !errors.Is(cfgErr, clientcfg.ErrNotConfigured) {
		return fmt.Errorf("read the client settings: %w", cfgErr)
	}

	store, err := clientcfg.SaveToken(hub, reply.Token, true)
	if err != nil {
		return fmt.Errorf("save the machine token: %w", err)
	}
	if err := clientcfg.SavePairing(hub, name, store); err != nil {
		// Do not leave a token behind when the settings could not be saved.
		_ = clientcfg.DeleteTokens(hub)
		return fmt.Errorf("save the client settings: %w", err)
	}

	notifyServiceTokenChanged()

	_, _ = fmt.Fprintf(out, "Paired as %q\n", name)
	switch store {
	case clientcfg.StoreKeychain:
		_, _ = fmt.Fprintln(out, "Machine token saved to the system keychain.")
	case clientcfg.StoreFile:
		path, pathErr := clientcfg.TokenPath()
		if pathErr != nil {
			_, _ = fmt.Fprintln(out, "Machine token saved to the private token file.")
		} else {
			_, _ = fmt.Fprintf(out, "Machine token saved to %s.\n", path)
		}
	}
	return nil
}

// notifyServiceTokenChanged tells a running local service to reload the machine
// token after a re-pair, so held events and the terminal relay reconnect
// without a restart. It is best effort: there may be no service running.
func notifyServiceTokenChanged() {
	runtimeDir := existingRuntimeDir()
	if runtimeDir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = service.NotifyTokenChanged(ctx, runtimeDir)
}

// existingRuntimeDir returns the runtime folder if it already exists, without
// creating it. It mirrors session.RuntimeDir's lookup so tests and machines
// without a running service are left untouched.
func existingRuntimeDir() string {
	uid := strconv.Itoa(os.Geteuid())
	var candidate string
	switch runtime.GOOS {
	case "linux":
		if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
			candidate = filepath.Join(dir, "crucible")
		} else {
			candidate = filepath.Join("/tmp", "crucible-"+uid)
		}
	case "darwin":
		if dir := os.Getenv("TMPDIR"); dir != "" {
			candidate = filepath.Join(dir, "crucible-"+uid)
		} else {
			candidate = filepath.Join("/tmp", "crucible-"+uid)
		}
	default:
		return ""
	}
	info, err := os.Lstat(candidate) // #nosec G703 -- candidate comes from XDG_RUNTIME_DIR/TMPDIR and is only inspected.
	if err != nil || !info.IsDir() {
		return ""
	}
	return candidate
}

// pairComposeApproveHint returns the Compose approval command hint. When the
// hub folder is known it names compose.yaml explicitly so the command works
// from any folder; the client usually does not know it, so otherwise it says
// to run the command in the hub folder.
func pairComposeApproveHint(code, hubFolder string) string {
	hubFolder = strings.TrimSpace(hubFolder)
	if hubFolder == "" {
		return fmt.Sprintf("Compose:             run this in the hub folder: docker compose -f compose.yaml exec api crucible server pair approve %s", code)
	}
	return fmt.Sprintf("Compose:             docker compose -f %s exec api crucible server pair approve %s",
		hubsetup.ComposePath(hubFolder), code)
}

// createPairRequest asks the hub to create a pending pairing request.
func createPairRequest(ctx context.Context, hub, name, machine string) (pairCreateResponse, error) {
	body, err := json.Marshal(pairCreateRequest{Name: name, Machine: machine})
	if err != nil {
		return pairCreateResponse{}, fmt.Errorf("encode the pairing request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hub+"/v1/pair", bytes.NewReader(body))
	if err != nil {
		return pairCreateResponse{}, fmt.Errorf("build the pairing request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := newPairHTTPClient().Do(req)
	if err != nil {
		return pairCreateResponse{}, fmt.Errorf("contact the hub: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return pairCreateResponse{}, fmt.Errorf("read the hub reply: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		return pairCreateResponse{}, fmt.Errorf("hub refused the pairing request: %s", resp.Status)
	}
	var reply pairCreateResponse
	if err := json.Unmarshal(data, &reply); err != nil {
		return pairCreateResponse{}, errors.New("hub returned an invalid pairing reply")
	}
	if reply.ID == "" || reply.Code == "" || reply.Secret == "" {
		return pairCreateResponse{}, errors.New("hub returned an incomplete pairing reply")
	}
	return reply, nil
}

// pollPairRequest asks for the status of one pairing request. The poll secret
// is sent in the Authorization header and is never printed.
func pollPairRequest(ctx context.Context, hub, id, secret string) (pairPollResponse, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hub+"/v1/pair/"+url.PathEscape(id), nil)
	if err != nil {
		return pairPollResponse{}, 0, fmt.Errorf("build the pairing poll: %w", err)
	}
	req.Header.Set("Authorization", "Pair "+secret)

	resp, err := newPairHTTPClient().Do(req)
	if err != nil {
		return pairPollResponse{}, 0, fmt.Errorf("contact the hub: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return pairPollResponse{}, resp.StatusCode, fmt.Errorf("read the hub reply: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return pairPollResponse{}, resp.StatusCode, nil
	}
	var reply pairPollResponse
	if err := json.Unmarshal(data, &reply); err != nil {
		return pairPollResponse{}, resp.StatusCode, errors.New("hub returned an invalid pairing reply")
	}
	return reply, resp.StatusCode, nil
}

func newPairHTTPClient() *http.Client {
	return &http.Client{
		Timeout: pairHTTPTimeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     90 * time.Second,
		},
		// A hub must not redirect the request (and its poll secret) elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// newUnpairCommand returns the client-side unpair command.
func newUnpairCommand(out, errOut io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "unpair",
		Short: "Remove this machine's pairing and stored token",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := clientcfg.Load()
			if errors.Is(err, clientcfg.ErrNotConfigured) || (err == nil && cfg.Hub == "") {
				_, printErr := fmt.Fprintln(out, "This machine is not paired.")
				return printErr
			}
			if err != nil {
				return err
			}

			name := cfg.Name
			hub := cfg.Hub
			if err := clientcfg.DeleteTokens(hub); err != nil {
				_, _ = fmt.Fprintf(errOut, "warning: could not remove every stored token: %v\n", err)
			}

			cfg.Name = ""
			cfg.TokenStore = ""
			if err := clientcfg.Save(cfg); err != nil {
				return err
			}

			_, _ = fmt.Fprintf(out, "Unpaired from %s.\n", hub)
			if name != "" {
				_, _ = fmt.Fprintf(out, "The hub still lists %q until you run on the hub: crucible server machine revoke %s\n", name, name)
			} else {
				_, _ = fmt.Fprintln(out, "The hub still lists the machine until you run on the hub: crucible server machine revoke <name>")
			}
			return nil
		},
	}
}
