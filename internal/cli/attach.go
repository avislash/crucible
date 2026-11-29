package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/avislash/crucible/internal/session"
)

// terminalResetModes undoes the terminal modes a harness may have left set, so
// the shell is usable after the view leaves abnormally. The alternate-screen
// reset is prepended only when the session actually used one, and the kitty
// keyboard pop is appended only when the session left flags pushed.
const terminalResetModes = "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l\x1b[?2004l" +
	"\x1b[?1005l\x1b[?1015l\x1b[?1016l\x1b[?2026l\x1b[?1l\x1b[?7h" +
	"\x1b[>4m\x1b[0m\x1b[?25h"

// terminalResetSequence returns the reset sequence for a session. It starts
// with CAN to abort any string the harness left cut off. The scroll-region
// reset comes after leaving the alternate screen and before the mode resets;
// its save/restore leaves the cursor where the mode resets expect it.
func terminalResetSequence(altMode int, kittyPushed bool) string {
	seq := "\x18"
	switch altMode {
	case 47:
		seq += "\x1b[?47l"
	case 1047:
		seq += "\x1b[?1047l"
	case 1049:
		seq += "\x1b[?1049l"
	}
	seq += "\x1b7\x1b[r\x1b8"
	seq += terminalResetModes
	if kittyPushed {
		seq += "\x1b[<u"
	}
	return seq + "\x1b>"
}

// errBeforeHello marks an attach failure that happened before any hello could
// have reached the holder, so `crucible run` may still run the harness itself.
var errBeforeHello = errors.New("attach failed before hello")

// modeTrackingWriter feeds harness output to a mode tracker before writing it
// to the terminal.
type modeTrackingWriter struct {
	w     io.Writer
	modes *session.OutputModes
}

func (m *modeTrackingWriter) Write(p []byte) (int, error) {
	m.modes.Feed(p)
	return m.w.Write(p)
}

// newAttachCommand returns the attach subcommand.
func newAttachCommand(errOut io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "attach [name]",
		Short: "Attach a terminal to a running session",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
				return errors.New("attach requires an interactive terminal")
			}

			runtimeDir, err := session.RuntimeDir()
			if err != nil {
				return err
			}
			metas, err := session.List(runtimeDir)
			if err != nil {
				return err
			}

			query := ""
			if len(args) == 1 {
				query = args[0]
			}
			meta, err := selectSession(metas, query)
			if err != nil {
				return err
			}
			if err := checkSelfAttach(meta, os.Getenv("CRUCIBLE_SESSION_ID")); err != nil {
				return err
			}

			code, err := attachTerminal(cmd.Context(), session.SocketPath(runtimeDir, meta.ID), meta.Name, errOut)
			if err != nil {
				return err
			}
			if code != 0 {
				return &ExitError{Code: code}
			}
			return nil
		},
	}
}

// selectSession picks the session to attach to. With no query it needs exactly
// one running session. A query is matched by exact name first, then by unique
// ID prefix.
func selectSession(metas []session.Meta, query string) (session.Meta, error) {
	if query == "" {
		switch len(metas) {
		case 0:
			return session.Meta{}, errors.New("no running sessions")
		case 1:
			return metas[0], nil
		default:
			names := make([]string, 0, len(metas))
			for _, meta := range metas {
				names = append(names, sanitize(meta.Name))
			}
			return session.Meta{}, fmt.Errorf("several sessions are running (%s); name one", strings.Join(names, ", "))
		}
	}

	var exact []session.Meta
	for _, meta := range metas {
		if meta.Name == query {
			exact = append(exact, meta)
		}
	}
	switch len(exact) {
	case 1:
		return exact[0], nil
	case 0:
		// Fall through to an ID-prefix match.
	default:
		return session.Meta{}, fmt.Errorf("%q matches several sessions: %s", query, describeSessions(exact))
	}

	var matches []session.Meta
	for _, meta := range metas {
		if strings.HasPrefix(meta.ID, query) {
			matches = append(matches, meta)
		}
	}
	switch len(matches) {
	case 0:
		return session.Meta{}, fmt.Errorf("no session named %q", sanitize(query))
	case 1:
		return matches[0], nil
	default:
		return session.Meta{}, fmt.Errorf("%q matches several sessions: %s", query, describeSessions(matches))
	}
}

// describeSessions lists sessions as name (id), for error messages.
func describeSessions(metas []session.Meta) string {
	parts := make([]string, 0, len(metas))
	for _, meta := range metas {
		parts = append(parts, fmt.Sprintf("%s (%s)", sanitize(meta.Name), meta.ID))
	}
	return strings.Join(parts, ", ")
}

// checkSelfAttach refuses attaching to the session whose harness we are running
// inside.
func checkSelfAttach(meta session.Meta, envSessionID string) error {
	if envSessionID != "" && envSessionID == meta.ID {
		return errors.New("cannot attach to the session you are in")
	}
	return nil
}

// attachTerminal puts the terminal in raw mode, relays it to the holder at
// sockPath, and restores the terminal before returning. It returns the
// harness exit code, or 0 when the view leaves (terminal closed or a signal).
//
// When the view leaves for any reason other than the harness exiting normally,
// terminal modes the harness set are reset before any message is printed. If
// the holder reports a start failure, it is returned as a session.StartError.
func attachTerminal(ctx context.Context, sockPath, name string, errOut io.Writer) (int, error) {
	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return 0, fmt.Errorf("%w: set terminal raw mode: %w", errBeforeHello, err)
	}
	defer func() { _ = term.Restore(fd, oldState) }()

	safeName := sanitize(name)
	modes := session.NewOutputModes()
	restore := func() { _ = term.Restore(fd, oldState) }
	// resetTerminal restores the terminal and undoes any modes the harness may
	// have left set. Callers use it only after the harness has run. It also
	// flushes queued input so key releases and terminal query replies that
	// arrived while attached do not reach the shell.
	resetTerminal := func() {
		restore()
		_, _ = os.Stdout.WriteString(terminalResetSequence(modes.AltScreen(), modes.KittyPushed()))
		flushTerminalInput(fd)
	}

	attachCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	resize := make(chan session.Size, 1)
	sigCh := make(chan os.Signal, 1)
	// Ctrl+C and Ctrl+\ reach the harness as bytes in raw mode, so SIGINT and
	// SIGQUIT here can only come from outside; treat them as detach requests
	// like SIGHUP and SIGTERM.
	signal.Notify(sigCh, syscall.SIGWINCH, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)

	leaving := make(chan struct{})
	var leavingOnce sync.Once
	go func() {
		for sig := range sigCh {
			if sig == syscall.SIGWINCH {
				sendLatestSize(resize, terminalSize())
				continue
			}
			leavingOnce.Do(func() { close(leaving) })
			cancel()
			return
		}
	}()

	out := &modeTrackingWriter{w: os.Stdout, modes: modes}
	in := newDetachFilter(os.Stdin)
	code, err := session.Attach(attachCtx, sockPath, in, out, terminalSize(), resize)

	// Ctrl+] detaches this view without stopping the harness. It is only
	// honoured when Attach did not already return the harness's exit code; an
	// exit that raced the detach still wins.
	if err != nil && in.wasDetached() {
		resetTerminal()
		_, _ = fmt.Fprintf(errOut, "\r\ncrucible: detached from session %s (crucible attach %s)\n",
			safeName, safeName)
		return 0, nil
	}

	// The signal handler stays registered until the process exits. Stopping it
	// would restore the default action, and the terminal closing sends SIGHUP
	// asynchronously; a late signal must not kill a view that is already
	// leaving.
	select {
	case <-leaving:
		if err == nil {
			// Attach already returned the harness's exit code; a detach signal
			// that arrived just after it must not discard that code. The
			// harness has run, so reset the terminal before returning.
			resetTerminal()
			return code, nil
		}
		if harnessRan(err) {
			resetTerminal()
		} else {
			restore()
		}
		return 0, nil
	default:
	}

	var startErr *session.StartError
	if errors.As(err, &startErr) {
		// The harness never ran, so there is nothing to reset.
		restore()
		_, _ = fmt.Fprintf(errOut, "crucible: %s\n", sanitize(startErr.Message))
		return 0, &ExitError{Code: startErr.Code}
	}
	if errors.Is(err, session.ErrDetached) {
		resetTerminal()
		return 0, nil
	}
	// Only terminal I/O errors can mean the terminal itself is gone; a failed
	// write to the holder is not a vanished terminal.
	if err != nil &&
		(errors.Is(err, session.ErrTerminalWrite) || errors.Is(err, session.ErrTerminalInput)) &&
		isTerminalGone(err) {
		resetTerminal()
		return 0, nil
	}
	if err != nil && connectionEnded(err) {
		resetTerminal()
		if sessionSocketAlive(sockPath) {
			_, _ = fmt.Fprintf(errOut,
				"crucible: disconnected from session %s; it is still running (crucible attach %s)\n",
				safeName, safeName)
		} else {
			_, _ = fmt.Fprintf(errOut, "crucible: session %s ended\n", safeName)
		}
		return 0, &ExitError{Code: 1}
	}
	if err != nil {
		if harnessRan(err) {
			resetTerminal()
		} else {
			restore()
		}
		return 0, err
	}
	// The harness exited normally. Reset the terminal before returning so the
	// scroll region the holder may have set for this view does not leak into
	// the shell.
	resetTerminal()
	return code, nil
}

// harnessRan reports whether an Attach error happened after the hello was sent,
// meaning the harness may have run and its terminal modes may need resetting.
func harnessRan(err error) bool {
	var startErr *session.StartError
	if errors.As(err, &startErr) {
		return false
	}
	return !errors.Is(err, session.ErrConnect) &&
		!errors.Is(err, session.ErrBeforeHello) &&
		!errors.Is(err, errBeforeHello)
}

// sessionSocketAlive reports whether the session socket still exists and
// accepts a connection.
func sessionSocketAlive(sockPath string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// sendLatestSize hands sz to ch without blocking, replacing a queued stale
// size when ch is full. A resize must never delay detach signal handling.
func sendLatestSize(ch chan session.Size, sz session.Size) {
	for {
		select {
		case ch <- sz:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
	}
}

// connectionEnded reports whether the holder's connection ended without an
// exit frame, which means the session is still running but the view was
// disconnected (for example because the view fell too far behind).
func connectionEnded(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET)
}

// isTerminal reports whether f is a terminal.
func isTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

// terminalSize returns the terminal size, preferring stdout and falling back
// to stdin and then 80x24.
func terminalSize() session.Size {
	for _, f := range []*os.File{os.Stdout, os.Stdin} {
		cols, rows, err := term.GetSize(int(f.Fd()))
		if err == nil && cols > 0 && rows > 0 {
			// #nosec G115 -- terminal dimensions fit comfortably in uint16.
			return session.Size{Cols: uint16(cols), Rows: uint16(rows)}
		}
	}
	return session.Size{Cols: 80, Rows: 24}
}

// isTerminalGone reports whether err comes from a terminal that has gone away,
// which is a quiet detach rather than a failure.
func isTerminalGone(err error) bool {
	return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.EBADF)
}
