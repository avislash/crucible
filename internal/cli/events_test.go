package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/outbox"
)

func testEvent(kind event.Kind, target string, data map[string]any) event.Event {
	return event.Event{
		V:       event.Version,
		TS:      event.NewTimestamp(time.Date(2026, 11, 24, 14, 2, 12, 0, time.UTC)),
		Session: event.CrucibleSession("0123456789abcdef"),
		Harness: "claude-code",
		Kind:    kind,
		Source:  "claude",
		Target:  target,
		Data:    data,
	}
}

func TestFormatEventIsOneTruncatedLine(t *testing.T) {
	ev := testEvent(event.KindToolStart, "Bash", map[string]any{
		"tool":  "Bash",
		"input": map[string]any{"command": "ls -la\nrm -rf /"},
	})
	line := formatEvent(ev, 80)
	if strings.ContainsAny(line, "\r\n") {
		t.Errorf("formatEvent returned more than one line: %q", line)
	}
	for _, want := range []string{"tool.start", "Bash", "ls -la"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q does not contain %q", line, want)
		}
	}
	if got := len([]rune(line)); got > 80 {
		t.Errorf("line has %d runes, want at most 80: %q", got, line)
	}

	short := formatEvent(ev, 20)
	if got := len([]rune(short)); got > 20 {
		t.Errorf("short line has %d runes, want at most 20: %q", got, short)
	}
	if !strings.HasSuffix(short, "…") {
		t.Errorf("short line %q does not end with an ellipsis", short)
	}
}

func TestFormatEventSanitizesControlCharacters(t *testing.T) {
	ev := testEvent(event.KindPrompt, "", map[string]any{
		"prompt": "hello\x1b[31mred\x07\nsecond line",
	})
	line := formatEvent(ev, 200)
	if strings.ContainsAny(line, "\x1b\x07\r\n") {
		t.Errorf("line still contains control characters: %q", line)
	}
	if !strings.Contains(line, "hello") {
		t.Errorf("line lost the prompt text: %q", line)
	}
}

func TestEventSummary(t *testing.T) {
	cases := []struct {
		name string
		ev   event.Event
		want string
	}{
		{
			name: "prompt first line",
			ev:   testEvent(event.KindPrompt, "", map[string]any{"prompt": "first line\nsecond line"}),
			want: "first line",
		},
		{
			name: "prompt skips leading blank lines",
			ev:   testEvent(event.KindPrompt, "", map[string]any{"prompt": "\n\n  \nhello\nworld"}),
			want: "hello",
		},
		{
			name: "turn end skips leading blank lines",
			ev:   testEvent(event.KindTurnEnd, "", map[string]any{"last_assistant_message": "\r\n \nAll done.\nDetails."}),
			want: "All done.",
		},
		{
			name: "tool error skips leading blank lines",
			ev:   testEvent(event.KindToolEnd, "Bash", map[string]any{"error": "\n\n  \nexit code 1\nmore"}),
			want: "error: exit code 1",
		},
		{
			name: "tool command",
			ev:   testEvent(event.KindToolStart, "Bash", map[string]any{"input": map[string]any{"command": "go test ./..."}}),
			want: "go test ./...",
		},
		{
			name: "tool file path",
			ev:   testEvent(event.KindToolStart, "Read", map[string]any{"input": map[string]any{"file_path": "/home/user/project/main.go"}}),
			want: "/home/user/project/main.go",
		},
		{
			name: "tool string input",
			ev:   testEvent(event.KindToolStart, "Task", map[string]any{"input": "do the thing"}),
			want: "do the thing",
		},
		{
			name: "tool name fallback",
			ev:   testEvent(event.KindToolStart, "Bash", map[string]any{"tool": "Bash"}),
			want: "Bash",
		},
		{
			name: "tool error",
			ev:   testEvent(event.KindToolEnd, "Bash", map[string]any{"error": "exit code 1\nmore"}),
			want: "error: exit code 1",
		},
		{
			name: "session start source",
			ev:   testEvent(event.KindSessionStart, "", map[string]any{"source": "startup"}),
			want: "startup",
		},
		{
			name: "session end reason",
			ev:   testEvent(event.KindSessionEnd, "", map[string]any{"reason": "clear"}),
			want: "clear",
		},
		{
			name: "subagent type",
			ev:   testEvent(event.KindSubagentStart, "", map[string]any{"agent_type": "general-purpose"}),
			want: "general-purpose",
		},
		{
			name: "subagent id fallback",
			ev:   testEvent(event.KindSubagentEnd, "", map[string]any{"agent_id": "agent_1"}),
			want: "agent_1",
		},
		{
			name: "turn end message",
			ev:   testEvent(event.KindTurnEnd, "", map[string]any{"last_assistant_message": "All done.\nDetails."}),
			want: "All done.",
		},
		{
			name: "gap reason and count",
			ev:   testEvent(event.KindGap, "", map[string]any{"reason": "late", "dropped": float64(7)}),
			want: "late ×7",
		},
		{
			name: "gap without reason",
			ev:   testEvent(event.KindGap, "", map[string]any{"dropped": 3}),
			want: "unknown ×3",
		},
		{
			name: "unknown kind",
			ev:   testEvent(event.KindMetric, "", nil),
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := eventSummary(tc.ev); got != tc.want {
				t.Errorf("eventSummary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatEventShowsGapReasonAndCount(t *testing.T) {
	ev := testEvent(event.KindGap, "", map[string]any{"reason": "late", "dropped": float64(7)})
	line := formatEvent(ev, 160)
	if !strings.Contains(line, "gap") {
		t.Errorf("line %q does not show the gap kind", line)
	}
	if !strings.Contains(line, "late ×7") {
		t.Errorf("line %q does not show the reason and count", line)
	}
}

func TestFormatEventMarksAgentPrompt(t *testing.T) {
	agent := testEvent(event.KindPrompt, "", map[string]any{
		"prompt":        "Report ready",
		"origin":        "agent",
		"from_agent_id": "agent_0000000000000000",
	})
	line := formatEvent(agent, 120)
	if !strings.Contains(line, "prompt (agent)") {
		t.Errorf("line %q does not mark the agent prompt", line)
	}

	typed := testEvent(event.KindPrompt, "", map[string]any{
		"prompt": "List the files",
		"origin": "user",
	})
	if strings.Contains(formatEvent(typed, 120), "prompt (agent)") {
		t.Errorf("typed prompt was marked as an agent prompt")
	}
}

func TestFormatEventMarksSystemPrompt(t *testing.T) {
	system := testEvent(event.KindPrompt, "", map[string]any{
		"prompt": "<task-notification>\n{\"status\":\"done\"}\n</task-notification>",
		"origin": "system",
	})
	line := formatEvent(system, 160)
	if !strings.Contains(line, "prompt (system)") {
		t.Errorf("line %q does not mark the system prompt", line)
	}
	if strings.Contains(line, "prompt (agent)") {
		t.Errorf("system prompt was marked as an agent prompt: %q", line)
	}
}

func TestFormatEventMarksSubagentToolCall(t *testing.T) {
	toolData := func(agentID string) map[string]any {
		data := map[string]any{
			"tool":  "Bash",
			"input": map[string]any{"command": "ls"},
		}
		if agentID != "" {
			data["agent_id"] = agentID
		}
		return data
	}

	subStart := testEvent(event.KindToolStart, "Bash", toolData("agent_0000000000000000"))
	if line := formatEvent(subStart, 160); !strings.Contains(line, "tool.start (sub)") {
		t.Errorf("subagent tool.start line %q is not marked", line)
	}

	subEnd := testEvent(event.KindToolEnd, "Bash", toolData("agent_0000000000000000"))
	if line := formatEvent(subEnd, 160); !strings.Contains(line, "tool.end (sub)") {
		t.Errorf("subagent tool.end line %q is not marked", line)
	}

	mainStart := testEvent(event.KindToolStart, "Bash", toolData(""))
	if line := formatEvent(mainStart, 160); strings.Contains(line, "(sub)") {
		t.Errorf("main-session tool.start line %q was marked as a subagent call", line)
	}

	emptyID := testEvent(event.KindToolEnd, "Bash", toolData(""))
	emptyID.Data["agent_id"] = ""
	if line := formatEvent(emptyID, 160); strings.Contains(line, "(sub)") {
		t.Errorf("tool.end with an empty agent_id was marked as a subagent call: %q", line)
	}
}

// TestFormatEventKindColumnAligns checks that every kind label, including the
// longest ones, leaves the target column at the same position.
func TestFormatEventKindColumnAligns(t *testing.T) {
	prompt := func(origin string) event.Event {
		return testEvent(event.KindPrompt, "TARGETTOKEN", map[string]any{
			"prompt": "SUMMARYTOKEN",
			"origin": origin,
		})
	}
	tool := func(kind event.Kind, agentID string) event.Event {
		data := map[string]any{"input": map[string]any{"command": "SUMMARYTOKEN"}}
		if agentID != "" {
			data["agent_id"] = agentID
		}
		return testEvent(kind, "TARGETTOKEN", data)
	}
	events := []event.Event{
		prompt("user"),
		prompt("agent"),
		prompt("system"),
		testEvent(event.KindSessionStart, "TARGETTOKEN", map[string]any{"source": "SUMMARYTOKEN"}),
		testEvent(event.KindSessionEnd, "TARGETTOKEN", map[string]any{"reason": "SUMMARYTOKEN"}),
		tool(event.KindToolIntent, ""),
		tool(event.KindToolStart, ""),
		tool(event.KindToolStart, "agent_0000000000000000"),
		tool(event.KindToolEnd, ""),
		tool(event.KindToolEnd, "agent_0000000000000000"),
		testEvent(event.KindSubagentStart, "TARGETTOKEN", map[string]any{"agent_type": "SUMMARYTOKEN"}),
		testEvent(event.KindSubagentEnd, "TARGETTOKEN", map[string]any{"agent_type": "SUMMARYTOKEN"}),
		testEvent(event.KindTurnEnd, "TARGETTOKEN", map[string]any{"last_assistant_message": "SUMMARYTOKEN"}),
		testEvent(event.KindGap, "TARGETTOKEN", nil),
		testEvent(event.KindModelRequest, "TARGETTOKEN", nil),
		testEvent(event.KindModelResponse, "TARGETTOKEN", nil),
		testEvent(event.KindApprovalRequest, "TARGETTOKEN", nil),
		testEvent(event.KindApprovalDecision, "TARGETTOKEN", nil),
		testEvent(event.KindContext, "TARGETTOKEN", nil),
		testEvent(event.KindMetric, "TARGETTOKEN", nil),
	}

	column := -1
	for _, ev := range events {
		line := formatEvent(ev, 200)
		idx := strings.Index(line, "TARGETTOKEN")
		if idx < 0 {
			t.Fatalf("kind %q produced a line without the target: %q", displayKind(ev), line)
		}
		if column < 0 {
			column = idx
		} else if idx != column {
			t.Errorf("kind %q puts the target at column %d, want %d: %q", displayKind(ev), idx, column, line)
		}
	}
}

func TestEventsHidesInternalByDefault(t *testing.T) {
	ob := newCLIOutbox(t)
	base := time.Date(2026, 11, 24, 14, 2, 12, 0, time.UTC)

	internal := cliEvent(0, base)
	internal.Kind = event.KindSubagentEnd
	internal.Data = map[string]any{"internal": true, "agent_id": "agent_0000000000000000"}
	normal := cliEvent(1, base.Add(time.Second))
	storeCLI(t, ob, []event.Event{internal, normal})

	stdout, stderr, code := runCLI(t, t.TempDir(), t.TempDir(), "events")
	if code != 0 {
		t.Fatalf("events exit = %d, want 0; stderr = %q", code, stderr)
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "p1") {
		t.Errorf("default view = %q, want only the non-internal event", stdout)
	}

	stdout, stderr, code = runCLI(t, t.TempDir(), t.TempDir(), "events", "--all")
	if code != 0 {
		t.Fatalf("events --all exit = %d, want 0; stderr = %q", code, stderr)
	}
	lines = strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("events --all printed %d lines, want 2: %q", len(lines), stdout)
	}

	// --json is not the text view: it prints every event, internal or not.
	stdout, stderr, code = runCLI(t, t.TempDir(), t.TempDir(), "events", "--json")
	if code != 0 {
		t.Fatalf("events --json exit = %d, want 0; stderr = %q", code, stderr)
	}
	lines = strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("events --json printed %d lines, want 2: %q", len(lines), stdout)
	}
}

func TestShortSession(t *testing.T) {
	if got := shortSession("cs_0123"); got != "cs_0123" {
		t.Errorf("shortSession(short) = %q", got)
	}
	long := event.CrucibleSession("0123456789abcdef")
	got := shortSession(long)
	if len([]rune(got)) != 12 || !strings.HasSuffix(got, "…") {
		t.Errorf("shortSession(long) = %q, want 12 characters ending in an ellipsis", got)
	}
}

func TestTruncateLine(t *testing.T) {
	if got := truncateLine("abc", 10); got != "abc" {
		t.Errorf("truncateLine short = %q", got)
	}
	if got := truncateLine("abcdef", 6); got != "abcdef" {
		t.Errorf("truncateLine exact = %q", got)
	}
	if got := truncateLine("abcdef", 4); got != "abc…" {
		t.Errorf("truncateLine long = %q, want abc…", got)
	}
	if got := truncateLine("abcdef", 1); got != "…" {
		t.Errorf("truncateLine width 1 = %q, want …", got)
	}
	// Display width, not rune count: CJK characters take two columns.
	if got := truncateLine("日本語", 5); got != "日本…" {
		t.Errorf("truncateLine CJK width 5 = %q, want 日本…", got)
	}
	if got := truncateLine("日本語", 6); got != "日本語" {
		t.Errorf("truncateLine CJK width 6 = %q, want 日本語", got)
	}
	if got := truncateLine("a日", 2); got != "a…" {
		t.Errorf("truncateLine mixed width 2 = %q, want a…", got)
	}
	if got := truncateLine("日", 1); got != "…" {
		t.Errorf("truncateLine wide char width 1 = %q, want …", got)
	}
	// Combining marks take no columns.
	if got := truncateLine("é", 1); got != "é" {
		t.Errorf("truncateLine combining mark = %q, want e\\u0301", got)
	}
	if got := truncateLine("éx", 2); got != "éx" {
		t.Errorf("truncateLine combining mark + x = %q, want e\\u0301x", got)
	}
}

func TestNextFollowBackoffDoublesAndCaps(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want time.Duration
	}{
		{followInitialBackoff, 500 * time.Millisecond},
		{500 * time.Millisecond, time.Second},
		{time.Second, followMaxBackoff},
		{followMaxBackoff, followMaxBackoff},
		{followMaxBackoff + time.Second, followMaxBackoff},
	}
	for _, tc := range cases {
		if got := nextFollowBackoff(tc.in); got != tc.want {
			t.Errorf("nextFollowBackoff(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestLineWidthFallback(t *testing.T) {
	if got := lineWidth(&bytes.Buffer{}); got != 160 {
		t.Errorf("lineWidth(bytes.Buffer) = %d, want 160", got)
	}
}

// newCLIOutbox creates an outbox at the default path for a temporary
// XDG_STATE_HOME, so the events command finds it.
func newCLIOutbox(t *testing.T) *outbox.Outbox {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	ob, err := outbox.Open(outbox.Config{
		Path: filepath.Join(state, "crucible", "outbox.db"),
		Log:  io.Discard,
	})
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	t.Cleanup(func() {
		if err := ob.Close(); err != nil {
			t.Errorf("close outbox: %v", err)
		}
	})
	return ob
}

func cliEvent(i int, ts time.Time) event.Event {
	ev := testEvent(event.KindPrompt, "", map[string]any{"prompt": fmt.Sprintf("p%d", i)})
	ev.ID = event.NewID()
	ev.TS = event.NewTimestamp(ts)
	ev.Machine = "laptop"
	return ev
}

func storeCLI(t *testing.T, ob *outbox.Outbox, events []event.Event) {
	t.Helper()
	if err := ob.Store(context.Background(), events); err != nil {
		t.Fatalf("store events: %v", err)
	}
}

func TestEventsPrintsLastNOldestFirst(t *testing.T) {
	ob := newCLIOutbox(t)
	base := time.Date(2026, 11, 24, 14, 2, 12, 0, time.UTC)
	var events []event.Event
	for i := 0; i < 8; i++ {
		events = append(events, cliEvent(i, base.Add(time.Duration(i)*time.Second)))
	}
	storeCLI(t, ob, events)

	stdout, stderr, code := runCLI(t, t.TempDir(), t.TempDir(), "events", "-n", "3")
	if code != 0 {
		t.Fatalf("events exit = %d, want 0; stderr = %q", code, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty", stderr)
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("events printed %d lines, want 3: %q", len(lines), stdout)
	}
	for i, want := range []string{"p5", "p6", "p7"} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("line %d = %q, want it to contain %q", i, lines[i], want)
		}
	}
}

func TestEventsDefaultsToFifty(t *testing.T) {
	ob := newCLIOutbox(t)
	base := time.Date(2026, 11, 24, 14, 2, 12, 0, time.UTC)
	var events []event.Event
	for i := 0; i < 60; i++ {
		events = append(events, cliEvent(i, base.Add(time.Duration(i)*time.Second)))
	}
	storeCLI(t, ob, events)

	stdout, stderr, code := runCLI(t, t.TempDir(), t.TempDir(), "events")
	if code != 0 {
		t.Fatalf("events exit = %d, want 0; stderr = %q", code, stderr)
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 50 {
		t.Fatalf("events printed %d lines, want 50", len(lines))
	}
	if !strings.Contains(lines[0], "p10") {
		t.Errorf("first line = %q, want the 11th event (p10)", lines[0])
	}
	if !strings.Contains(lines[len(lines)-1], "p59") {
		t.Errorf("last line = %q, want the last event (p59)", lines[len(lines)-1])
	}
}

func TestEventsJSONPrintsOneObjectPerLine(t *testing.T) {
	ob := newCLIOutbox(t)
	base := time.Date(2026, 11, 24, 14, 2, 12, 0, time.UTC)
	var events []event.Event
	for i := 0; i < 3; i++ {
		events = append(events, cliEvent(i, base.Add(time.Duration(i)*time.Second)))
	}
	storeCLI(t, ob, events)

	stdout, stderr, code := runCLI(t, t.TempDir(), t.TempDir(), "events", "--json")
	if code != 0 {
		t.Fatalf("events --json exit = %d, want 0; stderr = %q", code, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty", stderr)
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != len(events) {
		t.Fatalf("events --json printed %d lines, want %d", len(lines), len(events))
	}
	for i, line := range lines {
		var ev event.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("decode line %d %q: %v", i, line, err)
		}
		if ev.ID != events[i].ID {
			t.Errorf("line %d id = %q, want %q", i, ev.ID, events[i].ID)
		}
	}
}

func TestEventsRejectsNegativeN(t *testing.T) {
	newCLIOutbox(t)
	stdout, stderr, code := runCLI(t, t.TempDir(), t.TempDir(), "events", "-n", "-1")
	if code != 2 {
		t.Fatalf("events -n -1 exit = %d, want 2; stderr = %q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "-n must be zero or more") {
		t.Errorf("stderr = %q, want the -n error", stderr)
	}
}
