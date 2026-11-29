package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/service"
	"github.com/avislash/crucible/internal/session"
)

const (
	// serviceConnectTimeout bounds connecting to the local service.
	serviceConnectTimeout = 2 * time.Second
	// serviceResponseTimeout bounds the start request and its response. It is
	// longer than the service's own holder-ready budget.
	serviceResponseTimeout = 10 * time.Second
	// maxResponseSize bounds the service response we read.
	maxResponseSize = 1 << 20
)

var errServiceUnreachable = errors.New("service unreachable")

// newRunCommand returns the run subcommand.
func newRunCommand(errOut io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:                "run <harness> [args...]",
		Short:              "Run a harness, hosted when the terminal is interactive",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Flag parsing is disabled so harness arguments pass through
			// untouched, which means cobra cannot handle its help flag for us.
			if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
				return cmd.Help()
			}
			if len(args) == 0 {
				return errors.New("run: no harness given")
			}

			harness := args[0]
			if shouldPassThrough(harness, args[1:], isTerminal(os.Stdin), isTerminal(os.Stdout)) {
				return execHarness(harness, args, errOut)
			}

			// Resolve the harness before contacting the service: a typo must
			// not start a holder that immediately dies. argv stays unchanged,
			// so argv[0] is still what the user typed. Match a shell: a file
			// that exists but cannot be executed is 126, not found is 127.
			if _, err := exec.LookPath(harness); err != nil {
				if errors.Is(err, fs.ErrPermission) {
					_, _ = fmt.Fprintf(errOut, "crucible: %s: permission denied\n", sanitize(harness))
					return &ExitError{Code: 126}
				}
				_, _ = fmt.Fprintf(errOut, "crucible: %s: command not found\n", sanitize(harness))
				return &ExitError{Code: 127}
			}

			// Until the holder has received the view's hello it has not started
			// the harness, so any failure before that point is safe to fall
			// back from: run the harness directly instead.
			fallback := func(reason error) error {
				_, _ = fmt.Fprintf(errOut, "crucible: %s; starting %s without hosting\n",
					sanitize(reason.Error()), sanitize(harness))
				return execHarness(harness, args, errOut)
			}

			runtimeDir, err := session.RuntimeDir()
			if err != nil {
				// An unusable runtime folder is like an unreachable service:
				// hosting is impossible, but running the harness directly still
				// works, so never fail here.
				return fallback(err)
			}
			dir, err := os.Getwd()
			if err != nil {
				return fallback(err)
			}
			// JSON replaces invalid UTF-8, which would silently change the
			// command, environment or folder. Run the harness directly instead.
			if err := checkUTF8(args, os.Environ(), dir); err != nil {
				return fallback(err)
			}

			resp, err := startHostedSession(service.SocketPath(runtimeDir), dir, args, terminalSize())
			if err != nil {
				if errors.Is(err, errServiceUnreachable) {
					return fallback(errors.New("service not running"))
				}
				return fallback(err)
			}

			code, err := attachTerminal(cmd.Context(), resp.Socket, resp.Name, errOut)
			if err != nil {
				// Failures before the hello reaches the holder mean the harness
				// cannot have started, so running it directly is safe.
				if errors.Is(err, session.ErrConnect) ||
					errors.Is(err, session.ErrBeforeHello) ||
					errors.Is(err, errBeforeHello) {
					return fallback(err)
				}
				return err
			}
			if code != 0 {
				return &ExitError{Code: code}
			}
			return nil
		},
	}
	return cmd
}

// checkUTF8 reports the first argument, environment entry or folder that is
// not valid UTF-8. Such a value cannot survive JSON encoding, so run must take
// the pass-through path rather than corrupt it.
func checkUTF8(argv, env []string, dir string) error {
	for i, arg := range argv {
		if !utf8.ValidString(arg) {
			return fmt.Errorf("argument %d is not valid UTF-8", i+1)
		}
	}
	for _, kv := range env {
		if !utf8.ValidString(kv) {
			return errors.New("the environment is not valid UTF-8")
		}
	}
	if !utf8.ValidString(dir) {
		return errors.New("the working folder is not valid UTF-8")
	}
	return nil
}

// shouldPassThrough reports whether run must execute the harness directly
// rather than hosting it. Hosting needs a terminal on both ends; Claude's
// print mode reads its answer from stdout, so it must not go through a PTY.
func shouldPassThrough(harness string, args []string, stdinTTY, stdoutTTY bool) bool {
	if !stdinTTY || !stdoutTTY {
		return true
	}
	if filepath.Base(harness) != "claude" {
		return false
	}
	for _, arg := range args {
		if arg == "-p" || arg == "--print" {
			return true
		}
	}
	return false
}

// execHarness replaces this process with the harness, preserving argv and the
// environment byte for byte. If the exec itself fails, it reports the reason
// and returns exit code 126, as a shell does.
func execHarness(harness string, argv []string, errOut io.Writer) error {
	path, err := exec.LookPath(harness)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			_, _ = fmt.Fprintf(errOut, "crucible: %s: permission denied\n", sanitize(harness))
			return &ExitError{Code: 126}
		}
		_, _ = fmt.Fprintf(errOut, "crucible: %s: command not found\n", sanitize(harness))
		return &ExitError{Code: 127}
	}
	// On success syscall.Exec does not return.
	// #nosec G204 -- path is the harness resolved through exec.LookPath.
	if err := syscall.Exec(path, argv, os.Environ()); err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %s: %v\n", sanitize(harness), err)
		return &ExitError{Code: 126}
	}
	return nil
}

// startHostedSession asks the service to start a session. A failure to connect
// is reported as errServiceUnreachable so the caller can say so. Every other
// error is returned as is; the caller falls back to running the harness
// directly, which is safe because the holder starts the harness only after the
// view's hello and no hello has been sent when this returns an error.
func startHostedSession(sockPath, dir string, argv []string, size session.Size) (service.Response, error) {
	umask := readUmask()
	req := service.Request{
		Op:    "start",
		Argv:  argv,
		Dir:   dir,
		Env:   os.Environ(),
		Cols:  size.Cols,
		Rows:  size.Rows,
		Umask: &umask,
	}
	data, err := json.Marshal(req)
	if err != nil {
		return service.Response{}, fmt.Errorf("encode start request: %w", err)
	}
	if len(data) > service.MaxRequestSize {
		return service.Response{}, fmt.Errorf("start request is %d bytes, over the %d-byte limit",
			len(data), service.MaxRequestSize)
	}

	dialCtx, cancel := context.WithTimeout(context.Background(), serviceConnectTimeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "unix", sockPath)
	if err != nil {
		return service.Response{}, fmt.Errorf("%w: %w", errServiceUnreachable, err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(time.Now().Add(serviceResponseTimeout)); err != nil {
		return service.Response{}, fmt.Errorf("set service deadline: %w", err)
	}
	if err := writeAll(conn, append(data, '\n')); err != nil {
		return service.Response{}, fmt.Errorf("write start request: %w", err)
	}

	var resp service.Response
	if err := json.NewDecoder(bufio.NewReader(io.LimitReader(conn, maxResponseSize))).Decode(&resp); err != nil {
		return service.Response{}, fmt.Errorf("read service response: %w", err)
	}
	if resp.Error != "" {
		return service.Response{}, errors.New(resp.Error)
	}
	if resp.ID == "" || resp.Socket == "" {
		return service.Response{}, errors.New("service returned an incomplete response")
	}
	return resp, nil
}

// readUmask returns the process umask, restoring it immediately. The service
// needs it so a hosted harness gets the same umask as a directly run one.
func readUmask() int {
	mask := syscall.Umask(0)
	_ = syscall.Umask(mask)
	return mask
}

// writeAll writes all of p to w, retrying short writes.
func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}
