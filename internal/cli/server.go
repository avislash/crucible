package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/server/api"
	"github.com/avislash/crucible/internal/server/gw"
	"github.com/avislash/crucible/internal/server/hubkey"
	"github.com/avislash/crucible/internal/server/store"
)

const (
	// defaultAPIListen binds the hub API to loopback only by default.
	defaultAPIListen = "127.0.0.1:8800"
	// defaultGWListen binds the Anthropic pass-through to loopback only by
	// default.
	defaultGWListen = "127.0.0.1:8801"
	// shutdownTimeout bounds graceful shutdown after SIGINT or SIGTERM.
	shutdownTimeout = 10 * time.Second
)

// newServerCommand returns the hub server command and its subcommands.
func newServerCommand(errOut io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run hub server processes and manage the hub",
	}
	cmd.AddCommand(
		newServerAPICommand(errOut),
		newServerGWCommand(errOut),
		newServerKeygenCommand(),
		newServerPurgeCommand(),
		newServerCallCommand(),
		newServerPairCommand(),
		newServerMachineCommand(),
		newServerStatusCommand(),
		newServerResetLoginCommand(),
	)
	return cmd
}

// newServerAPICommand runs the hub event API. The database URL comes only from
// CRUCIBLE_DATABASE_URL, never a flag: it holds a password, and flags are
// visible in process listings and shell history.
func newServerAPICommand(errOut io.Writer) *cobra.Command {
	var (
		listen           string
		allowNonLoopback bool
		allowedHosts     []string
		retention        time.Duration
	)
	cmd := &cobra.Command{
		Use:   "api",
		Short: "Run the hub event API",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServerAPI(cmd.Context(), errOut, listen, allowNonLoopback, retention, allowedHosts)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", defaultAPIListen, "address to listen on")
	cmd.Flags().BoolVar(&allowNonLoopback, "allow-non-loopback", false,
		"allow binding a non-loopback address (needed inside a container)")
	cmd.Flags().StringArrayVar(&allowedHosts, "allowed-host", nil,
		"extra Host header value the API accepts besides loopback (repeatable)")
	cmd.Flags().DurationVar(&retention, "retention", api.DefaultPurgeRetention,
		"how long to keep model-call payloads and events")
	return cmd
}

// newServerGWCommand runs the Anthropic pass-through. The upstream is fixed to
// api.anthropic.com in the gw package and has no flag or environment setting.
func newServerGWCommand(errOut io.Writer) *cobra.Command {
	var (
		listen           string
		allowNonLoopback bool
	)
	cmd := &cobra.Command{
		Use:   "gw",
		Short: "Run the Anthropic pass-through gateway",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServerGW(cmd.Context(), errOut, listen, allowNonLoopback)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", defaultGWListen, "address to listen on")
	cmd.Flags().BoolVar(&allowNonLoopback, "allow-non-loopback", false,
		"allow binding a non-loopback address (needed inside a container)")
	return cmd
}

// prepareEventContent installs the event encryption key and converts rows that
// predate event content encryption. Without a usable key it does nothing: the
// loader already logged that plaintext rows remain, and event ingest and replay
// stay disabled.
func prepareEventContent(ctx context.Context, st *store.Postgres, key *hubkey.PayloadKey, log io.Writer) {
	if key == nil {
		return
	}
	st.SetEventKey(key)
	converted, err := st.BackfillEventContent(ctx, key)
	if err != nil {
		_, _ = fmt.Fprintf(log, "api: event content backfill failed: %v\n", err)
		return
	}
	_, _ = fmt.Fprintf(log, "api: event content backfill: converted %d rows\n", converted)
}

// loadAPIEventKey loads the event content key from CRUCIBLE_PAYLOAD_KEY_FILE.
// If the variable is unset or the file is unusable it logs one line (without
// any key bytes) and returns nil, which turns event ingest and replay into 503
// responses so no event is ever stored in plain text.
func loadAPIEventKey(log io.Writer) *hubkey.PayloadKey {
	keyPath := strings.TrimSpace(os.Getenv("CRUCIBLE_PAYLOAD_KEY_FILE"))
	if keyPath == "" {
		_, _ = fmt.Fprintln(log, "api: CRUCIBLE_PAYLOAD_KEY_FILE is not set; event encryption is off and plaintext rows remain")
		return nil
	}
	key, err := hubkey.LoadPayloadKey(keyPath)
	if err != nil {
		_, _ = fmt.Fprintf(log, "api: payload key file refused: %v; event encryption is off and plaintext rows remain\n", err)
		return nil
	}
	return key
}

func runServerAPI(parent context.Context, errOut io.Writer, listen string, allowNonLoopback bool, retention time.Duration, allowedHosts []string) error {
	databaseURL := strings.TrimSpace(os.Getenv("CRUCIBLE_DATABASE_URL"))
	if databaseURL == "" {
		return errors.New("CRUCIBLE_DATABASE_URL is not set")
	}
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return fmt.Errorf("invalid --listen address %q: %w", listen, err)
	}
	if !allowNonLoopback && !isLoopbackListen(listen) {
		return fmt.Errorf("--listen %q is not a loopback address; pass --allow-non-loopback to bind it", listen)
	}

	ctx, stop := signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	st, err := store.Open(ctx, databaseURL, errOut)
	if err != nil {
		return redactDatabaseError(err, databaseURL)
	}
	defer st.Close()

	// Without a usable key the API still serves pairing, login, admin and the
	// terminal relay, but event ingest and replay answer 503 and old plaintext
	// rows stay untouched. One line at start records that state.
	key := loadAPIEventKey(errOut)
	prepareEventContent(ctx, st, key, errOut)

	srv := api.New(api.Config{
		Store:          st,
		Key:            key,
		Log:            errOut,
		PurgeRetention: retention,
		AllowedHosts:   allowedHosts,
	})
	// The hourly payload purge stops when the API shuts down.
	srv.StartPurge(ctx)
	httpServer := api.NewHTTPServer(listen, srv, errOut)

	// Bind before serving so a bad address or a port in use is reported as a
	// startup error rather than a background goroutine failure.
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(ctx, "tcp", listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listen, err)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(ln) }()
	_, _ = fmt.Fprintf(errOut, "api: listening on %s\n", ln.Addr().String())

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down: %w", err)
	}
	// Shutdown makes Serve return ErrServerClosed; wait for it so handlers have
	// finished before the process exits.
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func runServerGW(parent context.Context, errOut io.Writer, listen string, allowNonLoopback bool) error {
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return fmt.Errorf("invalid --listen address %q: %w", listen, err)
	}
	if !allowNonLoopback && !isLoopbackListen(listen) {
		return fmt.Errorf("--listen %q is not a loopback address; pass --allow-non-loopback to bind it", listen)
	}

	ctx, stop := signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Recording needs the gateway's own machine token. Without it the gateway
	// forwards exactly as before and says once that recording is off. The token
	// comes only from the environment so it never appears in a process listing.
	var (
		sink     gw.Sink
		delivery *gw.Delivery
	)
	if token := strings.TrimSpace(os.Getenv("CRUCIBLE_GW_TOKEN")); token == "" {
		_, _ = fmt.Fprintln(errOut, "gw: CRUCIBLE_GW_TOKEN is not set; model-call recording is off")
	} else {
		apiURL := strings.TrimSpace(os.Getenv("CRUCIBLE_API_URL"))
		if apiURL == "" {
			apiURL = gw.DefaultAPIURL
		}
		delivery = gw.NewDelivery(gw.DeliveryConfig{
			APIURL: apiURL,
			Token:  token,
			Log:    errOut,
		})
		sink = delivery
	}
	defer func() {
		if delivery != nil {
			delivery.Close()
		}
	}()

	// Payload storage is optional and independent of event recording: without a
	// key file or database URL the gateway still forwards and records metadata.
	payloads, closePayloads := openGWPayloads(ctx, errOut)
	defer closePayloads()

	// The gateway checks the relay's machine-token header against the hub's
	// machine tokens. Without the database it still forwards every call, but
	// records nothing for lack of a token lookup.
	tokens, closeTokens := openGWTokenLookup(ctx, errOut)
	defer closeTokens()

	handler := gw.New(gw.Config{
		Log:      errOut,
		Sink:     sink,
		Payloads: payloads,
		Tokens:   tokens,
	})
	httpServer := gw.NewHTTPServer(listen, handler, errOut)

	// Bind before serving so a bad address or a port in use is reported as a
	// startup error rather than a background goroutine failure.
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(ctx, "tcp", listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listen, err)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(ln) }()
	_, _ = fmt.Fprintf(errOut, "gw: listening on %s\n", ln.Addr().String())

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	// Stop accepting, then let in-flight streams finish for a bounded time.
	// Shutdown leaves handlers running when its deadline expires, so close the
	// server afterwards to cancel them.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		_ = httpServer.Close()
		_, _ = fmt.Fprintln(errOut, "gw: shutdown wait elapsed; cancelled in-flight requests")
	}
	// Shutdown makes Serve return ErrServerClosed; wait for it so handlers have
	// finished before the process exits.
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// openGWTokenLookup opens the hub store the gateway uses for machine-token
// checks. It returns nil with a no-op close when no database URL is configured
// or the store cannot be opened; forwarding then continues without recording.
// The database URL and its password are never logged.
func openGWTokenLookup(ctx context.Context, errOut io.Writer) (gw.TokenLookup, func()) {
	noop := func() {}
	databaseURL := strings.TrimSpace(os.Getenv("CRUCIBLE_DATABASE_URL"))
	if databaseURL == "" {
		_, _ = fmt.Fprintln(errOut, "gw: CRUCIBLE_DATABASE_URL is not set; machine-token checks are off")
		return nil, noop
	}
	st, err := store.Open(ctx, databaseURL, errOut)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "gw: machine-token store unavailable: %s; recording is off\n",
			redactDatabaseError(err, databaseURL))
		return nil, noop
	}
	return st, st.Close
}

// isLoopbackListen reports whether address binds a loopback interface. An
// empty host (":8800") is all interfaces and is refused; a hostname other than
// "localhost" is not resolved here and therefore needs --allow-non-loopback.
func isLoopbackListen(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// redactDatabaseError removes the database URL and its password from an error
// before it reaches stderr. Database drivers can echo the connection string.
func redactDatabaseError(err error, databaseURL string) error {
	msg := err.Error()
	if databaseURL != "" {
		msg = strings.ReplaceAll(msg, databaseURL, "[database URL]")
		if u, parseErr := url.Parse(databaseURL); parseErr == nil && u.User != nil {
			if password, ok := u.User.Password(); ok && password != "" {
				msg = strings.ReplaceAll(msg, password, "[password]")
			}
		}
	}
	return errors.New(msg)
}
