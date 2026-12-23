package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/store"
)

const (
	// replayPageSize is how many stored events one replay query returns. The
	// stream pages by seq so a long catch-up does not load everything at once.
	replayPageSize = 500
	// pingInterval is how often the hub pings a stream.
	pingInterval = 30 * time.Second
	// pongTimeout is how long a stream has to answer a ping.
	pongTimeout = 30 * time.Second
	// clientReadLimit is the largest incoming message accepted. Clients do not
	// send anything; a larger message closes the connection.
	clientReadLimit = 1024
)

var (
	// errTooSlow reports that the broker dropped a subscriber that fell behind.
	errTooSlow = errors.New("stream subscriber too slow")
	// errReplay wraps a failure to read the stored events for replay.
	errReplay = errors.New("stream replay failed")
)

// handleStream serves GET /v1/stream: a WebSocket that replays stored events
// (when after is given) and then sends every new event live.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	// The stream is for the browser UI: it requires the session cookie. A
	// machine token is deliberately not accepted here; machine tokens belong to
	// POST /v1/events only.
	if _, err := s.sessionUser(r); err != nil {
		s.writeSessionError(w, err)
		return
	}
	token, _ := sessionToken(r)
	tokenHash := store.HashSessionToken(token)

	// Browsers send Origin; a same-origin page is allowed, and a client with no
	// Origin (a tool, not a browser) is allowed. Anything else could be a
	// cross-site request and is refused.
	if !originAllowed(r) {
		s.logf("stream rejected: origin")
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}

	after, hasAfter, session, machine, err := parseStreamQuery(r)
	if err != nil {
		s.logf("stream rejected: bad request")
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}

	// Without a key, stored event content cannot be decrypted for replay.
	if s.key == nil {
		s.logf("stream rejected: encryption key unavailable")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	// Take a stream slot before upgrading, so a request over the limit gets a
	// plain HTTP 503.
	if s.streams.Add(1) > s.maxStreams {
		s.streams.Add(-1)
		s.logf("stream rejected: at capacity")
		writeError(w, http.StatusServiceUnavailable, "too many streams")
		return
	}
	defer s.streams.Add(-1)

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		// Accept has already written the HTTP error response. The error can
		// quote request headers, so it is not logged.
		s.logf("stream rejected: handshake")
		return
	}

	// Subscribe before replay. Events that arrive while replay runs are queued
	// here; after replay the stream skips those already sent and sends the
	// rest, so nothing is missed and nothing is sent twice.
	sub := s.broker.subscribe(session, machine)
	defer s.broker.unsubscribe(sub)

	s.logf("stream open")
	s.serveStream(conn, sub, after, hasAfter, session, machine, tokenHash)
}

// serveStream owns one upgraded connection until it closes. It runs three
// helpers: a reader that ignores client messages (and handles control frames),
// a ping loop, and the writer that replays then sends live events. A fourth
// watcher rechecks the session periodically so logout or session expiry closes
// an already-upgraded socket.
func (s *Server) serveStream(c *websocket.Conn, sub *subscriber, after int64, hasAfter bool, session, machine string, tokenHash []byte) {
	// The request context is not safe to use after Accept (the connection has
	// been hijacked), so the stream gets its own.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sessionGone := make(chan struct{}, 1)
	recheck := relaySessionRecheckInterval
	if recheck <= 0 {
		recheck = relayDefaultSessionRecheck
	}
	go s.watchSession(ctx, tokenHash, recheck, func() {
		select {
		case sessionGone <- struct{}{}:
		default:
		}
	})

	readErr := make(chan error, 1)
	go func() {
		c.SetReadLimit(clientReadLimit)
		for {
			if _, _, err := c.Read(ctx); err != nil {
				readErr <- err
				return
			}
			// Client messages carry nothing the hub needs; they are ignored.
		}
	}()

	pingErr := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(ctx, pongTimeout)
				err := c.Ping(pingCtx)
				pingCancel()
				if err != nil {
					if ctx.Err() == nil {
						pingErr <- err
					}
					return
				}
			}
		}
	}()

	pumpErr := make(chan error, 1)
	go func() { pumpErr <- s.pump(ctx, c, sub, after, hasAfter, session, machine) }()

	reason := "closed"
	code := websocket.StatusNormalClosure
	closeReason := ""
	select {
	case err := <-pumpErr:
		switch {
		case errors.Is(err, errTooSlow):
			reason, code, closeReason = "too slow", websocket.StatusTryAgainLater, "too slow"
		case errors.Is(err, errReplay):
			reason, code, closeReason = "replay failed", websocket.StatusInternalError, "stream failed"
			s.logf("stream replay failed: %v", err)
		case errors.Is(err, context.Canceled):
			// The handler is closing the stream; nothing more to report.
		case err != nil:
			reason, code, closeReason = "send failed", websocket.StatusInternalError, "stream failed"
		}
	case <-sub.drop:
		// The broker dropped this subscriber while the writer was busy.
		reason, code, closeReason = "too slow", websocket.StatusTryAgainLater, "too slow"
	case err := <-readErr:
		_ = err
		reason = "client closed"
	case err := <-pingErr:
		_ = err
		reason, code, closeReason = "pong timeout", websocket.StatusGoingAway, "pong timeout"
	case <-sessionGone:
		reason, code, closeReason = "session ended", websocket.StatusPolicyViolation, "session ended"
	}

	// Close before cancel: cancelling the context makes the library drop the
	// raw connection without sending a close frame.
	_ = c.Close(code, closeReason)
	cancel()
	s.logf("stream close: %s", reason)
}

// sessionStillValid rechecks a session token against the store. A missing or
// expired session is false; a transient store error leaves the socket open and
// is logged without request content.
func (s *Server) sessionStillValid(ctx context.Context, tokenHash []byte) bool {
	_, err := s.store.SessionUser(ctx, tokenHash, s.now())
	if err == nil {
		return true
	}
	if errors.Is(err, store.ErrSessionNotFound) {
		return false
	}
	s.logf("session recheck failed: database unavailable")
	return true
}

// watchSession calls invalid once when the session behind a long-lived socket
// stops being valid. It stops when ctx is done.
func (s *Server) watchSession(ctx context.Context, tokenHash []byte, interval time.Duration, invalid func()) {
	if interval <= 0 {
		interval = relayDefaultSessionRecheck
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !s.sessionStillValid(ctx, tokenHash) {
			invalid()
			return
		}
	}
}

// pump replays stored events (when after is present) and then sends queued live
// events. It updates lastSeq after every send and skips live events at or below
// it, which joins replay and live without a gap or a duplicate.
func (s *Server) pump(ctx context.Context, c *websocket.Conn, sub *subscriber, after int64, hasAfter bool, session, machine string) error {
	lastSeq := int64(0)
	if hasAfter {
		lastSeq = after
		for {
			page, err := s.store.ReplayEvents(ctx, lastSeq, session, machine, replayPageSize)
			if err != nil {
				return fmt.Errorf("%w: %w", errReplay, err)
			}
			for _, se := range page {
				if err := writeEvent(ctx, c, se.Seq, se.Event); err != nil {
					return err
				}
				lastSeq = se.Seq
			}
			if len(page) < replayPageSize {
				break
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sub.drop:
			return errTooSlow
		case item := <-sub.ch:
			sub.queued.Add(-int64(item.size))
			if item.seq <= lastSeq {
				continue
			}
			if err := c.Write(ctx, websocket.MessageText, encodeStreamMessage(item.seq, item.raw)); err != nil {
				return err
			}
			lastSeq = item.seq
		}
	}
}

// writeEvent sends one replayed event as {"seq":n,"event":{...}}.
func writeEvent(ctx context.Context, c *websocket.Conn, seq int64, ev event.Event) error {
	raw, err := ev.MarshalJSON()
	if err != nil {
		return err
	}
	return c.Write(ctx, websocket.MessageText, encodeStreamMessage(seq, raw))
}

// encodeStreamMessage builds the text frame without re-escaping the event JSON,
// so a replayed event and a live event carry identical bytes.
func encodeStreamMessage(seq int64, raw []byte) []byte {
	msg := make([]byte, 0, len(raw)+32)
	msg = append(msg, `{"seq":`...)
	msg = strconv.AppendInt(msg, seq, 10)
	msg = append(msg, `,"event":`...)
	msg = append(msg, raw...)
	msg = append(msg, '}')
	return msg
}

// parseStreamQuery reads after, session and machine. after is optional; when
// present it must be a non-negative seq. Missing after means live only, after=0
// means replay everything stored.
func parseStreamQuery(r *http.Request) (after int64, hasAfter bool, session, machine string, err error) {
	q := r.URL.Query()
	if values, ok := q["after"]; ok {
		if len(values) != 1 {
			return 0, false, "", "", errors.New("api: after must appear once")
		}
		after, err = strconv.ParseInt(values[0], 10, 64)
		if err != nil || after < 0 {
			return 0, false, "", "", errors.New("api: after must be a non-negative integer")
		}
		hasAfter = true
	}
	return after, hasAfter, q.Get("session"), q.Get("machine"), nil
}

// originAllowed implements the stream's cross-origin rule: a request with no
// Origin header (a non-browser client) or an Origin whose host is the request
// host is accepted; anything else is refused.
func originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}
