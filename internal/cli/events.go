package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/hook"
	"github.com/avislash/crucible/internal/outbox"
	"github.com/avislash/crucible/internal/session"
)

const (
	// eventsDialTimeout bounds connecting to the events socket.
	eventsDialTimeout = 2 * time.Second
	// followInitialBackoff and followMaxBackoff pace the reconnect loop. They
	// start at 250 ms and double up to 2 s, so a stopped service is never
	// polled in a busy loop.
	followInitialBackoff = 250 * time.Millisecond
	followMaxBackoff     = 2 * time.Second
)

// errFollowPeer marks a failed peer-credential check, which is permanent rather
// than a service that is down.
var errFollowPeer = errors.New("peer check failed")

// errFollowDial marks a dial failure that is not the ordinary "service is
// down" case (a missing socket or a refused connection). It is retried rather
// than exiting: a socket can fail transiently, for example while its folder's
// permissions or a process limit are being fixed, and a tail -F client should
// recover. The error is printed once per outage so the wait is not silent.
var errFollowDial = errors.New("cannot connect to the events socket")

// followEstablishWindow is how long a connection must stay open before it
// counts as established. Establishment is deliberately measured by open time
// rather than by the first frame: a healthy service can be idle for a long
// time, and tail -F should still report the reconnect and reset its backoff.
// It is a variable so tests can shorten the wait.
var followEstablishWindow = time.Second

// checkFollowPeer is a seam for the wrong-peer follow test.
var checkFollowPeer = hook.CheckPeer

// followDial is a seam for the cancel-during-dial test.
var followDial = func(ctx context.Context, path string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, "unix", path)
}

// Event data keys used by the text view.
const (
	dataKeyInternal = "internal"
	dataKeyOrigin   = "origin"
	dataKeyAgentID  = "agent_id"
	originAgent     = "agent"
	originSystem    = "system"
)

// newEventsCommand returns the events command. Without --follow it prints
// recent events read directly from the outbox, so it works while the service is
// stopped.
func newEventsCommand(out, errOut io.Writer) *cobra.Command {
	var follow, asJSON, all bool
	var number int
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Show recent events, or follow them live",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if follow {
				return followEvents(cmd.Context(), out, errOut, asJSON, all)
			}
			return printRecentEvents(out, errOut, number, asJSON, all)
		},
	}
	cmd.Flags().BoolVar(&follow, "follow", false, "stream new events as they arrive")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print each event as one JSON object per line")
	cmd.Flags().BoolVar(&all, "all", false, "include internal Claude Code helper events in the text view")
	cmd.Flags().IntVarP(&number, "number", "n", 50, "number of recent events to show")
	return cmd
}

// printRecentEvents reads the last n events from the outbox without starting or
// contacting the service. Events are printed oldest first, in the same one-line
// format as --follow, or as one JSON object per line with --json.
func printRecentEvents(out, errOut io.Writer, n int, asJSON, all bool) error {
	if n < 0 {
		_, _ = fmt.Fprintln(errOut, "crucible: -n must be zero or more")
		return &ExitError{Code: 2}
	}

	path, err := outbox.DefaultPath()
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}
	ob, err := outbox.OpenReadOnly(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			_, _ = fmt.Fprintln(errOut, "crucible: no outbox yet; the service has not stored any events")
			return &ExitError{Code: 1}
		}
		_, _ = fmt.Fprintf(errOut, "crucible: read outbox: %v\n", err)
		return &ExitError{Code: 1}
	}
	defer func() { _ = ob.Close() }()

	events, err := ob.Recent(n)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: read outbox: %v\n", err)
		return &ExitError{Code: 1}
	}

	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		for _, ev := range events {
			if err := enc.Encode(ev); err != nil {
				return err
			}
		}
		return nil
	}

	width := lineWidth(out)
	for _, ev := range events {
		if !all && isInternalEvent(ev) {
			continue
		}
		if _, err := fmt.Fprintln(out, formatEvent(ev, width)); err != nil {
			return err
		}
	}
	return nil
}

// followEvents connects to the service's events socket and prints every event
// the service publishes. It reconnects like tail -F: when the service stops or
// the stream ends it waits, retries with backoff, and keeps streaming once the
// service is back. Events produced while it was down are not replayed. Ctrl+C
// or SIGTERM exits 0 at any point, including while waiting.
func followEvents(parent context.Context, out, errOut io.Writer, asJSON, all bool) error {
	runtimeDir, err := hook.RuntimeDirPath()
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
		return &ExitError{Code: 1}
	}

	ctx, stop := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	width := lineWidth(out)
	// connectedOnce means a connection has been accepted at least once, which
	// separates "the service is not running" from "the service stopped".
	connectedOnce := false
	// waiting is true while an outage has already been announced, so the
	// waiting line is printed once per outage rather than once per attempt.
	waiting := false
	dialErrorShown := false
	backoff := followInitialBackoff

	for {
		if ctx.Err() != nil {
			return nil
		}

		conn, reachable, err := tryFollow(ctx, runtimeDir)
		if err != nil {
			if ctx.Err() != nil {
				// Cancelled during the dial: do not print a waiting line.
				return nil
			}
			if errors.Is(err, errFollowDial) {
				// A non-"service is down" dial error is retried with backoff;
				// print it once per outage so it is not silent. Remember that
				// an outage was announced so a later successful connection
				// reports the reconnect like any other outage.
				if !dialErrorShown {
					_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
					dialErrorShown = true
					waiting = true
				}
				if !sleepCtx(ctx, backoff) {
					return nil
				}
				backoff = nextFollowBackoff(backoff)
				continue
			}
			// A permanent error (a runtime folder that is not private or is a
			// symlink, or a peer-credential mismatch) is not a stopped service.
			_, _ = fmt.Fprintf(errOut, "crucible: %v\n", err)
			return &ExitError{Code: 1}
		}
		if !reachable {
			if ctx.Err() != nil {
				return nil
			}
			if !waiting {
				if connectedOnce {
					_, _ = fmt.Fprintln(errOut, "crucible: service stopped; waiting for it…")
				} else {
					_, _ = fmt.Fprintln(errOut, "crucible: service not running; waiting for it…")
				}
				waiting = true
			}
			if !sleepCtx(ctx, backoff) {
				return nil
			}
			backoff = nextFollowBackoff(backoff)
			continue
		}

		connectedOnce = true
		dialErrorShown = false

		// The stream runs in its own goroutine so the establishment timer can
		// report the reconnect while the connection is still open. Event lines
		// are written there, but every diagnostic is returned in the result and
		// printed here, in this goroutine, so errOut has a single writer.
		establishedCh := make(chan struct{}, 1)
		endedCh := make(chan followStreamResult, 1)
		go func() {
			end, established, notice := streamFollow(ctx, conn, out, asJSON, all, width, establishedCh)
			endedCh <- followStreamResult{end: end, established: established, notice: notice}
		}()

		reconnectAnnounced := false
		var res followStreamResult
	stream:
		for {
			select {
			case <-establishedCh:
				if waiting {
					_, _ = fmt.Fprintln(errOut, "crucible: reconnected; events from while it was down are not shown")
					waiting = false
				}
				reconnectAnnounced = true
				backoff = followInitialBackoff
			case res = <-endedCh:
				break stream
			case <-ctx.Done():
				// Closing the connection unblocks the frame read, but a
				// blocked stdout write cannot be interrupted. Do not wait for
				// the stream goroutine here: Ctrl+C must exit even when a
				// paused reader is holding stdout.
				_ = conn.Close()
				return nil
			}
		}
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil
		}
		if res.notice != "" {
			_, _ = fmt.Fprintf(errOut, "crucible: %s\n", res.notice)
		}

		if res.established && !reconnectAnnounced {
			if waiting {
				_, _ = fmt.Fprintln(errOut, "crucible: reconnected; events from while it was down are not shown")
				waiting = false
			}
			backoff = followInitialBackoff
		}

		switch res.end {
		case followStreamStopped:
			// A stream that ended without ever being established (an older
			// service that rejects the follow frame, or one that closes at
			// once) is still an outage, but it must not spin: sleep the current
			// backoff before the next attempt, then grow it.
			if !waiting {
				_, _ = fmt.Fprintln(errOut, "crucible: service stopped; waiting for it…")
				waiting = true
			}
			if !sleepCtx(ctx, backoff) {
				return nil
			}
			backoff = nextFollowBackoff(backoff)
		case followStreamFailed:
			return &ExitError{Code: 1}
		}
	}
}

// tryFollow checks the runtime folder and connects to the events socket. A
// reachable false result means the service is not running (or its socket is
// not accepting); the caller retries. A non-nil error is permanent.
func tryFollow(ctx context.Context, runtimeDir string) (conn *net.UnixConn, reachable bool, err error) {
	if err := hook.CheckRuntimeDir(runtimeDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, eventsDialTimeout)
	defer cancel()
	c, err := followDial(dialCtx, hook.EventsSocketPath(runtimeDir))
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, nil
		}
		if isServiceDownDialError(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: %w", errFollowDial, err)
	}
	uc, ok := c.(*net.UnixConn)
	if !ok {
		_ = c.Close()
		return nil, false, nil
	}
	if err := checkFollowPeer(uc); err != nil {
		_ = c.Close()
		return nil, false, fmt.Errorf("%w: %w", errFollowPeer, err)
	}
	if err := c.SetWriteDeadline(time.Now().Add(eventsDialTimeout)); err != nil {
		_ = c.Close()
		return nil, false, nil
	}
	if err := hook.WriteFrame(c, hook.FrameFollow, nil); err != nil {
		_ = c.Close()
		return nil, false, nil
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		_ = c.Close()
		return nil, false, nil
	}
	return uc, true, nil
}

// isServiceDownDialError reports whether a dial failure means the service is
// simply not there: the socket is missing or nothing is listening on it.
func isServiceDownDialError(err error) bool {
	return errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

// followStreamEnd says how a streaming connection ended.
type followStreamEnd int

const (
	// followStreamStopped means the service stopped, the connection ended, or
	// the client was told to stop. The caller reconnects or exits.
	followStreamStopped followStreamEnd = iota
	// followStreamFailed means a notice other than "service stopped" arrived or
	// the stream could not be read; the caller keeps the current exit.
	followStreamFailed
)

// followStreamResult is how one streaming connection ended, whether it was
// established, and the diagnostic to print when it ends. notice is empty when
// there is nothing to print; the caller writes it so errOut has one writer.
type followStreamResult struct {
	end         followStreamEnd
	established bool
	notice      string
}

// streamFollow reads and prints frames until the connection ends. It reports
// whether the connection was established, meaning it stayed open for at least
// followEstablishWindow (see the rule's comment above), and signals
// establishedCh once when that happens. Diagnostics are returned rather than
// written: the caller prints them on its own goroutine. Event lines go to out
// from here.
func streamFollow(ctx context.Context, conn *net.UnixConn, out io.Writer, asJSON, all bool, width int, establishedCh chan<- struct{}) (followStreamEnd, bool, string) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Closing the connection unblocks the frame read when the user stops us.
	go func() {
		<-streamCtx.Done()
		_ = conn.Close()
	}()

	var opened atomic.Bool
	establishTimer := time.AfterFunc(followEstablishWindow, func() {
		opened.Store(true)
		select {
		case establishedCh <- struct{}{}:
		default:
		}
	})
	defer establishTimer.Stop()

	for {
		op, payload, err := hook.ReadFrame(conn, hook.MaxHookPayload)
		if err != nil {
			established := opened.Load()
			if ctx.Err() != nil || connectionEnded(err) {
				return followStreamStopped, established, ""
			}
			return followStreamFailed, established, "event stream ended without a notice"
		}

		switch op {
		case hook.FrameEvent:
			if asJSON {
				if _, err := out.Write(payload); err != nil {
					return followStreamFailed, opened.Load(), ""
				}
				if _, err := io.WriteString(out, "\n"); err != nil {
					return followStreamFailed, opened.Load(), ""
				}
				continue
			}
			var ev event.Event
			if err := json.Unmarshal(payload, &ev); err != nil {
				continue
			}
			if !all && isInternalEvent(ev) {
				continue
			}
			if _, err := fmt.Fprintln(out, formatEvent(ev, width)); err != nil {
				return followStreamFailed, opened.Load(), ""
			}
		case hook.FrameNotice:
			message := sanitizeLine(string(payload))
			if message == "service stopped" {
				return followStreamStopped, opened.Load(), ""
			}
			return followStreamFailed, opened.Load(), message
		}
	}
}

// sleepCtx waits for d or until ctx ends. It reports whether the wait finished.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// nextFollowBackoff doubles the delay up to the cap.
func nextFollowBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > followMaxBackoff {
		return followMaxBackoff
	}
	return d
}

// isInternalEvent reports whether an event is one of Claude Code's internal
// helper events, which the text view hides unless --all is given.
func isInternalEvent(ev event.Event) bool {
	internal, _ := ev.Data[dataKeyInternal].(bool)
	return internal
}

// formatEvent renders one event as a single terminal line: local time, short
// session, kind, target and a short summary, truncated to width.
func formatEvent(ev event.Event, width int) string {
	target := ev.Target
	if target == "" {
		target = "-"
	}
	// The kind column is as wide as the longest label, "approval.decision".
	line := fmt.Sprintf("%s %-12s %-17s %-10s %s",
		ev.TS.Local().Format("15:04:05.000"),
		shortSession(ev.Session),
		displayKind(ev),
		target,
		eventSummary(ev),
	)
	line = strings.TrimRight(sanitizeLine(line), " ")
	return truncateLine(line, width)
}

// displayKind is the kind shown in the text view. A prompt submitted by a
// background subagent is marked so it is not mistaken for a typed prompt, and
// an injected background-task notice is marked as a system prompt. A tool call
// made inside a subagent is marked so it is not mistaken for a main-session
// call.
func displayKind(ev event.Event) string {
	switch ev.Kind {
	case event.KindPrompt:
		switch dataString(ev.Data, dataKeyOrigin) {
		case originAgent:
			return "prompt (agent)"
		case originSystem:
			return "prompt (system)"
		}
	case event.KindToolStart, event.KindToolEnd:
		if dataString(ev.Data, dataKeyAgentID) != "" {
			return string(ev.Kind) + " (sub)"
		}
	}
	return string(ev.Kind)
}

func shortSession(s string) string {
	const maxLen = 12
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-1] + "…"
}

func eventSummary(ev event.Event) string {
	switch ev.Kind {
	case event.KindPrompt:
		return firstLine(dataString(ev.Data, "prompt"))
	case event.KindToolStart:
		return toolSummary(ev.Data)
	case event.KindToolEnd:
		if message := dataString(ev.Data, "error"); message != "" {
			return "error: " + firstLine(message)
		}
		return toolSummary(ev.Data)
	case event.KindSessionStart:
		return dataString(ev.Data, "source")
	case event.KindSessionEnd:
		return dataString(ev.Data, "reason")
	case event.KindSubagentStart, event.KindSubagentEnd:
		if agentType := dataString(ev.Data, "agent_type"); agentType != "" {
			return agentType
		}
		return dataString(ev.Data, "agent_id")
	case event.KindTurnEnd:
		return firstLine(dataString(ev.Data, "last_assistant_message"))
	case event.KindGap:
		reason := dataString(ev.Data, "reason")
		if reason == "" {
			reason = "unknown"
		}
		return fmt.Sprintf("%s ×%d", reason, dataInt(ev.Data, "dropped"))
	default:
		return ""
	}
}

// dataInt reads an integer-valued data field. Event data decoded from JSON
// carries float64; in-process events carry int.
func dataInt(data map[string]any, key string) int {
	switch n := data[key].(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}

// toolSummary shows the command, file path or URL a tool call works on.
func toolSummary(data map[string]any) string {
	switch input := data["input"].(type) {
	case map[string]any:
		for _, key := range []string{"command", "file_path", "path", "url", "pattern"} {
			if value, ok := input[key].(string); ok && value != "" {
				return firstLine(value)
			}
		}
	case string:
		if input != "" {
			return firstLine(input)
		}
	}
	return dataString(data, "tool")
}

func dataString(data map[string]any, key string) string {
	value, _ := data[key].(string)
	return value
}

// firstLine returns the first line of s that is not blank after trimming
// whitespace. A summary of a prompt or message that begins with blank lines is
// therefore its first visible line rather than an empty string.
func firstLine(s string) string {
	for len(s) > 0 {
		line := s
		if i := strings.IndexAny(s, "\r\n"); i >= 0 {
			line, s = s[:i], s[i+1:]
		} else {
			s = ""
		}
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

func sanitizeLine(s string) string {
	return session.Sanitize(s)
}

// lineWidth returns the output terminal's width, or a fixed fallback when out
// is not a terminal.
func lineWidth(out io.Writer) int {
	const fallback = 160
	file, ok := out.(*os.File)
	if !ok {
		return fallback
	}
	width, _, err := term.GetSize(int(file.Fd())) // #nosec G115 -- file descriptors fit in int
	if err != nil || width < 20 {
		return fallback
	}
	return width
}

// truncateLine truncates s to width terminal columns. It counts display
// width, not runes: CJK and fullwidth characters take two columns, combining
// marks and zero-width joiners take none.
func truncateLine(s string, width int) string {
	if width <= 0 {
		return s
	}
	if displayWidth(s) <= width {
		return s
	}
	if width == 1 {
		return "…"
	}

	budget := width - 1 // one column for the ellipsis
	var b strings.Builder
	used := 0
	for _, r := range s {
		w := runeWidth(r)
		if used+w > budget {
			break
		}
		b.WriteRune(r)
		used += w
	}
	return b.String() + "…"
}

func displayWidth(s string) int {
	width := 0
	for _, r := range s {
		width += runeWidth(r)
	}
	return width
}

// runeWidth is a small East Asian width check: combining marks and zero-width
// joiners are zero, CJK/fullwidth ranges and common emoji are two, and
// everything else is one. It deliberately avoids a Unicode width dependency.
func runeWidth(r rune) int {
	if r == 0x200d || r == 0xfe0f || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
		return 0
	}
	switch {
	case r >= 0x1100 && r <= 0x115f, // Hangul Jamo
		r == 0x2329 || r == 0x232a,
		r >= 0x2e80 && r <= 0xa4cf, // CJK radicals through Yi
		r >= 0xac00 && r <= 0xd7a3, // Hangul syllables
		r >= 0xf900 && r <= 0xfaff, // CJK compatibility ideographs
		r >= 0xfe10 && r <= 0xfe19, // vertical forms
		r >= 0xfe30 && r <= 0xfe6f, // CJK compatibility forms
		r >= 0xff00 && r <= 0xff60, // fullwidth forms
		r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1b000 && r <= 0x1b001,
		r >= 0x1f200 && r <= 0x1f251,
		r >= 0x1f300 && r <= 0x1f64f, // emoji
		r >= 0x1f680 && r <= 0x1f6ff,
		r >= 0x1f900 && r <= 0x1f9ff,
		r >= 0x1fa70 && r <= 0x1faff,
		r >= 0x20000 && r <= 0x3fffd: // CJK extensions
		return 2
	default:
		return 1
	}
}
