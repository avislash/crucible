package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/avislash/crucible/internal/hubsetup"
	"github.com/avislash/crucible/internal/server/hubkey"
	"github.com/avislash/crucible/internal/setup"
	"github.com/avislash/crucible/internal/version"
)

const (
	// defaultAdminUsername is the UI login's default username.
	defaultAdminUsername = "admin"
	// minAdminPasswordLength is the shortest admin password accepted.
	minAdminPasswordLength = 12
)

// bindAddressHelp is shown with the bind-address question.
const bindAddressHelp = "The hub serves plain HTTP: bind 127.0.0.1 for this machine only, or put a TLS front end or NetBird in front before binding a LAN address."

// nonLoopbackBindWarning states plainly what publishing a non-loopback bind
// address exposes.
func nonLoopbackBindWarning(bind string) string {
	return fmt.Sprintf("Warning: binding %s exposes the hub on the network; put a TLS front end or NetBird in front; the hub serves plain HTTP.", bind)
}

// initServerOptions are the flags of `crucible init server`.
type initServerOptions struct {
	HubFolder string
	NoStart   bool
	BuildRepo string
	Yes       bool
}

// initServerDeps supplies everything the command touches outside its own
// files: Docker, HTTP health checks, stdin, the clock, the user and the home
// folder. Tests replace them with fakes and temporary folders.
type initServerDeps struct {
	Docker        hubsetup.Docker
	Health        hubsetup.HealthChecker
	In            io.Reader
	Out           io.Writer
	Now           func() time.Time
	UID           int
	GID           int
	HomeDir       func() (string, error)
	HealthTimeout time.Duration
}

// defaultInitServerDeps returns the real environment. It is called when the
// command runs, not when the command tree is built, so --help never touches
// Docker or the home folder.
func defaultInitServerDeps(out, errOut io.Writer, in io.Reader) initServerDeps {
	return initServerDeps{
		Docker:        hubsetup.DockerCLI{Log: errOut},
		Health:        hubsetup.HTTPHealth{},
		In:            in,
		Out:           out,
		Now:           func() time.Time { return time.Now().UTC() },
		UID:           os.Getuid(),
		GID:           os.Getgid(),
		HomeDir:       os.UserHomeDir,
		HealthTimeout: 90 * time.Second,
	}
}

// newInitCommand returns the `crucible init` command tree.
func newInitCommand(errOut io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "init",
		Short:         "Set up this machine's crucible role",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newInitServerCommand(errOut))
	cmd.AddCommand(newInitClientCommand(errOut))
	return cmd
}

// newInitServerCommand installs and starts the hub stack.
func newInitServerCommand(errOut io.Writer) *cobra.Command {
	return buildInitServerCommand(func(cmd *cobra.Command) initServerDeps {
		return defaultInitServerDeps(cmd.OutOrStdout(), errOut, cmd.InOrStdin())
	})
}

// buildInitServerCommand builds the command with an injectable dependency
// supplier. Tests call it directly with fakes.
func buildInitServerCommand(deps func(*cobra.Command) initServerDeps) *cobra.Command {
	var opts initServerOptions
	cmd := &cobra.Command{
		Use:           "server",
		Short:         "Install and start the hub stack",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runInitServer(cmd.Context(), deps(cmd), opts)
		},
	}
	cmd.Flags().StringVar(&opts.HubFolder, "hub", "", "hub folder (default ~/.crucible/hub)")
	cmd.Flags().BoolVar(&opts.NoStart, "no-start", false, "write the files without starting the stack")
	cmd.Flags().StringVar(&opts.BuildRepo, "build", "", "build the hub image from this source checkout before starting")
	cmd.Flags().BoolVar(&opts.Yes, "yes", false,
		"use the saved answers and apply changes without asking (the admin password is still asked for when not set)")
	return cmd
}

// runInitServer asks the setup questions, writes the hub folder's files,
// creates the secrets and, unless told not to, starts and checks the stack.
func runInitServer(ctx context.Context, deps initServerDeps, opts initServerOptions) (retErr error) {
	home, err := deps.HomeDir()
	if err != nil {
		return fmt.Errorf("find home folder: %w", err)
	}
	// --build is validated before any prompt or write so a typo cannot leave
	// generated files and secrets behind.
	buildRepo, err := resolveBuildSource(strings.TrimSpace(opts.BuildRepo), home)
	if err != nil {
		return err
	}
	filesReady := false
	defer func() {
		if retErr != nil && filesReady {
			_, _ = fmt.Fprintln(deps.Out,
				"The hub is only partly set up; rerun crucible init server to finish it (your answers, key and database password are kept).")
		}
	}()
	p := newPrompter(deps.In, deps.Out)

	hubFolder := strings.TrimSpace(opts.HubFolder)
	if hubFolder == "" {
		hubFolder = filepath.Join(home, ".crucible", "hub")
		if !opts.Yes {
			hubFolder, err = p.ask("Hub folder", hubFolder)
			if err != nil {
				return err
			}
		}
	}
	hubFolder = filepath.Clean(expandHome(hubFolder, home))
	if !filepath.IsAbs(hubFolder) {
		return fmt.Errorf("hub folder %q must be an absolute path", hubFolder)
	}

	answersPath := hubsetup.AnswersPath(hubFolder)
	answers, found, err := hubsetup.LoadAnswers(answersPath)
	if err != nil {
		return err
	}
	if !found {
		answers = hubsetup.DefaultAnswers(home)
	}
	answers.HubFolder = hubFolder
	if answers.HubID == "" {
		answers.HubID, err = hubsetup.NewHubID()
		if err != nil {
			return err
		}
	}

	// The Compose project and its Postgres volume have fixed names, so a
	// second install in another folder would silently reuse this machine's
	// existing database. Before starting (and before writing anything), refuse
	// when the resources found are not labelled as this folder's and id's.
	// --no-start only writes files, so it needs no Docker access.
	if !opts.NoStart {
		if err := hubsetup.CheckOwnership(ctx, deps.Docker, hubFolder, answers.HubID); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(hubFolder, 0o700); err != nil {
		return fmt.Errorf("create hub folder %s: %w", hubFolder, err)
	}
	if err := os.Chmod(hubFolder, 0o700); err != nil { //nolint:gosec // this is a folder; 0700 is its private mode.
		return fmt.Errorf("set mode on hub folder %s: %w", hubFolder, err)
	}

	if !opts.Yes {
		answers.Address, err = p.ask("Address clients use to reach it", answers.Address)
		if err != nil {
			return err
		}
		if strings.TrimSpace(answers.Address) == "" {
			answers.Address = hubsetup.DefaultAddress
		}

		_, _ = fmt.Fprintf(deps.Out, "  %s\n", bindAddressHelp)
		bindInput, err := p.ask("Bind published ports to", answers.BindAddress)
		if err != nil {
			return err
		}
		bind, loopback, err := hubsetup.NormalizeBindAddress(bindInput)
		if err != nil {
			return err
		}
		if !loopback {
			_, _ = fmt.Fprintln(deps.Out, nonLoopbackBindWarning(bind))
			question := fmt.Sprintf("This exposes the hub on %s. Continue? [y/N] ", bind)
			if !p.confirm(question, false) {
				return errors.New("aborted: a non-loopback bind address was not confirmed")
			}
		}
		answers.BindAddress = bind

		answers.RetentionDays, err = p.askInt("Keep full inputs/outputs for (days)", answers.RetentionDays)
		if err != nil {
			return err
		}
	} else {
		bind, loopback, err := hubsetup.NormalizeBindAddress(answers.BindAddress)
		if err != nil {
			return err
		}
		answers.BindAddress = bind
		if !loopback {
			_, _ = fmt.Fprintln(deps.Out, nonLoopbackBindWarning(bind))
		}
		if answers.RetentionDays <= 0 {
			answers.RetentionDays = hubsetup.DefaultRetentionDays
		}
	}

	// The admin login is asked for here, but set only after the API is
	// healthy. The password is held in memory and passed to the container on
	// stdin; it is never written to a file, an argument or the environment.
	adminUsername := strings.TrimSpace(answers.AdminUser)
	adminPassword := ""
	if !opts.NoStart {
		switch {
		case adminUsername != "":
			_, _ = fmt.Fprintf(deps.Out, "✓ Admin login set (%s)\n", adminUsername)
			if !opts.Yes && p.confirm("Change the admin login? [y/N] ", false) {
				adminUsername, err = p.ask("Admin username", adminUsername)
				if err != nil {
					return err
				}
				adminUsername = strings.TrimSpace(adminUsername)
				if adminUsername == "" {
					return errors.New("admin username is empty")
				}
				adminPassword, err = p.askPasswordTwice("admin password")
				if err != nil {
					return err
				}
			}
		case opts.Yes:
			// --yes can default the username, but a password has no saved
			// answer and cannot be invented: it is still asked for twice.
			adminUsername = defaultAdminUsername
			adminPassword, err = p.askPasswordTwice("admin password")
			if err != nil {
				return err
			}
		default:
			adminUsername, err = p.ask("Admin username", defaultAdminUsername)
			if err != nil {
				return err
			}
			adminUsername = strings.TrimSpace(adminUsername)
			if adminUsername == "" {
				return errors.New("admin username is empty")
			}
			adminPassword, err = p.askPasswordTwice("admin password")
			if err != nil {
				return err
			}
		}
	}

	envPath := hubsetup.EnvPath(hubFolder)
	existingEnvBytes, envExists, err := readOptional(envPath)
	if err != nil {
		return err
	}
	env := hubsetup.ParseEnv(existingEnvBytes)
	env.UID = deps.UID
	env.GID = deps.GID
	env.BindAddress = hubsetup.ComposeBindValue(answers.BindAddress)

	var generated []string
	if env.PostgresPassword == "" {
		env.PostgresPassword, err = hubsetup.NewDatabasePassword()
		if err != nil {
			return err
		}
		generated = append(generated, "database password")
	}

	keyPath := hubsetup.PayloadKeyPath(hubFolder)
	keyExists, err := fileExists(keyPath)
	if err != nil {
		return err
	}
	if keyExists {
		// Never regenerate an existing key: it would make stored payloads
		// unreadable. Refuse an unusable one instead.
		if _, err := hubkey.LoadPayloadKey(keyPath); err != nil {
			return fmt.Errorf("payload key file %s is unusable: %w; fix its permissions or restore it from backup, and do not regenerate it", keyPath, err)
		}
	} else {
		if err := hubkey.WritePayloadKey(keyPath); err != nil {
			return err
		}
		generated = append(generated, "payload encryption key")
	}
	if len(generated) > 0 {
		_, _ = fmt.Fprintf(deps.Out, "✓ Generated %s\n", strings.Join(generated, ", "))
	} else {
		_, _ = fmt.Fprintln(deps.Out, "✓ Database password and payload encryption key already present")
	}

	desiredEnv := hubsetup.RenderEnv(env)
	desiredCompose, err := hubsetup.RenderCompose(version.Version, answers.BindAddress, answers.Address, answers.RetentionDays, hubFolder, answers.HubID)
	if err != nil {
		return err
	}
	desiredAnswers, err := hubsetup.MarshalAnswers(answers)
	if err != nil {
		return err
	}

	composePath := hubsetup.ComposePath(hubFolder)
	existingCompose, composeExists, err := readOptional(composePath)
	if err != nil {
		return err
	}
	existingAnswers, answersExists, err := readOptional(answersPath)
	if err != nil {
		return err
	}

	firstRun := !answersExists
	envChanged := !bytes.Equal(existingEnvBytes, desiredEnv)
	composeChanged := !bytes.Equal(existingCompose, desiredCompose)
	answersChanged := !bytes.Equal(existingAnswers, desiredAnswers)
	filesChanged := envChanged || composeChanged || answersChanged

	var changes []setup.Change
	if envChanged {
		changes = append(changes, setup.Change{
			Path: envPath, Old: oldBytes(existingEnvBytes, envExists), New: desiredEnv, Mode: 0o600,
		})
	}
	if composeChanged {
		changes = append(changes, setup.Change{
			Path: composePath, Old: oldBytes(existingCompose, composeExists), New: desiredCompose, Mode: 0o644,
		})
	}
	if answersChanged {
		changes = append(changes, setup.Change{
			Path: answersPath, Old: oldBytes(existingAnswers, answersExists), New: desiredAnswers, Mode: 0o600,
		})
	}

	if firstRun || filesChanged {
		if !firstRun {
			if _, loopback, err := hubsetup.NormalizeBindAddress(answers.BindAddress); err == nil && !loopback {
				_, _ = fmt.Fprintln(deps.Out, nonLoopbackBindWarning(answers.BindAddress))
			}
			// Show the change first, with every secret masked. The real bytes
			// are only passed to Apply after the user agrees.
			preview := []setup.Change{
				{Path: envPath, Old: hubsetup.MaskEnv(oldBytes(existingEnvBytes, envExists)), New: hubsetup.MaskEnv(desiredEnv)},
				{Path: composePath, Old: oldBytes(existingCompose, composeExists), New: desiredCompose},
				{Path: answersPath, Old: oldBytes(existingAnswers, answersExists), New: desiredAnswers},
			}
			printChanges(deps.Out, preview)
			if !opts.Yes && !p.confirm("Apply? [Y/n] ", true) {
				_, _ = fmt.Fprintln(deps.Out, "Aborted; nothing changed.")
				return nil
			}
		}
		for _, change := range changes {
			if _, err := setup.Apply(change, hubsetup.BackupsPath(hubFolder), deps.now()); err != nil {
				return err
			}
		}
		_, _ = fmt.Fprintln(deps.Out, "✓ Wrote .env, compose.yaml and init-server.json")
	} else {
		_, _ = fmt.Fprintln(deps.Out, "✓ .env, compose.yaml and init-server.json are up to date")
	}
	filesReady = true

	if opts.NoStart {
		_, _ = fmt.Fprintf(deps.Out, "Skipped starting (--no-start). Start it with: cd %s && docker compose up -d\n", hubFolder)
		return nil
	}

	image := hubsetup.ImageName(version.Version)
	built := false
	if buildRepo != "" {
		// --build always rebuilds. An image with this name may exist but be
		// stale, so its presence is not a reason to skip the build.
		if err := deps.Docker.Build(ctx, buildRepo, hubsetup.DockerfilePath, image); err != nil {
			return err
		}
		built = true
		_, _ = fmt.Fprintf(deps.Out, "✓ Built image %s\n", image)
	}

	imagePresent := built
	if !built {
		imagePresent, err = deps.Docker.ImageExists(ctx, image)
		if err != nil {
			return err
		}
	}

	// Compare the image behind the tag with the image the running containers
	// use. A rebuild, or a tag that now points at a different image, means the
	// api and gw containers must be recreated even when no file changed.
	imageChanged := built
	if imagePresent && !built {
		imageID, err := deps.Docker.ImageID(ctx, image)
		if err != nil {
			return err
		}
		for _, service := range []string{"api", "gw"} {
			containerImageID, err := deps.Docker.ContainerImageID(ctx, hubFolder, service)
			if err != nil {
				return err
			}
			// An empty ID means no running container; there is nothing to
			// compare, and the start path below creates it.
			if containerImageID != "" && containerImageID != imageID {
				imageChanged = true
				break
			}
		}
	}

	tokenMissing := env.GatewayToken == ""
	if !firstRun && !filesChanged && !tokenMissing && !built && !imageChanged {
		_, _ = fmt.Fprintln(deps.Out, "✓ Nothing changed; containers were not restarted")
		return nil
	}

	if !imagePresent {
		_, _ = fmt.Fprintf(deps.Out, "The hub image %s is not present locally.\n", image)
		_, _ = fmt.Fprintf(deps.Out, "Build it from a source checkout:\n  %s\n", hubsetup.BuildCommand(version.Version))
		_, _ = fmt.Fprintln(deps.Out, "Then run crucible init server again.")
		return &ExitError{Code: 1}
	}

	if !opts.Yes && !p.confirm("Start it now? [Y/n] ", true) {
		_, _ = fmt.Fprintf(deps.Out, "Skipped starting. Start it with: cd %s && docker compose up -d\n", hubFolder)
		return nil
	}

	// Postgres and the API first: the gateway token is created through the API
	// container once Postgres is reachable.
	if err := deps.Docker.Up(ctx, hubFolder, "postgres", "api"); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(deps.Out, "✓ docker compose up -d")
	apiURL := hubsetup.HealthURL(answers.BindAddress, "8800")
	if err := hubsetup.WaitHealth(ctx, deps.Health, apiURL, deps.HealthTimeout, 500*time.Millisecond); err != nil {
		return fmt.Errorf("api did not become healthy: %w", err)
	}
	_, _ = fmt.Fprintln(deps.Out, "✓ api healthy")

	if adminPassword != "" {
		// The password reaches the container only on stdin. Neither the args
		// nor the returned output are ever printed.
		if _, err := deps.Docker.ExecInput(ctx, hubFolder, "api", []byte(adminPassword+"\n"),
			"crucible", "server", "reset-login", "--username", adminUsername, "--stdin"); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(deps.Out, "✓ Admin login set for %q\n", adminUsername)
		if answers.AdminUser != adminUsername {
			answers.AdminUser = adminUsername
			desiredAnswers, err := hubsetup.MarshalAnswers(answers)
			if err != nil {
				return err
			}
			current, err := os.ReadFile(answersPath) //nolint:gosec // path is the caller's hub folder.
			if err != nil {
				return fmt.Errorf("read %s: %w", answersPath, err)
			}
			change := setup.Change{Path: answersPath, Old: current, New: desiredAnswers, Mode: 0o600}
			if _, err := setup.Apply(change, hubsetup.BackupsPath(hubFolder), deps.now()); err != nil {
				return err
			}
		}
	}

	if env.GatewayToken == "" {
		output, err := deps.Docker.Exec(ctx, hubFolder, "api",
			"crucible", "server", "machine", "add-internal", "gateway")
		if err != nil {
			return err
		}
		token, err := hubsetup.ParseInternalToken(output)
		if err != nil {
			return err
		}
		env.GatewayToken = token
		current, err := os.ReadFile(envPath) //nolint:gosec // path is the caller's hub folder.
		if err != nil {
			return fmt.Errorf("read %s: %w", envPath, err)
		}
		change := setup.Change{Path: envPath, Old: current, New: hubsetup.RenderEnv(env)}
		if _, err := setup.Apply(change, hubsetup.BackupsPath(hubFolder), deps.now()); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(deps.Out, "✓ Created the gateway token")
	}

	// Restarting (recreating) the gateway is what makes it pick up the token
	// from .env.
	if err := deps.Docker.Up(ctx, hubFolder, "gw"); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(deps.Out, "✓ gateway started")
	if built || imageChanged {
		_, _ = fmt.Fprintln(deps.Out, "✓ hub updated to the new image")
	}
	gwURL := hubsetup.HealthURL(answers.BindAddress, "8801")
	if err := hubsetup.WaitHealth(ctx, deps.Health, gwURL, deps.HealthTimeout, 500*time.Millisecond); err != nil {
		return fmt.Errorf("gateway did not become healthy: %w", err)
	}
	_, _ = fmt.Fprintln(deps.Out, "✓ gateway healthy")

	_, _ = fmt.Fprintf(deps.Out,
		"Back up %s: without it stored payloads can't be read.\n", keyPath)
	return nil
}

// resolveBuildSource validates the --build source folder before any prompt or
// file write. It expands a leading "~" or "~/", refuses "~name/..." (which a
// quoted shell does not expand) with a hint to use "~/...", and checks that
// the folder is a crucible checkout with the hub Dockerfile.
func resolveBuildSource(raw, home string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if strings.HasPrefix(raw, "~") && raw != "~" && !strings.HasPrefix(raw, "~/") {
		return "", fmt.Errorf("build source %q starts with ~ followed by a user name, which a quoted shell does not expand; use ~/... instead", raw)
	}
	repoDir := filepath.Clean(expandHome(raw, home))
	if !filepath.IsAbs(repoDir) {
		abs, err := filepath.Abs(repoDir)
		if err != nil {
			return "", fmt.Errorf("resolve build source %s: %w", repoDir, err)
		}
		repoDir = abs
	}

	info, err := os.Stat(repoDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("build source folder %s does not exist", repoDir)
		}
		return "", fmt.Errorf("inspect build source folder %s: %w", repoDir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("build source %s is not a folder", repoDir)
	}
	cmdDir := filepath.Join(repoDir, "cmd", "crucible")
	cmdInfo, cmdErr := os.Stat(cmdDir)
	if cmdErr != nil || !cmdInfo.IsDir() {
		return "", fmt.Errorf("build source %s is not a crucible checkout: missing cmd/crucible", repoDir)
	}
	dockerfile := filepath.Join(repoDir, "deploy", "hub", "Dockerfile")
	dockerfileInfo, dockerfileErr := os.Stat(dockerfile)
	if dockerfileErr != nil || dockerfileInfo.IsDir() {
		return "", fmt.Errorf("build source %s is not a crucible checkout: missing deploy/hub/Dockerfile", repoDir)
	}
	return repoDir, nil
}

// expandHome turns a leading "~" into home. Paths without a leading tilde are
// returned unchanged.
func expandHome(path, home string) string {
	switch {
	case path == "~":
		return home
	case strings.HasPrefix(path, "~/"):
		return filepath.Join(home, strings.TrimPrefix(path, "~/"))
	default:
		return path
	}
}

// prompter reads answers from one buffered reader so a scripted stdin is not
// consumed ahead of the next question. raw is kept so a secret prompt can use
// the terminal's no-echo reader when stdin is a terminal.
type prompter struct {
	raw io.Reader
	in  *bufio.Reader
	out io.Writer
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	return &prompter{raw: in, in: bufio.NewReader(in), out: out}
}

// ask prints a question with its saved/default answer and returns the answer.
func (p *prompter) ask(label, def string) (string, error) {
	if def == "" {
		_, _ = fmt.Fprintf(p.out, "  %s: ", label)
	} else {
		_, _ = fmt.Fprintf(p.out, "  %s [%s]: ", label, def)
	}
	line, err := p.in.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("read answer for %q: %w", label, err)
	}
	answer := strings.TrimSpace(line)
	if answer == "" {
		return def, nil
	}
	return answer, nil
}

// askInt asks for a positive integer, starting at def.
func (p *prompter) askInt(label string, def int) (int, error) {
	answer, err := p.ask(label, strconv.Itoa(def))
	if err != nil {
		return 0, err
	}
	value, err := strconv.Atoi(answer)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive number", label)
	}
	return value, nil
}

// askSecret asks for a secret without echoing it when stdin is a terminal. A
// scripted stdin falls back to reading one line; the value is never echoed
// either way.
func (p *prompter) askSecret(label string) (string, error) {
	_, _ = fmt.Fprintf(p.out, "  %s: ", label)
	if f, ok := p.raw.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		data, err := term.ReadPassword(int(f.Fd()))
		_, _ = fmt.Fprintln(p.out)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", label, err)
		}
		return string(data), nil
	}
	line, err := p.in.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("read %s: %w", label, err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// askPasswordTwice asks for a secret twice and enforces the minimum length.
func (p *prompter) askPasswordTwice(label string) (string, error) {
	first, err := p.askSecret(fmt.Sprintf("New %s (at least %d characters)", label, minAdminPasswordLength))
	if err != nil {
		return "", err
	}
	second, err := p.askSecret("Repeat " + label)
	if err != nil {
		return "", err
	}
	if first != second {
		return "", errors.New("passwords do not match")
	}
	if utf8.RuneCountInString(first) < minAdminPasswordLength {
		return "", fmt.Errorf("password must be at least %d characters", minAdminPasswordLength)
	}
	return first, nil
}

// confirm asks a yes/no question. An empty answer returns defaultYes.
func (p *prompter) confirm(question string, defaultYes bool) bool {
	_, _ = fmt.Fprint(p.out, question)
	line, err := p.in.ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	answer := strings.TrimSpace(line)
	if answer == "" {
		return defaultYes
	}
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

// readOptional reads a file, treating a missing file as absent without error.
func readOptional(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is the caller's hub folder.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	return data, true, nil
}

// fileExists reports whether path exists.
func fileExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	return true, nil
}

// oldBytes returns nil for a file that did not exist, as setup.Change wants.
func oldBytes(data []byte, exists bool) []byte {
	if !exists {
		return nil
	}
	return data
}

// now returns the injected clock, or the current time.
func (d initServerDeps) now() time.Time {
	if d.Now == nil {
		return time.Now().UTC()
	}
	return d.Now()
}
