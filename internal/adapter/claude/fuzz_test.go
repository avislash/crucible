package claude

import (
	"os"
	"path/filepath"
	"testing"
)

// maxFuzzInput caps a fuzz input at a few MiB so a target cannot allocate
// without bound.
const maxFuzzInput = 2 << 20

// FuzzConvert feeds arbitrary bytes to Convert and ConvertTruncated. Neither
// may panic. A failed or ignored conversion returns no event, and a truncated
// conversion never stores prompt text (the prompt and the last assistant
// message are never carried from a cut payload).
func FuzzConvert(f *testing.F) {
	fixtures := []string{
		"session_start.json",
		"session_end.json",
		"user_prompt_submit.json",
		"pre_tool_use.json",
		"post_tool_use.json",
		"post_tool_use_failure.json",
		"subagent_start.json",
		"subagent_stop.json",
		"stop.json",
	}
	for _, name := range fixtures {
		data, err := os.ReadFile(filepath.Join(testFixturePath, name)) // #nosec G304 -- fixed testdata fixture path
		if err != nil {
			f.Fatalf("read fixture %s: %v", name, err)
		}
		f.Add(data, uint8(0))
	}
	f.Add([]byte(`{}`), uint8(1))
	f.Add([]byte(`not json`), uint8(2))
	f.Add([]byte(`{"session_id":"`+testClaudeID+`","hook_event_name":"Stop"}`), uint8(3))
	f.Add([]byte(`{"session_id":"`+testClaudeID+`","hook_event_name":"UserPromptSubmit","prompt":"<agent-message from=\"agent-1\">x"}`), uint8(4))

	hookNames := []string{
		HookSessionStart,
		HookSessionEnd,
		HookUserPromptSubmit,
		HookPreToolUse,
		HookPostToolUse,
		HookPostToolUseFailure,
		HookSubagentStart,
		HookSubagentStop,
		HookStop,
	}

	f.Fuzz(func(t *testing.T, raw []byte, variant uint8) {
		if len(raw) > maxFuzzInput {
			t.Skip()
		}

		ctx := hostedContext()
		if variant%2 == 1 {
			ctx = Context{Now: testNow}
		}

		result, err := Convert(raw, ctx)
		if err != nil {
			if result.Event != nil {
				t.Fatalf("Convert returned an event with an error: %v", err)
			}
		} else if result.Ignored {
			if result.Event != nil {
				t.Fatalf("Convert returned an event for an ignored hook")
			}
		} else if result.Event == nil {
			t.Fatalf("Convert returned neither an event nor an error and did not ignore the hook")
		}

		for _, name := range hookNames {
			truncated, err := ConvertTruncated(raw, testClaudeID, name, ctx)
			if err != nil {
				if truncated.Event != nil {
					t.Fatalf("ConvertTruncated(%s) returned an event with an error: %v", name, err)
				}
				continue
			}
			if truncated.Ignored {
				if truncated.Event != nil {
					t.Fatalf("ConvertTruncated(%s) returned an event for an ignored hook", name)
				}
				continue
			}
			if truncated.Event == nil {
				t.Fatalf("ConvertTruncated(%s) returned neither an event nor an error and did not ignore the hook", name)
			}
			if _, ok := truncated.Event.Data[DataPrompt]; ok {
				t.Fatalf("ConvertTruncated(%s) stored prompt text", name)
			}
			if _, ok := truncated.Event.Data[DataLastAssistantMessage]; ok {
				t.Fatalf("ConvertTruncated(%s) stored last_assistant_message", name)
			}
		}
	})
}
