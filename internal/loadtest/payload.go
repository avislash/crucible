package loadtest

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
)

// Payload generation. Every payload has the shape of a Claude Code hook
// message (the same fields as testdata/hooks/claude/*.json) and carries a
// marker in transcript_path: "<root>/<session>/<seq>.jsonl". The service keeps
// transcript_path in the event data, so the tool can recover the send order of
// each session from the follower stream and from the hub.

const (
	transcriptRoot = "/home/user/.claude/projects/-home-user-project"
	cwd            = "/home/user/project"
)

// hookStep is one position in a simulated agent loop. A loop repeats the cycle
// until the run ends.
type hookStep int

const (
	stepSessionStart hookStep = iota
	stepPrompt
	stepPreBash
	stepPostBash
	stepPreRead
	stepPostRead
	stepPreGrep
	stepPostGrepFailure
	stepSubagentStart
	stepSubagentPre
	stepSubagentPost
	stepSubagentStop
	stepStop
	stepSessionEnd
	stepCount
)

// generator produces the payloads of one simulated session. It is not safe for
// concurrent use; each loop owns one.
type generator struct {
	loop       int
	sessionID  string
	crucibleID string
	seq        int64
	step       hookStep
	rand       *rand.Rand
}

func newGenerator(loop int, sessionID, crucibleID string, seed uint64) *generator {
	return &generator{
		loop:       loop,
		sessionID:  sessionID,
		crucibleID: crucibleID,
		// #nosec G404 -- deterministic fake payload content, not security.
		rand: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
	}
}

// next returns the next payload and its hook event name.
func (g *generator) next() ([]byte, string) {
	g.seq++
	step := g.step
	g.step = (g.step + 1) % stepCount

	hookName := hookNameForStep(step)
	payload := map[string]any{
		"session_id":      g.sessionID,
		"transcript_path": fmt.Sprintf("%s/%s/%d.jsonl", transcriptRoot, g.sessionID, g.seq),
		"cwd":             cwd,
		"hook_event_name": hookName,
	}
	g.addFields(payload, step)

	data, err := json.Marshal(payload)
	if err != nil {
		// The payload is built from strings and numbers only, so this cannot
		// fail; keep a valid empty object if it ever does.
		return []byte(`{"hook_event_name":"SessionStart"}`), hookName
	}
	return data, hookName
}

func hookNameForStep(step hookStep) string {
	switch step {
	case stepSessionStart:
		return "SessionStart"
	case stepPrompt:
		return "UserPromptSubmit"
	case stepPreBash, stepPreRead, stepPreGrep, stepSubagentPre:
		return "PreToolUse"
	case stepPostBash, stepPostRead, stepSubagentPost:
		return "PostToolUse"
	case stepPostGrepFailure:
		return "PostToolUseFailure"
	case stepSubagentStart:
		return "SubagentStart"
	case stepSubagentStop:
		return "SubagentStop"
	case stepStop:
		return "Stop"
	case stepSessionEnd:
		return "SessionEnd"
	default:
		return "SessionStart"
	}
}

func (g *generator) toolUseID() string {
	return fmt.Sprintf("toolu_%d_%d", g.loop, g.seq)
}

func (g *generator) addFields(payload map[string]any, step hookStep) {
	switch step {
	case stepSessionStart:
		payload["source"] = "startup"
		payload["model"] = "claude-fable-5"
	case stepPrompt:
		payload["prompt"] = "Please inspect the repository and summarise the changes."
	case stepPreBash, stepPostBash, stepSubagentPre, stepSubagentPost:
		payload["tool_name"] = "Bash"
		payload["tool_input"] = map[string]any{
			"command":     "go test ./...",
			"description": "Run the tests",
		}
		payload["tool_use_id"] = g.toolUseID()
		if step == stepPostBash || step == stepSubagentPost {
			payload["tool_response"] = map[string]any{
				"stdout":      g.output(),
				"stderr":      "",
				"interrupted": false,
			}
			payload["duration_ms"] = 12
		}
	case stepPreRead, stepPostRead:
		payload["tool_name"] = "Read"
		payload["tool_input"] = map[string]any{
			"file_path": "/home/user/project/main.go",
		}
		payload["tool_use_id"] = g.toolUseID()
		if step == stepPostRead {
			payload["tool_response"] = map[string]any{
				"stdout":      g.output(),
				"stderr":      "",
				"interrupted": false,
			}
			payload["duration_ms"] = 7
		}
	case stepPreGrep:
		payload["tool_name"] = "Grep"
		payload["tool_input"] = map[string]any{
			"pattern": "TODO",
			"path":    "/home/user/project",
		}
		payload["tool_use_id"] = g.toolUseID()
	case stepPostGrepFailure:
		payload["tool_name"] = "Grep"
		payload["tool_input"] = map[string]any{
			"pattern": "TODO",
			"path":    "/home/user/project",
		}
		payload["tool_use_id"] = g.toolUseID()
		payload["error"] = "Command failed with exit code 1"
		payload["is_interrupt"] = false
		payload["duration_ms"] = 3
	case stepSubagentStart:
		payload["agent_id"] = fmt.Sprintf("agent_%d_%d", g.loop, g.seq)
		payload["agent_type"] = "general-purpose"
	case stepSubagentStop:
		payload["agent_id"] = fmt.Sprintf("agent_%d_%d", g.loop, g.seq)
		payload["agent_type"] = "general-purpose"
		payload["last_assistant_message"] = "Done: the tests pass."
	case stepStop:
		payload["stop_hook_active"] = false
		payload["last_assistant_message"] = "All tasks are complete."
	case stepSessionEnd:
		payload["reason"] = "clear"
	}
}

// output returns a tool output: normally a short one, sometimes a large one
// (100 KiB to 2 MiB), as real sessions have. Large outputs hold digest-like
// lines so they do not compress away; that is what makes the outbox cap
// reachable in a short run.
func (g *generator) output() string {
	const (
		smallOutput = "ok\n"
		minLarge    = 100 << 10
		maxLarge    = 2 << 20
		lineChars   = 64
	)
	if g.rand.IntN(100) >= 2 {
		return smallOutput
	}
	size := int(float64(minLarge) * math.Pow(float64(maxLarge)/float64(minLarge), g.rand.Float64()))
	lines := size/(lineChars+1) + 1
	var b strings.Builder
	b.Grow(lines * (lineChars + 1))
	raw := make([]byte, lineChars/2)
	for i := 0; i < lines; i++ {
		for j := 0; j+8 <= len(raw); j += 8 {
			binary.LittleEndian.PutUint64(raw[j:], g.rand.Uint64())
		}
		b.WriteString(hex.EncodeToString(raw))
		b.WriteByte('\n')
	}
	return b.String()[:size]
}
