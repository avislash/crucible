package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Version is the only event format version this package understands.
const Version = 1

// Kind is one event kind from architecture.md section 5.
type Kind string

// The event kinds defined by architecture.md section 5.
const (
	KindSessionStart     Kind = "session.start"
	KindSessionEnd       Kind = "session.end"
	KindPrompt           Kind = "prompt"
	KindToolIntent       Kind = "tool.intent"
	KindToolStart        Kind = "tool.start"
	KindToolEnd          Kind = "tool.end"
	KindSubagentStart    Kind = "subagent.start"
	KindSubagentEnd      Kind = "subagent.end"
	KindTurnEnd          Kind = "turn.end"
	KindGap              Kind = "gap"
	KindModelRequest     Kind = "model.request"
	KindModelResponse    Kind = "model.response"
	KindApprovalRequest  Kind = "approval.request"
	KindApprovalDecision Kind = "approval.decision"
	KindContext          Kind = "context"
	KindMetric           Kind = "metric"
)

var knownKinds = map[Kind]struct{}{
	KindSessionStart:     {},
	KindSessionEnd:       {},
	KindPrompt:           {},
	KindToolIntent:       {},
	KindToolStart:        {},
	KindToolEnd:          {},
	KindSubagentStart:    {},
	KindSubagentEnd:      {},
	KindTurnEnd:          {},
	KindGap:              {},
	KindModelRequest:     {},
	KindModelResponse:    {},
	KindApprovalRequest:  {},
	KindApprovalDecision: {},
	KindContext:          {},
	KindMetric:           {},
}

// Valid reports whether k is a known event kind.
func (k Kind) Valid() bool {
	_, ok := knownKinds[k]
	return ok
}

// knownGapReasons is the set of reason labels a gap event may carry. A gap
// records why events were dropped; the label reaches the outbox, the hub and
// the load-test accounting.
var knownGapReasons = map[string]struct{}{
	"size":         {},
	"age":          {},
	"queue":        {},
	"limit":        {},
	"write":        {},
	"rejected":     {},
	"hub-rejected": {},
	"corrupt":      {},
	"incomplete":   {},
	"late":         {},
	"shutdown":     {},
	"unrecorded":   {},
}

// ValidGapReason reports whether reason is a known gap label.
func ValidGapReason(reason string) bool {
	_, ok := knownGapReasons[reason]
	return ok
}

// Span carries trace correlation identifiers. It is optional on an event.
type Span struct {
	TraceID      string `json:"trace_id"`
	SpanID       string `json:"span_id"`
	ParentSpanID string `json:"parent_span_id,omitempty"`
}

// Event is one crucible event, exactly as architecture.md section 5 defines
// it. Data is an object; extra fields inside it are allowed.
type Event struct {
	V             int            `json:"v"`
	ID            string         `json:"id"`
	TS            Timestamp      `json:"ts"`
	Machine       string         `json:"machine"`
	Session       string         `json:"session"`
	ParentSession *string        `json:"parent_session"`
	Harness       string         `json:"harness"`
	Kind          Kind           `json:"kind"`
	Source        string         `json:"source"`
	Target        string         `json:"target"`
	Span          *Span          `json:"span,omitempty"`
	Data          map[string]any `json:"data"`
}

// eventWire is the JSON representation of an Event. Session is an any so an
// empty session (only a gap event may have one) is encoded as null rather than
// as an empty string.
type eventWire struct {
	V             int            `json:"v"`
	ID            string         `json:"id"`
	TS            Timestamp      `json:"ts"`
	Machine       string         `json:"machine"`
	Session       any            `json:"session"`
	ParentSession *string        `json:"parent_session"`
	Harness       string         `json:"harness"`
	Kind          Kind           `json:"kind"`
	Source        string         `json:"source"`
	Target        string         `json:"target"`
	Span          *Span          `json:"span,omitempty"`
	Data          map[string]any `json:"data"`
}

// MarshalJSON encodes the event, writing session as JSON null when it is
// empty. It does not escape HTML, so a caller that needs the same bytes as the
// service's follower frames should use an encoder with SetEscapeHTML(false);
// this method already produces unescaped data.
func (e Event) MarshalJSON() ([]byte, error) {
	var session any
	if e.Session != "" {
		session = e.Session
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(eventWire{
		V:             e.V,
		ID:            e.ID,
		TS:            e.TS,
		Machine:       e.Machine,
		Session:       session,
		ParentSession: e.ParentSession,
		Harness:       e.Harness,
		Kind:          e.Kind,
		Source:        e.Source,
		Target:        e.Target,
		Span:          e.Span,
		Data:          e.Data,
	}); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// UnmarshalJSON decodes an event, accepting JSON null for session (which
// becomes the empty string) as well as the usual string.
func (e *Event) UnmarshalJSON(data []byte) error {
	var w struct {
		V             int             `json:"v"`
		ID            string          `json:"id"`
		TS            Timestamp       `json:"ts"`
		Machine       string          `json:"machine"`
		Session       json.RawMessage `json:"session"`
		ParentSession *string         `json:"parent_session"`
		Harness       string          `json:"harness"`
		Kind          Kind            `json:"kind"`
		Source        string          `json:"source"`
		Target        string          `json:"target"`
		Span          *Span           `json:"span"`
		Data          map[string]any  `json:"data"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}

	session := ""
	if len(w.Session) > 0 && !bytes.Equal(bytes.TrimSpace(w.Session), []byte("null")) {
		if err := json.Unmarshal(w.Session, &session); err != nil {
			return fmt.Errorf("event: session is not a string or null: %w", err)
		}
	}

	e.V = w.V
	e.ID = w.ID
	e.TS = w.TS
	e.Machine = w.Machine
	e.Session = session
	e.ParentSession = w.ParentSession
	e.Harness = w.Harness
	e.Kind = w.Kind
	e.Source = w.Source
	e.Target = w.Target
	e.Span = w.Span
	e.Data = w.Data
	return nil
}

// Validate checks the fields every component relies on. It does not reject
// extra fields inside Data.
func (e Event) Validate() error {
	if e.V != Version {
		return fmt.Errorf("event: unsupported version %d", e.V)
	}
	if !validEventID(e.ID) {
		return errors.New("event: invalid id")
	}
	if e.TS.IsZero() {
		return errors.New("event: ts is required")
	}
	if e.Machine == "" {
		return errors.New("event: machine is required")
	}
	// A gap event may be sessionless: it is recorded when the events it stands
	// for could not be attributed (for example a hook refused before it was
	// read). A gateway event may be sessionless only when it says so explicitly
	// with data.unlinked: the call carried neither the session header nor a
	// metadata session id. The field is encoded as JSON null in both cases.
	if e.Session == "" {
		if e.Kind != KindGap && !isUnlinkedGatewayEvent(e) {
			return errors.New("event: session is required")
		}
	} else if !validSession(e.Session) {
		return errors.New("event: invalid session")
	}
	if e.ParentSession != nil && !validSession(*e.ParentSession) {
		return errors.New("event: invalid parent_session")
	}
	if e.Harness == "" {
		return errors.New("event: harness is required")
	}
	if !e.Kind.Valid() {
		return fmt.Errorf("event: unknown kind %q", e.Kind)
	}
	if e.Source == "" {
		return errors.New("event: source is required")
	}
	if e.Data == nil {
		return errors.New("event: data must be an object")
	}
	// A gap carries its reason in data. An absent reason is tolerated for a
	// hand-built gap, but a present one must be a label consumers understand.
	if e.Kind == KindGap {
		if reason, ok := e.Data["reason"]; ok {
			label, ok := reason.(string)
			if !ok || !ValidGapReason(label) {
				return fmt.Errorf("event: unknown gap reason %v", reason)
			}
		}
	}
	return nil
}

// isUnlinkedGatewayEvent reports whether e is a gateway kind allowed to have no
// session because the model call could not be linked to a Claude session. The
// gateway sets data.unlinked to true in that case, so the absence is explicit
// rather than an accident.
func isUnlinkedGatewayEvent(e Event) bool {
	switch e.Kind {
	case KindModelRequest, KindModelResponse, KindToolIntent:
		unlinked, ok := e.Data["unlinked"].(bool)
		return ok && unlinked
	}
	return false
}

// timestampLayout is RFC 3339 with exactly milliseconds in UTC, as in the
// event format's "2026-11-24T14:02:12.345Z" example.
const timestampLayout = "2006-01-02T15:04:05.000Z"

// Timestamp is an event time. It always marshals as RFC 3339 with
// milliseconds in UTC and accepts any RFC 3339 value when unmarshalling.
type Timestamp struct {
	time.Time
}

// NewTimestamp returns t truncated to milliseconds in UTC.
func NewTimestamp(t time.Time) Timestamp {
	return Timestamp{Time: t.UTC().Truncate(time.Millisecond)}
}

// MarshalJSON implements json.Marshaler.
func (t Timestamp) MarshalJSON() ([]byte, error) {
	return []byte(`"` + t.Time.UTC().Format(timestampLayout) + `"`), nil
}

// UnmarshalJSON implements json.Unmarshaler.
func (t *Timestamp) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("event: timestamp is not a string: %w", err)
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return fmt.Errorf("event: parse timestamp: %w", err)
	}
	t.Time = parsed
	return nil
}

var (
	crucibleIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)
	claudeIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	csSessionPattern  = regexp.MustCompile(`^cs_[0-9a-f]{16}$`)
	ccSessionPattern  = regexp.MustCompile(`^cc_[A-Za-z0-9_-]{1,128}$`)
)

// ValidCrucibleID reports whether id is a bare crucible session ID: 16
// lowercase hex characters, as returned by session.NewID and carried in
// CRUCIBLE_SESSION_ID.
func ValidCrucibleID(id string) bool {
	return crucibleIDPattern.MatchString(id)
}

// ValidClaudeSessionID reports whether id is safe to use inside a cc_ session
// identifier: letters, digits, underscore and hyphen, at most 128 characters.
func ValidClaudeSessionID(id string) bool {
	return claudeIDPattern.MatchString(id)
}

// CrucibleSession returns the event session identifier cs_<id>.
func CrucibleSession(id string) string {
	return "cs_" + id
}

// ClaudeSession returns the event session identifier cc_<id>.
func ClaudeSession(id string) string {
	return "cc_" + id
}

func validSession(s string) bool {
	return csSessionPattern.MatchString(s) || ccSessionPattern.MatchString(s)
}
