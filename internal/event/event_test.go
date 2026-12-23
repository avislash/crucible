package event

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func validEvent() Event {
	parent := CrucibleSession("0123456789abcdef")
	return Event{
		V:             Version,
		ID:            NewID(),
		TS:            NewTimestamp(time.Date(2026, 11, 24, 14, 2, 12, 345678901, time.UTC)),
		Machine:       "laptop",
		Session:       CrucibleSession("0123456789abcdef"),
		ParentSession: &parent,
		Harness:       "claude-code",
		Kind:          KindToolStart,
		Source:        "claude",
		Target:        "Bash",
		Data:          map[string]any{"tool": "Bash", "input": map[string]any{"command": "ls"}},
	}
}

func TestValidateAcceptsEveryKind(t *testing.T) {
	for kind := range knownKinds {
		ev := validEvent()
		ev.Kind = kind
		if err := ev.Validate(); err != nil {
			t.Errorf("Validate(%s) = %v, want nil", kind, err)
		}
	}
}

func TestValidateAcceptsGapReasons(t *testing.T) {
	for _, reason := range []string{
		"size", "age", "queue", "limit", "write",
		"rejected", "hub-rejected", "corrupt", "incomplete", "late", "shutdown", "unrecorded",
	} {
		gap := validEvent()
		gap.Kind = KindGap
		gap.Data["reason"] = reason
		if err := gap.Validate(); err != nil {
			t.Errorf("Validate(gap reason %q) = %v, want nil", reason, err)
		}
	}

	gap := validEvent()
	gap.Kind = KindGap
	gap.Data["reason"] = "bogus"
	if err := gap.Validate(); err == nil {
		t.Error("Validate accepted an unknown gap reason")
	}
	gap.Data["reason"] = 1
	if err := gap.Validate(); err == nil {
		t.Error("Validate accepted a non-string gap reason")
	}
}

func TestValidateRejectsBadEvents(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Event)
	}{
		{"version zero", func(e *Event) { e.V = 0 }},
		{"version two", func(e *Event) { e.V = 2 }},
		{"missing id prefix", func(e *Event) { e.ID = strings.TrimPrefix(e.ID, "evt_") }},
		{"short id", func(e *Event) { e.ID = "evt_01J" }},
		{"bad id characters", func(e *Event) { e.ID = "evt_" + strings.Repeat("I", 26) }},
		{"zero ts", func(e *Event) { e.TS = Timestamp{} }},
		{"empty machine", func(e *Event) { e.Machine = "" }},
		{"uppercase crucible session", func(e *Event) { e.Session = "cs_0123456789ABCDEF" }},
		{"short crucible session", func(e *Event) { e.Session = "cs_0123" }},
		{"empty claude session", func(e *Event) { e.Session = "cc_" }},
		{"long claude session", func(e *Event) { e.Session = "cc_" + strings.Repeat("a", 129) }},
		{"unknown session prefix", func(e *Event) { e.Session = "xx_0123456789abcdef" }},
		{"bad parent", func(e *Event) { bad := "nope"; e.ParentSession = &bad }},
		{"empty harness", func(e *Event) { e.Harness = "" }},
		{"unknown kind", func(e *Event) { e.Kind = "bogus" }},
		{"empty source", func(e *Event) { e.Source = "" }},
		{"nil data", func(e *Event) { e.Data = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := validEvent()
			tc.mutate(&ev)
			if err := ev.Validate(); err == nil {
				t.Fatal("Validate accepted an invalid event")
			}
		})
	}
}

func TestValidateSessionlessRules(t *testing.T) {
	gap := validEvent()
	gap.Kind = KindGap
	gap.Session = ""
	if err := gap.Validate(); err != nil {
		t.Fatalf("Validate(sessionless gap) = %v, want nil", err)
	}

	// The gateway may leave a model call unlinked, but only by saying so.
	for _, kind := range []Kind{KindModelRequest, KindModelResponse, KindToolIntent} {
		ev := validEvent()
		ev.Kind = kind
		ev.Session = ""
		ev.Data = map[string]any{"unlinked": true}
		if err := ev.Validate(); err != nil {
			t.Errorf("Validate(unlinked %s) = %v, want nil", kind, err)
		}

		ev.Data = map[string]any{}
		if err := ev.Validate(); err == nil {
			t.Errorf("Validate(%s) accepted an empty session without data.unlinked", kind)
		}

		ev.Data = map[string]any{"unlinked": "true"}
		if err := ev.Validate(); err == nil {
			t.Errorf("Validate(%s) accepted a non-bool data.unlinked", kind)
		}
	}

	for _, kind := range []Kind{
		KindSessionStart, KindSessionEnd, KindPrompt, KindToolStart,
		KindToolEnd, KindSubagentStart, KindSubagentEnd, KindTurnEnd,
		KindApprovalRequest, KindApprovalDecision, KindContext, KindMetric,
	} {
		ev := validEvent()
		ev.Kind = kind
		ev.Session = ""
		if err := ev.Validate(); err == nil {
			t.Errorf("Validate(%s) accepted an empty session", kind)
		}
	}

	gap.Session = "bogus"
	if err := gap.Validate(); err == nil {
		t.Error("Validate(gap with an invalid non-empty session) accepted it")
	}
}

func TestSessionlessGapEncodesAsNull(t *testing.T) {
	gap := validEvent()
	gap.Kind = KindGap
	gap.Session = ""
	data, err := json.Marshal(gap)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	value, ok := decoded["session"]
	if !ok || value != nil {
		t.Errorf("session = %v (present %v), want null", value, ok)
	}

	var back Event
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("Unmarshal event: %v", err)
	}
	if back.Session != "" {
		t.Errorf("decoded session = %q, want empty", back.Session)
	}

	// Every other kind still carries its session as a string.
	normal := validEvent()
	data, err = json.Marshal(normal)
	if err != nil {
		t.Fatalf("Marshal normal: %v", err)
	}
	decoded = nil
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal normal: %v", err)
	}
	if decoded["session"] != normal.Session {
		t.Errorf("normal session = %v, want %q", decoded["session"], normal.Session)
	}
}

func TestValidateAllowsExtraDataFields(t *testing.T) {
	ev := validEvent()
	ev.Data["unknown_field"] = map[string]any{"anything": []any{1, true, nil}}
	if err := ev.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateClaudeSessionIDs(t *testing.T) {
	for _, id := range []string{
		"cc_a",
		"cc_" + strings.Repeat("a", 128),
		"cc_01234567-89ab-cdef-0123-456789abcdef",
		"cc_with_underscore-and-hyphen",
	} {
		ev := validEvent()
		ev.Session = id
		if err := ev.Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", id, err)
		}
	}
}

func TestNewIDIsPrefixedUniqueAndOrdered(t *testing.T) {
	const count = 1000
	previous := ""
	for i := 0; i < count; i++ {
		id := NewID()
		if !strings.HasPrefix(id, "evt_") {
			t.Fatalf("id %q does not start with evt_", id)
		}
		if len(id) != len("evt_")+26 {
			t.Fatalf("id %q has length %d, want %d", id, len(id), len("evt_")+26)
		}
		if !validEventID(id) {
			t.Fatalf("id %q does not validate", id)
		}
		if previous != "" && id <= previous {
			t.Fatalf("ids are not increasing: %q then %q", previous, id)
		}
		previous = id
	}
}

func TestTimestampMarshalsWithMillisecondsUTC(t *testing.T) {
	ts := NewTimestamp(time.Date(2026, 11, 24, 14, 2, 12, 345678901, time.UTC))
	data, err := json.Marshal(ts)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	const want = `"2026-11-24T14:02:12.345Z"`
	if string(data) != want {
		t.Errorf("marshalled timestamp = %s, want %s", data, want)
	}

	// A non-UTC input still serialises in UTC.
	loc := time.FixedZone("elsewhere", -7*60*60)
	ts = NewTimestamp(time.Date(2026, 11, 24, 7, 2, 12, 0, loc))
	data, err = json.Marshal(ts)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	const wantUTC = `"2026-11-24T14:02:12.000Z"`
	if string(data) != wantUTC {
		t.Errorf("marshalled non-UTC timestamp = %s, want %s", data, wantUTC)
	}
}

func TestTimestampUnmarshal(t *testing.T) {
	var ts Timestamp
	if err := json.Unmarshal([]byte(`"2026-11-24T14:02:12.345678Z"`), &ts); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	want := time.Date(2026, 11, 24, 14, 2, 12, 345678000, time.UTC)
	if !ts.Equal(want) {
		t.Errorf("unmarshalled timestamp = %v, want %v", ts.Time, want)
	}
	if err := json.Unmarshal([]byte(`123`), &ts); err == nil {
		t.Error("Unmarshal accepted a non-string timestamp")
	}
	if err := json.Unmarshal([]byte(`"not a time"`), &ts); err == nil {
		t.Error("Unmarshal accepted an invalid timestamp")
	}
}

func TestEventJSONShape(t *testing.T) {
	ev := validEvent()
	ev.Span = nil
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, key := range []string{"v", "id", "ts", "machine", "session", "parent_session", "harness", "kind", "source", "target", "data"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("JSON is missing %q: %s", key, data)
		}
	}
	if _, ok := decoded["span"]; ok {
		t.Errorf("nil span was not omitted: %s", data)
	}
	if decoded["ts"] != "2026-11-24T14:02:12.345Z" {
		t.Errorf("ts = %v, want milliseconds in UTC", decoded["ts"])
	}

	ev.ParentSession = nil
	data, err = json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	decoded = nil
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	value, ok := decoded["parent_session"]
	if !ok || value != nil {
		t.Errorf("parent_session = %v (present %v), want null", value, ok)
	}
}

func TestSessionHelpers(t *testing.T) {
	if got := CrucibleSession("0123456789abcdef"); got != "cs_0123456789abcdef" {
		t.Errorf("CrucibleSession = %q", got)
	}
	if got := ClaudeSession("abc-def"); got != "cc_abc-def" {
		t.Errorf("ClaudeSession = %q", got)
	}
	if !ValidCrucibleID("0123456789abcdef") {
		t.Error("ValidCrucibleID rejected a valid id")
	}
	for _, bad := range []string{"", "0123456789ABCDEF", "0123456789abcde", "0123456789abcdef0", "cs_0123456789abcdef"} {
		if ValidCrucibleID(bad) {
			t.Errorf("ValidCrucibleID(%q) = true, want false", bad)
		}
	}
	if !ValidClaudeSessionID("abc_DEF-123") {
		t.Error("ValidClaudeSessionID rejected a valid id")
	}
	for _, bad := range []string{"", "with space", "with/slash", strings.Repeat("a", 129)} {
		if ValidClaudeSessionID(bad) {
			t.Errorf("ValidClaudeSessionID(%q) = true, want false", bad)
		}
	}
}

func TestShortHostname(t *testing.T) {
	cases := map[string]string{
		"laptop":             "laptop",
		"laptop.example.com": "laptop",
		"":                   "unknown",
	}
	for in, want := range cases {
		if got := ShortHostname(in); got != want {
			t.Errorf("ShortHostname(%q) = %q, want %q", in, got, want)
		}
	}
	if Machine() == "" {
		t.Error("Machine returned an empty name")
	}
}
