package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
)

const (
	testCrucibleID  = "0123456789abcdef"
	testClaudeID    = "00000000-0000-4000-8000-000000000000"
	testHarnessPID  = 4242
	testOtherPID    = 9999
	testFixturePath = "../../../testdata/hooks/claude"
)

var testNow = time.Date(2026, 11, 24, 14, 2, 12, 0, time.UTC)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join(testFixturePath, name)
	data, err := os.ReadFile(path) // #nosec G304 -- fixed testdata fixture path
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return data
}

func hostedContext() Context {
	return Context{
		CrucibleSessionID: testCrucibleID,
		HarnessPID:        testHarnessPID,
		Ancestors: []Ancestor{
			{PID: testHarnessPID, Command: "claude"},
			{PID: 1, Command: "go"},
		},
		Now: testNow,
	}
}

func TestConvertMapsEveryHook(t *testing.T) {
	cases := []struct {
		fixture string
		kind    event.Kind
		target  string
	}{
		{"session_start.json", event.KindSessionStart, ""},
		{"session_end.json", event.KindSessionEnd, ""},
		{"user_prompt_submit.json", event.KindPrompt, ""},
		{"pre_tool_use.json", event.KindToolStart, "Bash"},
		{"post_tool_use.json", event.KindToolEnd, "Bash"},
		{"post_tool_use_failure.json", event.KindToolEnd, "Bash"},
		{"subagent_start.json", event.KindSubagentStart, ""},
		{"subagent_stop.json", event.KindSubagentEnd, ""},
		{"stop.json", event.KindTurnEnd, ""},
	}

	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			result, err := Convert(loadFixture(t, tc.fixture), hostedContext())
			if err != nil {
				t.Fatalf("Convert: %v", err)
			}
			if result.Ignored {
				t.Fatalf("Convert ignored %s", tc.fixture)
			}
			ev := result.Event
			if ev == nil {
				t.Fatal("Convert returned no event")
			}
			if ev.V != event.Version {
				t.Errorf("v = %d, want %d", ev.V, event.Version)
			}
			if ev.Harness != Harness {
				t.Errorf("harness = %q, want %q", ev.Harness, Harness)
			}
			if ev.Source != Source {
				t.Errorf("source = %q, want %q", ev.Source, Source)
			}
			if ev.Kind != tc.kind {
				t.Errorf("kind = %q, want %q", ev.Kind, tc.kind)
			}
			if ev.Target != tc.target {
				t.Errorf("target = %q, want %q", ev.Target, tc.target)
			}
			if ev.Session != event.CrucibleSession(testCrucibleID) {
				t.Errorf("session = %q, want %q", ev.Session, event.CrucibleSession(testCrucibleID))
			}
			if ev.ParentSession != nil {
				t.Errorf("parent_session = %q, want nil", *ev.ParentSession)
			}
			if !ev.TS.Equal(testNow) {
				t.Errorf("ts = %v, want %v", ev.TS.Time, testNow)
			}
			if ev.Data[DataClaudeSessionID] != testClaudeID {
				t.Errorf("claude_session_id = %v, want %q", ev.Data[DataClaudeSessionID], testClaudeID)
			}
			if ev.Data[DataCwd] != "/home/user/project" {
				t.Errorf("cwd = %v", ev.Data[DataCwd])
			}
			if ev.Data[DataHookEventName] != result.HookEventName {
				t.Errorf("hook_event_name = %v, want %q", ev.Data[DataHookEventName], result.HookEventName)
			}
			if _, ok := ev.Data[DataTranscriptPath]; !ok {
				t.Errorf("data is missing transcript_path: %v", ev.Data)
			}
		})
	}
}

func TestConvertSessionStartData(t *testing.T) {
	result, err := Convert(loadFixture(t, "session_start.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	data := result.Event.Data
	if data[DataSource] != "startup" {
		t.Errorf("source = %v, want startup", data[DataSource])
	}
	if data[DataModel] != "claude-fable-5" {
		t.Errorf("model = %v", data[DataModel])
	}
}

func TestConvertSessionEndData(t *testing.T) {
	result, err := Convert(loadFixture(t, "session_end.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if got := result.Event.Data[DataReason]; got != "clear" {
		t.Errorf("reason = %v, want clear", got)
	}
}

func TestConvertPromptData(t *testing.T) {
	result, err := Convert(loadFixture(t, "user_prompt_submit.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if got := result.Event.Data[DataPrompt]; got != "List the files in this folder" {
		t.Errorf("prompt = %v", got)
	}
}

func TestConvertToolFields(t *testing.T) {
	result, err := Convert(loadFixture(t, "pre_tool_use.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	data := result.Event.Data
	if data[DataTool] != "Bash" {
		t.Errorf("tool = %v", data[DataTool])
	}
	input, ok := data[DataInput].(map[string]any)
	if !ok {
		t.Fatalf("input = %T, want an object", data[DataInput])
	}
	if input["command"] != "ls -la" {
		t.Errorf("input.command = %v", input["command"])
	}
	if data[DataToolUseID] != "toolu_000000000000000000000000" {
		t.Errorf("tool_use_id = %v", data[DataToolUseID])
	}

	result, err = Convert(loadFixture(t, "post_tool_use.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	data = result.Event.Data
	output, ok := data[DataOutput].(map[string]any)
	if !ok {
		t.Fatalf("output = %T, want an object", data[DataOutput])
	}
	if output["stdout"] != "README.md\nmain.go\n" {
		t.Errorf("output.stdout = %v", output["stdout"])
	}
	if data[DataDurationMS] != float64(12) {
		t.Errorf("duration_ms = %v, want 12", data[DataDurationMS])
	}

	result, err = Convert(loadFixture(t, "post_tool_use_failure.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	data = result.Event.Data
	if data[DataError] != "Command failed with exit code 1" {
		t.Errorf("error = %v", data[DataError])
	}
	if data[DataIsInterrupt] != false {
		t.Errorf("is_interrupt = %v, want false", data[DataIsInterrupt])
	}
}

func TestConvertSubagentFields(t *testing.T) {
	result, err := Convert(loadFixture(t, "subagent_start.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	data := result.Event.Data
	if data[DataAgentID] != "agent_0000000000000000" {
		t.Errorf("agent_id = %v", data[DataAgentID])
	}
	if data[DataAgentType] != "general-purpose" {
		t.Errorf("agent_type = %v", data[DataAgentType])
	}

	result, err = Convert(loadFixture(t, "subagent_stop.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if got := result.Event.Data[DataLastAssistantMessage]; got != "Done: the files are listed." {
		t.Errorf("last_assistant_message = %v", got)
	}
}

func TestConvertStopData(t *testing.T) {
	result, err := Convert(loadFixture(t, "stop.json"), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if got := result.Event.Data[DataLastAssistantMessage]; got != "All tasks are complete." {
		t.Errorf("last_assistant_message = %v", got)
	}
}

func TestSessionAttribution(t *testing.T) {
	fixture := loadFixture(t, "session_start.json")
	inheritedParent := event.CrucibleSession(testCrucibleID)
	claudeSession := event.ClaudeSession(testClaudeID)

	cases := []struct {
		name    string
		ctx     Context
		session string
		parent  *string
	}{
		{
			name: "hosted harness",
			ctx: Context{
				CrucibleSessionID: testCrucibleID,
				HarnessPID:        testHarnessPID,
				Ancestors:         []Ancestor{{PID: testHarnessPID, Command: "claude"}},
			},
			session: event.CrucibleSession(testCrucibleID),
		},
		{
			name: "child of hosted session",
			ctx: Context{
				CrucibleSessionID: testCrucibleID,
				HarnessPID:        testOtherPID,
				Ancestors:         []Ancestor{{PID: testHarnessPID, Command: "claude"}},
			},
			session: claudeSession,
			parent:  &inheritedParent,
		},
		{
			name: "standalone",
			ctx: Context{
				Ancestors: []Ancestor{{PID: testHarnessPID, Command: "claude"}},
			},
			session: claudeSession,
		},
		{
			name: "invalid inherited id is ignored",
			ctx: Context{
				CrucibleSessionID: "not-a-session",
				HarnessPID:        testHarnessPID,
				Ancestors:         []Ancestor{{PID: testHarnessPID, Command: "claude"}},
			},
			session: claudeSession,
		},
		{
			name: "owner is not the harness",
			ctx: Context{
				CrucibleSessionID: testCrucibleID,
				HarnessPID:        testHarnessPID,
				Ancestors:         []Ancestor{{PID: testOtherPID, Command: "claude"}},
			},
			session: claudeSession,
			parent:  &inheritedParent,
		},
		{
			name: "shells are skipped",
			ctx: Context{
				CrucibleSessionID: testCrucibleID,
				HarnessPID:        testHarnessPID,
				Ancestors: []Ancestor{
					{PID: 2, Command: "bash"},
					{PID: 3, Command: "sh"},
					{PID: testHarnessPID, Command: "claude"},
				},
			},
			session: event.CrucibleSession(testCrucibleID),
		},
		{
			name: "login shell is skipped",
			ctx: Context{
				CrucibleSessionID: testCrucibleID,
				HarnessPID:        testHarnessPID,
				Ancestors: []Ancestor{
					{PID: 2, Command: "-bash"},
					{PID: testHarnessPID, Command: "claude"},
				},
			},
			session: event.CrucibleSession(testCrucibleID),
		},
		{
			name: "more shells are skipped",
			ctx: Context{
				CrucibleSessionID: testCrucibleID,
				HarnessPID:        testHarnessPID,
				Ancestors: []Ancestor{
					{PID: 2, Command: "dash"},
					{PID: 3, Command: "zsh"},
					{PID: 4, Command: "ash"},
					{PID: 5, Command: "csh"},
					{PID: 6, Command: "tcsh"},
					{PID: testHarnessPID, Command: "claude"},
				},
			},
			session: event.CrucibleSession(testCrucibleID),
		},
		{
			name: "no non-shell ancestor",
			ctx: Context{
				CrucibleSessionID: testCrucibleID,
				HarnessPID:        testHarnessPID,
				Ancestors:         []Ancestor{{PID: 2, Command: "bash"}},
			},
			session: claudeSession,
			parent:  &inheritedParent,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := Convert(fixture, tc.ctx)
			if err != nil {
				t.Fatalf("Convert: %v", err)
			}
			ev := result.Event
			if ev.Session != tc.session {
				t.Errorf("session = %q, want %q", ev.Session, tc.session)
			}
			if tc.parent == nil {
				if ev.ParentSession != nil {
					t.Errorf("parent_session = %q, want nil", *ev.ParentSession)
				}
			} else if ev.ParentSession == nil || *ev.ParentSession != *tc.parent {
				t.Errorf("parent_session = %v, want %q", ev.ParentSession, *tc.parent)
			}
		})
	}
}

func TestConvertTruncatedBuildsMinimalEvent(t *testing.T) {
	result, err := ConvertTruncated(nil, testClaudeID, HookSessionStart, hostedContext())
	if err != nil {
		t.Fatalf("ConvertTruncated: %v", err)
	}
	if result.Event == nil {
		t.Fatal("ConvertTruncated returned no event")
	}
	ev := result.Event
	if ev.V != event.Version {
		t.Errorf("v = %d, want %d", ev.V, event.Version)
	}
	if ev.Kind != event.KindSessionStart {
		t.Errorf("kind = %q, want %q", ev.Kind, event.KindSessionStart)
	}
	if ev.Session != event.CrucibleSession(testCrucibleID) {
		t.Errorf("session = %q, want %q", ev.Session, event.CrucibleSession(testCrucibleID))
	}
	if ev.Harness != Harness || ev.Source != Source {
		t.Errorf("harness/source = %q/%q", ev.Harness, ev.Source)
	}
	if ev.Data[DataClaudeSessionID] != testClaudeID {
		t.Errorf("claude_session_id = %v", ev.Data[DataClaudeSessionID])
	}
	if ev.Data[DataHookEventName] != HookSessionStart {
		t.Errorf("hook_event_name = %v", ev.Data[DataHookEventName])
	}
	if ev.Data[DataTruncated] != true {
		t.Errorf("truncated = %v, want true", ev.Data[DataTruncated])
	}
	if !ev.TS.Equal(testNow) {
		t.Errorf("ts = %v, want %v", ev.TS.Time, testNow)
	}
}

func TestConvertTruncatedRejectsUnsafeSession(t *testing.T) {
	if _, err := ConvertTruncated(nil, "../not-a-session", HookSessionStart, hostedContext()); err == nil {
		t.Fatal("ConvertTruncated accepted an unsafe session ID")
	}
}

func TestConvertTruncatedIgnoresUnknownHook(t *testing.T) {
	result, err := ConvertTruncated(nil, testClaudeID, "Notification", hostedContext())
	if err != nil {
		t.Fatalf("ConvertTruncated: %v", err)
	}
	if !result.Ignored || result.Event != nil {
		t.Fatalf("unknown hook result = %+v, want ignored with no event", result)
	}
}

// TestConvertTruncatedSubagentStopAgentType checks that a truncated
// SubagentStop still applies the agent_type rule when the field survived the
// cut: a named agent is not internal, and last_assistant_message is not stored
// even when its value is complete.
func TestConvertTruncatedSubagentStopAgentType(t *testing.T) {
	raw := []byte(`{"session_id":"` + testClaudeID + `","hook_event_name":"SubagentStop","agent_id":"agent_0000000000000000","agent_type":"Explore","last_assistant_message":"Report ready","agent_transcript_path":"transcript.jsonl`)
	result, err := ConvertTruncated(raw, testClaudeID, HookSubagentStop, hostedContext())
	if err != nil {
		t.Fatalf("ConvertTruncated: %v", err)
	}
	data := result.Event.Data
	if data[DataInternal] == true {
		t.Error("a truncated SubagentStop with a named agent_type was marked internal")
	}
	if data[DataAgentType] != "Explore" {
		t.Errorf("agent_type = %v, want Explore", data[DataAgentType])
	}
	if data[DataAgentID] != "agent_0000000000000000" {
		t.Errorf("agent_id = %v", data[DataAgentID])
	}
	if _, ok := data[DataLastAssistantMessage]; ok {
		t.Errorf("a complete last_assistant_message was stored in a truncated event: %v", data[DataLastAssistantMessage])
	}
	if _, ok := data[DataAgentTranscriptPath]; ok {
		t.Errorf("a cut agent_transcript_path was stored: %v", data[DataAgentTranscriptPath])
	}
}

// TestConvertTruncatedSubagentStopInternal checks the internal-helper rule on
// a truncated payload. Absent or empty agent_type means the helper only when
// the scan reached the end of the object; a payload cut before agent_type is
// unreadable, so it must not be marked internal.
func TestConvertTruncatedSubagentStopInternal(t *testing.T) {
	cases := []struct {
		name         string
		raw          string
		wantInternal bool
	}{
		{
			name:         "absent in complete object",
			raw:          `{"session_id":"` + testClaudeID + `","hook_event_name":"SubagentStop","agent_id":"agent_0000000000000000"}`,
			wantInternal: true,
		},
		{
			name:         "empty",
			raw:          `{"session_id":"` + testClaudeID + `","hook_event_name":"SubagentStop","agent_id":"agent_0000000000000000","agent_type":"","last_assistant_message":"Report ready"}`,
			wantInternal: true,
		},
		{
			name:         "cut before agent_type",
			raw:          `{"session_id":"` + testClaudeID + `","hook_event_name":"SubagentStop","agent_id":"agent_0000000000000000","agent_t`,
			wantInternal: false,
		},
		{
			name:         "cut after agent_type key",
			raw:          `{"session_id":"` + testClaudeID + `","hook_event_name":"SubagentStop","agent_id":"agent_0000000000000000","agent_type"`,
			wantInternal: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := ConvertTruncated([]byte(tc.raw), testClaudeID, HookSubagentStop, hostedContext())
			if err != nil {
				t.Fatalf("ConvertTruncated: %v", err)
			}
			internal, hasInternal := result.Event.Data[DataInternal]
			if tc.wantInternal {
				if internal != true {
					t.Errorf("internal = %v, want true", internal)
				}
			} else if hasInternal {
				t.Errorf("internal = %v, want it unset for a payload cut before agent_type", internal)
			}
			if _, ok := result.Event.Data[DataLastAssistantMessage]; ok {
				t.Errorf("a last_assistant_message was stored in a truncated event: %v", result.Event.Data[DataLastAssistantMessage])
			}
		})
	}
}

// TestConvertTruncatedAgentMessagePrompt checks that a truncated prompt still
// gets the agent origin when its readable prefix carries the agent-message tag,
// and that the prompt itself is never stored, cut or complete.
func TestConvertTruncatedAgentMessagePrompt(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "cut",
			raw:  "{\"session_id\":\"" + testClaudeID + "\",\"hook_event_name\":\"UserPromptSubmit\",\"prompt\":\"<agent-message from=\\\"agent_0000000000000000\\\">Report ready",
		},
		{
			name: "complete",
			raw:  "{\"session_id\":\"" + testClaudeID + "\",\"hook_event_name\":\"UserPromptSubmit\",\"prompt\":\"<agent-message from=\\\"agent_0000000000000000\\\">Report ready\",\"cwd\":\"/cut",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := ConvertTruncated([]byte(tc.raw), testClaudeID, HookUserPromptSubmit, hostedContext())
			if err != nil {
				t.Fatalf("ConvertTruncated: %v", err)
			}
			data := result.Event.Data
			if data[DataOrigin] != OriginAgent {
				t.Errorf("origin = %v, want %q", data[DataOrigin], OriginAgent)
			}
			if data[DataFromAgentID] != "agent_0000000000000000" {
				t.Errorf("from_agent_id = %v", data[DataFromAgentID])
			}
			if _, ok := data[DataPrompt]; ok {
				t.Errorf("a prompt was stored in a truncated event: %v", data[DataPrompt])
			}
		})
	}
}

// TestConvertTruncatedTypedPrompt checks that a truncated typed prompt keeps
// the user origin and never stores the prompt, cut or complete.
func TestConvertTruncatedTypedPrompt(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "cut",
			raw:  `{"session_id":"` + testClaudeID + `","hook_event_name":"UserPromptSubmit","prompt":"Please list the files`,
		},
		{
			name: "complete",
			raw:  `{"session_id":"` + testClaudeID + `","hook_event_name":"UserPromptSubmit","prompt":"Please list the files","cwd":"/cut`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := ConvertTruncated([]byte(tc.raw), testClaudeID, HookUserPromptSubmit, hostedContext())
			if err != nil {
				t.Fatalf("ConvertTruncated: %v", err)
			}
			data := result.Event.Data
			if data[DataOrigin] != OriginUser {
				t.Errorf("origin = %v, want %q", data[DataOrigin], OriginUser)
			}
			if _, ok := data[DataFromAgentID]; ok {
				t.Errorf("from_agent_id = %v, want it omitted", data[DataFromAgentID])
			}
			if _, ok := data[DataPrompt]; ok {
				t.Errorf("a prompt was stored in a truncated event: %v", data[DataPrompt])
			}
		})
	}
}

// TestConvertTruncatedTaskNotificationPrompt checks that a truncated
// background-task notice keeps the system origin and never stores the prompt,
// cut or complete.
func TestConvertTruncatedTaskNotificationPrompt(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "cut",
			raw:  `{"session_id":"` + testClaudeID + `","hook_event_name":"UserPromptSubmit","prompt":"<task-notification>\n{\"status\":\"done\"}`,
		},
		{
			name: "complete",
			raw:  `{"session_id":"` + testClaudeID + `","hook_event_name":"UserPromptSubmit","prompt":"<task-notification>\n{\"status\":\"done\"}","cwd":"/cut`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := ConvertTruncated([]byte(tc.raw), testClaudeID, HookUserPromptSubmit, hostedContext())
			if err != nil {
				t.Fatalf("ConvertTruncated: %v", err)
			}
			data := result.Event.Data
			if data[DataOrigin] != OriginSystem {
				t.Errorf("origin = %v, want %q", data[DataOrigin], OriginSystem)
			}
			if _, ok := data[DataFromAgentID]; ok {
				t.Errorf("from_agent_id = %v, want it omitted", data[DataFromAgentID])
			}
			if _, ok := data[DataPrompt]; ok {
				t.Errorf("a prompt was stored in a truncated event: %v", data[DataPrompt])
			}
		})
	}
}

// TestScanJSONStringDecodesSurrogatePair checks that the truncated scanner
// decodes a UTF-16 surrogate pair escape into one rune. The input is built
// from byte values so no unicode escape appears in the Go source.
func TestScanJSONStringDecodesSurrogatePair(t *testing.T) {
	const backslash = byte(92)
	raw := []byte{'"'}
	raw = append(raw, backslash, 'u', 'd', '8', '3', 'd', backslash, 'u', 'd', 'e', '0', '0')
	raw = append(raw, '"')
	got, next, complete := scanJSONString(raw, 0)
	if !complete || next != len(raw) {
		t.Fatalf("scanJSONString = %q, %d, %v, want the whole string", got, next, complete)
	}
	if want := string(rune(0x1F600)); got != want {
		t.Errorf("decoded = %q, want %q", got, want)
	}
}

func TestConvertUnknownHookIsIgnored(t *testing.T) {
	raw := []byte(`{"session_id":"` + testClaudeID + `","hook_event_name":"Notification"}`)
	result, err := Convert(raw, hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if !result.Ignored {
		t.Fatal("Convert did not mark an unknown hook event as ignored")
	}
	if result.Event != nil {
		t.Error("Convert returned an event for an unknown hook")
	}
	if result.HookEventName != "Notification" {
		t.Errorf("HookEventName = %q, want Notification", result.HookEventName)
	}
	if result.Reason == "" {
		t.Error("ignored result has no reason")
	}
}

func TestConvertRequiredFields(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"missing hook_event_name", `{"session_id":"` + testClaudeID + `"}`},
		{"missing session_id", `{"hook_event_name":"SessionStart"}`},
		{"non-string session_id", `{"session_id":42,"hook_event_name":"SessionStart"}`},
		{"empty session_id", `{"session_id":"","hook_event_name":"SessionStart"}`},
		{"empty hook_event_name", `{"session_id":"` + testClaudeID + `","hook_event_name":""}`},
		{"unsafe session_id", `{"session_id":"with/slash","hook_event_name":"SessionStart"}`},
		{"invalid json", `{`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Convert([]byte(tc.raw), hostedContext()); err == nil {
				t.Fatal("Convert accepted a malformed payload")
			}
		})
	}
}

// convertRaw converts one invented payload and fails the test on an error, an
// ignored hook or a nil event.
func convertRaw(t *testing.T, raw string) Result {
	t.Helper()
	result, err := Convert([]byte(raw), hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if result.Ignored {
		t.Fatalf("Convert ignored the hook: %s", result.Reason)
	}
	if result.Event == nil {
		t.Fatal("Convert returned no event")
	}
	return result
}

func TestConvertCommonFieldsPassThrough(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want map[string]any
	}{
		{
			name: "tool call in a subagent",
			raw: `{
				"session_id": "` + testClaudeID + `",
				"hook_event_name": "PreToolUse",
				"tool_name": "Bash",
				"tool_input": {"command": "ls"},
				"tool_use_id": "toolu_000000000000000000000000",
				"prompt_id": "prompt_0001",
				"permission_mode": "default",
				"effort": "medium",
				"agent_id": "agent_0000000000000000",
				"agent_type": "general-purpose"
			}`,
			want: map[string]any{
				DataPromptID:       "prompt_0001",
				DataPermissionMode: "default",
				DataEffort:         "medium",
				DataAgentID:        "agent_0000000000000000",
				DataAgentType:      "general-purpose",
			},
		},
		{
			name: "stop",
			raw: `{
				"session_id": "` + testClaudeID + `",
				"hook_event_name": "Stop",
				"prompt_id": "prompt_0002",
				"permission_mode": "acceptEdits",
				"effort": "high",
				"last_assistant_message": "Done."
			}`,
			want: map[string]any{
				DataPromptID:       "prompt_0002",
				DataPermissionMode: "acceptEdits",
				DataEffort:         "high",
			},
		},
		{
			name: "subagent stop",
			raw: `{
				"session_id": "` + testClaudeID + `",
				"hook_event_name": "SubagentStop",
				"agent_id": "agent_0000000000000000",
				"agent_type": "Explore",
				"agent_transcript_path": "/tmp/agents/agent_0000000000000000.jsonl",
				"prompt_id": "prompt_0003",
				"permission_mode": "default",
				"effort": "low",
				"last_assistant_message": "Report ready."
			}`,
			want: map[string]any{
				DataPromptID:             "prompt_0003",
				DataPermissionMode:       "default",
				DataEffort:               "low",
				DataAgentID:              "agent_0000000000000000",
				DataAgentType:            "Explore",
				DataAgentTranscriptPath:  "/tmp/agents/agent_0000000000000000.jsonl",
				DataLastAssistantMessage: "Report ready.",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := convertRaw(t, tc.raw).Event.Data
			for key, want := range tc.want {
				if data[key] != want {
					t.Errorf("%s = %v, want %v", key, data[key], want)
				}
			}
		})
	}
}

func TestConvertOmitsEmptyAgentFields(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "absent on a main-session tool call",
			raw: `{
				"session_id": "` + testClaudeID + `",
				"hook_event_name": "PreToolUse",
				"tool_name": "Bash",
				"tool_input": {"command": "ls"}
			}`,
		},
		{
			name: "present but empty",
			raw: `{
				"session_id": "` + testClaudeID + `",
				"hook_event_name": "PostToolUse",
				"tool_name": "Bash",
				"tool_input": {"command": "ls"},
				"agent_id": "",
				"agent_type": ""
			}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := convertRaw(t, tc.raw).Event.Data
			for _, key := range []string{DataAgentID, DataAgentType} {
				if value, ok := data[key]; ok {
					t.Errorf("%s = %v, want it omitted", key, value)
				}
			}
		})
	}
}

func TestConvertSessionStartWithoutModel(t *testing.T) {
	raw := `{
		"session_id": "` + testClaudeID + `",
		"hook_event_name": "SessionStart",
		"source": "startup"
	}`
	data := convertRaw(t, raw).Event.Data
	if data[DataSource] != "startup" {
		t.Errorf("source = %v, want startup", data[DataSource])
	}
	if value, ok := data[DataModel]; ok {
		t.Errorf("model = %v, want it omitted for a claude -p child", value)
	}
	for _, key := range []string{DataPromptID, DataPermissionMode, DataEffort} {
		if value, ok := data[key]; ok {
			t.Errorf("%s = %v, want it omitted on SessionStart", key, value)
		}
	}
}

func TestConvertSessionEndReasons(t *testing.T) {
	for _, reason := range []string{"other", "prompt_input_exit", "clear"} {
		t.Run(reason, func(t *testing.T) {
			raw := `{
				"session_id": "` + testClaudeID + `",
				"hook_event_name": "SessionEnd",
				"reason": "` + reason + `",
				"prompt_id": "prompt_0004"
			}`
			result := convertRaw(t, raw)
			if result.Event.Kind != event.KindSessionEnd {
				t.Errorf("kind = %q, want %q", result.Event.Kind, event.KindSessionEnd)
			}
			if result.Event.Data[DataReason] != reason {
				t.Errorf("reason = %v, want %q", result.Event.Data[DataReason], reason)
			}
			if result.Event.Data[DataPromptID] != "prompt_0004" {
				t.Errorf("prompt_id = %v, want prompt_0004", result.Event.Data[DataPromptID])
			}
		})
	}
}

func TestConvertInternalHelperStop(t *testing.T) {
	cases := []struct {
		name         string
		agentType    string
		wantInternal bool
	}{
		{name: "empty agent_type", agentType: `"agent_type": "",`, wantInternal: true},
		{name: "absent agent_type", agentType: ``, wantInternal: true},
		{name: "real subagent", agentType: `"agent_type": "Explore",`, wantInternal: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{
				"session_id": "` + testClaudeID + `",
				"hook_event_name": "SubagentStop",
				"agent_id": "agent_0000000000000000",
				` + tc.agentType + `
				"agent_transcript_path": "/tmp/agents/agent_0000000000000000.jsonl",
				"prompt_id": "prompt_0005",
				"last_assistant_message": "Try asking me to run the tests."
			}`
			data := convertRaw(t, raw).Event.Data
			if data[DataAgentTranscriptPath] != "/tmp/agents/agent_0000000000000000.jsonl" {
				t.Errorf("agent_transcript_path = %v", data[DataAgentTranscriptPath])
			}
			if data[DataAgentID] != "agent_0000000000000000" {
				t.Errorf("agent_id = %v", data[DataAgentID])
			}
			internal, hasInternal := data[DataInternal]
			if tc.wantInternal {
				if internal != true {
					t.Errorf("internal = %v, want true", internal)
				}
				if _, ok := data[DataLastAssistantMessage]; ok {
					t.Error("internal helper stop kept last_assistant_message")
				}
				return
			}
			if hasInternal {
				t.Errorf("real subagent stop has internal = %v", internal)
			}
			if data[DataLastAssistantMessage] != "Try asking me to run the tests." {
				t.Errorf("last_assistant_message = %v", data[DataLastAssistantMessage])
			}
		})
	}
}

func TestConvertAgentMessagePrompt(t *testing.T) {
	cases := []struct {
		name       string
		prompt     string
		wantOrigin string
		wantFrom   string
	}{
		{
			name:       "well formed tag",
			prompt:     `<agent-message from="agent_0000000000000000">Report ready</agent-message>`,
			wantOrigin: OriginAgent,
			wantFrom:   "agent_0000000000000000",
		},
		{
			name:       "no closing quote",
			prompt:     `<agent-message from="agent_0000000000000000>Report ready`,
			wantOrigin: OriginAgent,
		},
		{
			name:       "empty id",
			prompt:     `<agent-message from="">Report ready</agent-message>`,
			wantOrigin: OriginAgent,
		},
		{
			name:       "overlong id",
			prompt:     `<agent-message from="` + strings.Repeat("a", 129) + `">Report ready</agent-message>`,
			wantOrigin: OriginAgent,
		},
		{
			name:       "id with a space",
			prompt:     `<agent-message from="agent 0001">Report ready</agent-message>`,
			wantOrigin: OriginAgent,
		},
		{
			name:       "id with an angle bracket",
			prompt:     `<agent-message from="agent<0001>">Report ready</agent-message>`,
			wantOrigin: OriginAgent,
		},
		{
			name:       "typed prompt",
			prompt:     "Please list the files",
			wantOrigin: OriginUser,
		},
		{
			name:       "task notification",
			prompt:     "<task-notification>\n{\"status\":\"done\"}\n</task-notification>",
			wantOrigin: OriginSystem,
		},
		{
			name:       "task notification tag later",
			prompt:     "Please check <task-notification> output",
			wantOrigin: OriginUser,
		},
		{
			name:       "different tag",
			prompt:     `<agent-message to="agent_0000000000000000">Report ready</agent-message>`,
			wantOrigin: OriginUser,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.prompt)
			if err != nil {
				t.Fatalf("marshal prompt: %v", err)
			}
			raw := `{
				"session_id": "` + testClaudeID + `",
				"hook_event_name": "UserPromptSubmit",
				"prompt": ` + string(encoded) + `,
				"prompt_id": "prompt_0006"
			}`
			data := convertRaw(t, raw).Event.Data
			if data[DataOrigin] != tc.wantOrigin {
				t.Errorf("origin = %v, want %q", data[DataOrigin], tc.wantOrigin)
			}
			if tc.wantFrom == "" {
				if value, ok := data[DataFromAgentID]; ok {
					t.Errorf("from_agent_id = %v, want it omitted", value)
				}
				return
			}
			if data[DataFromAgentID] != tc.wantFrom {
				t.Errorf("from_agent_id = %v, want %q", data[DataFromAgentID], tc.wantFrom)
			}
		})
	}
}

func TestConvertPromptWithoutPromptFieldIsUser(t *testing.T) {
	raw := `{
		"session_id": "` + testClaudeID + `",
		"hook_event_name": "UserPromptSubmit",
		"prompt_id": "prompt_0007"
	}`
	data := convertRaw(t, raw).Event.Data
	if data[DataOrigin] != OriginUser {
		t.Errorf("origin = %v, want %q", data[DataOrigin], OriginUser)
	}
	if _, ok := data[DataPrompt]; ok {
		t.Error("prompt was stored although the payload had none")
	}
}

func TestConvertStopWithUnseenPromptID(t *testing.T) {
	raw := `{
		"session_id": "` + testClaudeID + `",
		"hook_event_name": "Stop",
		"prompt_id": "prompt_never_seen",
		"last_assistant_message": "Answer."
	}`
	result := convertRaw(t, raw)
	if result.Event.Kind != event.KindTurnEnd {
		t.Errorf("kind = %q, want %q", result.Event.Kind, event.KindTurnEnd)
	}
	if result.Event.Data[DataPromptID] != "prompt_never_seen" {
		t.Errorf("prompt_id = %v, want prompt_never_seen", result.Event.Data[DataPromptID])
	}
}

func TestConvertPromptFollowedByPrompt(t *testing.T) {
	first := `{
		"session_id": "` + testClaudeID + `",
		"hook_event_name": "UserPromptSubmit",
		"prompt": "first",
		"prompt_id": "prompt_a"
	}`
	second := `{
		"session_id": "` + testClaudeID + `",
		"hook_event_name": "UserPromptSubmit",
		"prompt": "second",
		"prompt_id": "prompt_b"
	}`
	a := convertRaw(t, first)
	b := convertRaw(t, second)
	if a.Event.Kind != event.KindPrompt || b.Event.Kind != event.KindPrompt {
		t.Fatalf("kinds = %q and %q, want prompt twice", a.Event.Kind, b.Event.Kind)
	}
	if a.Event.Data[DataPromptID] != "prompt_a" || b.Event.Data[DataPromptID] != "prompt_b" {
		t.Errorf("prompt_ids = %v and %v, want prompt_a and prompt_b",
			a.Event.Data[DataPromptID], b.Event.Data[DataPromptID])
	}
}

func TestConvertIgnoresUnknownFields(t *testing.T) {
	raw := `{
		"session_id": "` + testClaudeID + `",
		"hook_event_name": "PreToolUse",
		"tool_name": "Read",
		"tool_input": {"file_path": "/tmp/project/main.go"},
		"scratchpad_dir": "/tmp/scratch",
		"session_crons": [],
		"background_tasks": [],
		"stop_hook_active": true,
		"some_new_field": {"nested": true}
	}`
	data := convertRaw(t, raw).Event.Data
	for _, key := range []string{"scratchpad_dir", "session_crons", "background_tasks", "stop_hook_active", "some_new_field"} {
		if value, ok := data[key]; ok {
			t.Errorf("unknown field %q was copied into data: %v", key, value)
		}
	}
}

func TestConvertDropsWrongOptionalTypes(t *testing.T) {
	raw := []byte(`{
		"session_id": "` + testClaudeID + `",
		"hook_event_name": "PostToolUse",
		"cwd": 42,
		"transcript_path": ["not", "a", "string"],
		"tool_name": "Bash",
		"tool_input": "a string is allowed as any JSON",
		"duration_ms": "12",
		"tool_use_id": 7,
		"unknown_field": {"ignored": true}
	}`)
	result, err := Convert(raw, hostedContext())
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	data := result.Event.Data
	if data[DataCwd] != "" {
		t.Errorf("cwd = %v, want empty for a non-string", data[DataCwd])
	}
	if data[DataTranscriptPath] != "" {
		t.Errorf("transcript_path = %v, want empty for a non-string", data[DataTranscriptPath])
	}
	if _, ok := data[DataDurationMS]; ok {
		t.Errorf("duration_ms was kept despite being a string: %v", data[DataDurationMS])
	}
	if _, ok := data[DataToolUseID]; ok {
		t.Errorf("tool_use_id was kept despite being a number: %v", data[DataToolUseID])
	}
	if data[DataInput] != "a string is allowed as any JSON" {
		t.Errorf("input = %v", data[DataInput])
	}
	if _, ok := data["unknown_field"]; ok {
		t.Error("unknown field was copied into data")
	}
}
