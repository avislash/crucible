package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// clientStatusMaxBodyBytes caps POST /v1/client/status. The status report
	// is a small fixed schema; anything larger is refused with 413.
	clientStatusMaxBodyBytes int64 = 2 << 10
	// clientStatusMinInterval is the minimum time between accepted reports for
	// one machine token.
	clientStatusMinInterval = 10 * time.Second
	// maxCAHosts and maxCAHostLength bound the ca_hosts list.
	maxCAHosts      = 8
	maxCAHostLength = 253
	// maxStatusVersionLength bounds the client version string.
	maxStatusVersionLength = 64
	// maxUptimeSeconds is ten years in seconds.
	maxUptimeSeconds = int64(10 * 365 * 24 * 60 * 60)
)

// errClientStatusSchema is a fixed schema-validation failure. The handler
// answers 400 without echoing the body.
var errClientStatusSchema = errors.New("api: invalid client status")

// clientStatusStore is the store capability the client status endpoint needs.
// Postgres implements it; a store without it answers 503.
type clientStatusStore interface {
	UpsertClientStatus(ctx context.Context, machineID int64, status json.RawMessage, receivedAt time.Time) (bool, error)
}

// clientStatus is the validated body of POST /v1/client/status. The field
// order matches the schema so the stored JSON is stable.
type clientStatus struct {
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

var clientStatusFieldNames = []string{
	"route_mode",
	"relay_ok",
	"hub_reachable",
	"recording_model_calls",
	"recording_hook_events",
	"ca_expires_at",
	"ca_hosts",
	"remote_control_possible",
	"version",
	"uptime_s",
}

var clientStatusFields = func() map[string]struct{} {
	fields := make(map[string]struct{}, len(clientStatusFieldNames))
	for _, name := range clientStatusFieldNames {
		fields[name] = struct{}{}
	}
	return fields
}()

// parseClientStatus decodes and validates one status report. Unknown or
// missing fields, null in a non-nullable field, and invalid values are all
// schema errors.
func parseClientStatus(body []byte) (clientStatus, error) {
	// Read the raw keys first so missing, extra and non-null fields can be
	// checked exactly, including fields that Go's decoder would otherwise
	// match case-insensitively or leave at their zero value for JSON null.
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawFields); err != nil || rawFields == nil {
		return clientStatus{}, errClientStatusSchema
	}
	for name := range rawFields {
		if _, ok := clientStatusFields[name]; !ok {
			return clientStatus{}, errClientStatusSchema
		}
	}
	for _, name := range clientStatusFieldNames {
		raw, ok := rawFields[name]
		if !ok {
			return clientStatus{}, errClientStatusSchema
		}
		if name != "ca_expires_at" && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return clientStatus{}, errClientStatusSchema
		}
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var st clientStatus
	if err := dec.Decode(&st); err != nil {
		return clientStatus{}, errClientStatusSchema
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return clientStatus{}, errClientStatusSchema
	}

	if !validRouteMode(st.RouteMode) {
		return clientStatus{}, errClientStatusSchema
	}
	if st.CAExpiresAt != nil {
		if _, err := time.Parse(time.RFC3339, *st.CAExpiresAt); err != nil {
			return clientStatus{}, errClientStatusSchema
		}
	}
	if len(st.CAHosts) > maxCAHosts {
		return clientStatus{}, errClientStatusSchema
	}
	if st.CAHosts == nil {
		st.CAHosts = []string{}
	}
	for _, host := range st.CAHosts {
		if !validCAHost(host) {
			return clientStatus{}, errClientStatusSchema
		}
	}
	if len(st.Version) > maxStatusVersionLength || !printableASCII(st.Version) {
		return clientStatus{}, errClientStatusSchema
	}
	if st.UptimeS < 0 || st.UptimeS > maxUptimeSeconds {
		return clientStatus{}, errClientStatusSchema
	}
	return st, nil
}

func validRouteMode(mode string) bool {
	switch mode {
	case "proxy", "base-url", "off":
		return true
	default:
		return false
	}
}

// validCAHost reports whether host is a lowercase DNS hostname: no IP
// literals, no wildcards, at most 253 characters, with labels of letters,
// digits and hyphens that do not start or end with a hyphen.
func validCAHost(host string) bool {
	if len(host) == 0 || len(host) > maxCAHostLength {
		return false
	}
	if host != strings.ToLower(host) {
		return false
	}
	if strings.ContainsAny(host, "*:") {
		return false
	}
	if net.ParseIP(host) != nil {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
				continue
			}
			return false
		}
	}
	return true
}

// printableASCII reports whether every byte is printable ASCII (0x20-0x7e).
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// clientStatusLimiter enforces at most one accepted report per interval per
// machine token. It is process-local, like the login lockout.
type clientStatusLimiter struct {
	mu   sync.Mutex
	last map[int64]time.Time
}

func newClientStatusLimiter() *clientStatusLimiter {
	return &clientStatusLimiter{last: make(map[int64]time.Time)}
}

// reserve atomically checks the interval and reserves the slot for key at
// now. When denied, it returns the time until the next report is allowed.
func (l *clientStatusLimiter) reserve(key int64, now time.Time) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, t := range l.last {
		if now.Sub(t) >= clientStatusMinInterval {
			delete(l.last, k)
		}
	}
	if last, ok := l.last[key]; ok {
		if elapsed := now.Sub(last); elapsed < clientStatusMinInterval {
			return clientStatusMinInterval - elapsed, false
		}
	}
	l.last[key] = now
	return 0, true
}

// release drops a reservation when the request was not accepted, so a
// rejected or invalid report does not consume the rate limit window.
func (l *clientStatusLimiter) release(key int64, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if last, ok := l.last[key]; ok && last.Equal(now) {
		delete(l.last, key)
	}
}

// handleClientStatus accepts a machine's latest client status for the UI's
// Client chip. The machine identity comes only from the token.
func (s *Server) handleClientStatus(w http.ResponseWriter, r *http.Request) {
	auth, err := s.authenticateEvents(r)
	if err != nil {
		if errors.Is(err, errAuthUnavailable) {
			s.logf("auth failed: database unavailable")
			writeError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		s.logf("auth failed")
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if auth.Internal {
		s.logf("client status refused: internal machine")
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}

	now := s.now()
	retryAfter, ok := s.clientStatusLimiter.reserve(auth.ID, now)
	if !ok {
		seconds := int(math.Ceil(retryAfter.Seconds()))
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		s.logf("client status rate limited")
		writeError(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	accepted := false
	defer func() {
		if !accepted {
			s.clientStatusLimiter.release(auth.ID, now)
		}
	}()

	body, err := io.ReadAll(io.LimitReader(r.Body, clientStatusMaxBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if int64(len(body)) > clientStatusMaxBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	status, err := parseClientStatus(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	stored, err := json.Marshal(status)
	if err != nil {
		s.logf("client status encode failed")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	statusStore, ok := s.store.(clientStatusStore)
	if !ok {
		s.logf("client status: store does not support client status")
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	changed, err := statusStore.UpsertClientStatus(r.Context(), auth.ID, stored, now)
	if err != nil {
		s.logf("client status store failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	accepted = true
	// Log only when the status changed, and never the body.
	if changed {
		s.logf("client status from %d: route=%s relay_ok=%t", auth.ID, status.RouteMode, status.RelayOK)
	}
	w.WriteHeader(http.StatusNoContent)
}
