package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/avislash/crucible/internal/ancestry"
	"github.com/avislash/crucible/internal/event"
)

// Harness and Source identify Claude Code in the event format.
const (
	Harness = "claude-code"
	Source  = "claude"
)

// Ancestor is one process in the hook's ancestry, nearest first. The type lives
// in the small ancestry package so the hook can collect ancestors without
// importing this converter; the alias keeps the adapter's public API unchanged.
type Ancestor = ancestry.Ancestor

// Context is what the hook process observed: its inherited session ID, the
// hosted session's harness PID when the service found one, its ancestry and
// the time it ran.
type Context struct {
	CrucibleSessionID string
	HarnessPID        int
	Ancestors         []Ancestor
	Now               time.Time
}

// Result is the outcome of converting one hook payload. Exactly one of Event
// and Ignored is meaningful: Ignored is true for hook events this adapter does
// not map, in which case Event is nil.
type Result struct {
	Event         *event.Event
	Ignored       bool
	HookEventName string
	Reason        string
}

var hookKinds = map[string]event.Kind{
	HookSessionStart:       event.KindSessionStart,
	HookSessionEnd:         event.KindSessionEnd,
	HookUserPromptSubmit:   event.KindPrompt,
	HookPreToolUse:         event.KindToolStart,
	HookPostToolUse:        event.KindToolEnd,
	HookPostToolUseFailure: event.KindToolEnd,
	HookSubagentStart:      event.KindSubagentStart,
	HookSubagentStop:       event.KindSubagentEnd,
	HookStop:               event.KindTurnEnd,
}

// Convert maps one raw Claude Code hook payload to a crucible event. It is
// lenient about optional fields: unknown fields are ignored and a value of the
// wrong type for an optional field is dropped. A missing or malformed
// session_id or hook_event_name is an error. An unmapped hook event returns a
// Result with Ignored set, not an error.
func Convert(raw []byte, ctx Context) (Result, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		// Do not wrap the JSON error: it can quote payload bytes, and the
		// service must never log payload contents.
		return Result{}, errors.New("claude: hook payload is not valid JSON")
	}

	hookName, err := requiredString(fields, FieldHookEventName)
	if err != nil {
		return Result{}, err
	}
	result := Result{HookEventName: hookName}

	claudeSessionID, err := requiredString(fields, FieldSessionID)
	if err != nil {
		return result, err
	}

	kind, ok := hookKinds[hookName]
	if !ok {
		result.Ignored = true
		result.Reason = "unsupported hook event"
		return result, nil
	}
	if !event.ValidClaudeSessionID(claudeSessionID) {
		return result, errors.New("claude: session_id is not a safe identifier")
	}

	session, parent := attributeSession(ctx, claudeSessionID)

	data := map[string]any{
		DataClaudeSessionID: claudeSessionID,
		DataCwd:             optionalString(fields, FieldCwd),
		DataTranscriptPath:  optionalString(fields, FieldTranscriptPath),
		DataHookEventName:   hookName,
	}
	addCommonFields(data, fields)
	target := ""

	switch hookName {
	case HookSessionStart:
		data[DataSource] = optionalString(fields, FieldSource)
		if model, present := optionalStringOK(fields, FieldModel); present {
			data[DataModel] = model
		}
	case HookSessionEnd:
		if reason, present := optionalStringOK(fields, FieldReason); present {
			data[DataReason] = reason
		}
	case HookUserPromptSubmit:
		origin := OriginUser
		if prompt, present := optionalStringOK(fields, FieldPrompt); present {
			data[DataPrompt] = prompt
			agentID := ""
			origin, agentID = classifyPrompt(prompt)
			if agentID != "" {
				data[DataFromAgentID] = agentID
			}
		}
		data[DataOrigin] = origin
	case HookPreToolUse:
		target = optionalString(fields, FieldToolName)
		addToolFields(data, fields)
	case HookPostToolUse:
		target = optionalString(fields, FieldToolName)
		addToolFields(data, fields)
		if output, present := optionalAny(fields, FieldToolResponse); present {
			data[DataOutput] = output
		}
		if duration, present := optionalNumber(fields, FieldDurationMS); present {
			data[DataDurationMS] = duration
		}
	case HookPostToolUseFailure:
		target = optionalString(fields, FieldToolName)
		addToolFields(data, fields)
		if message, present := optionalStringOK(fields, FieldError); present {
			data[DataError] = message
		}
		if interrupt, present := optionalBool(fields, FieldIsInterrupt); present {
			data[DataIsInterrupt] = interrupt
		}
		if duration, present := optionalNumber(fields, FieldDurationMS); present {
			data[DataDurationMS] = duration
		}
	case HookSubagentStart:
		addSubagentFields(data, fields)
	case HookSubagentStop:
		addSubagentFields(data, fields)
		if path, present := optionalStringOK(fields, FieldAgentTranscriptPath); present && path != "" {
			data[DataAgentTranscriptPath] = path
		}
		// An absent or empty agent_type is deliberately treated the same way:
		// both mean Claude Code's internal helper, which has no named agent,
		// not a user-visible subagent. Its last_assistant_message is a guess at
		// the user's next prompt, so it is not output and must not be stored.
		if optionalString(fields, FieldAgentType) == "" {
			data[DataInternal] = true
		} else if message, present := optionalStringOK(fields, FieldLastAssistantMessage); present {
			data[DataLastAssistantMessage] = message
		}
	case HookStop:
		if message, present := optionalStringOK(fields, FieldLastAssistantMessage); present {
			data[DataLastAssistantMessage] = message
		}
	}

	return Result{
		Event: &event.Event{
			V:             event.Version,
			TS:            event.NewTimestamp(ctx.Now),
			Session:       session,
			ParentSession: parent,
			Harness:       Harness,
			Kind:          kind,
			Source:        Source,
			Target:        target,
			Data:          data,
		},
		HookEventName: hookName,
	}, nil
}

// ConvertTruncated builds a minimal event for a truncated hook payload when
// the session ID and hook event name could be read from its first bytes. It
// keeps the event's kind and session attribution, and marks the data truncated
// instead of carrying the incomplete payload. The prompt and
// last_assistant_message values are never stored, even when they happen to be
// complete, because the payload as a whole was cut. Where the readable prefix
// still determines a field's meaning the same rules as the full path are
// applied: agent_type for SubagentStop (absent or empty means the internal
// helper) and the prompt-origin rules (agent report, task notification or
// user) for prompts.
func ConvertTruncated(raw []byte, claudeSessionID, hookName string, ctx Context) (Result, error) {
	result := Result{HookEventName: hookName}
	if !event.ValidClaudeSessionID(claudeSessionID) {
		return result, errors.New("claude: session_id is not a safe identifier")
	}

	kind, ok := hookKinds[hookName]
	if !ok {
		result.Ignored = true
		result.Reason = "unsupported hook event"
		return result, nil
	}

	now := ctx.Now
	if now.IsZero() {
		now = time.Now()
	}
	session, parent := attributeSession(ctx, claudeSessionID)
	data := map[string]any{
		DataClaudeSessionID: claudeSessionID,
		DataHookEventName:   hookName,
		DataTruncated:       true,
	}

	fields, complete := scanTruncatedFields(raw)
	switch hookName {
	case HookSubagentStop:
		addTruncatedString(data, fields, FieldAgentID, DataAgentID)
		addTruncatedString(data, fields, FieldAgentType, DataAgentType)
		addTruncatedString(data, fields, FieldAgentTranscriptPath, DataAgentTranscriptPath)
		// Same rule as the full path: an absent or empty agent_type is Claude
		// Code's internal helper. Only apply it when the scan reached the end
		// of the JSON object: a payload cut before agent_type is unreadable, so
		// marking it internal would hide a real subagent's stop. The last
		// assistant message is never stored from a truncated payload.
		agentType, haveAgentType := fields[FieldAgentType]
		if complete && (!haveAgentType || agentType.value == "") {
			data[DataInternal] = true
		}
	case HookUserPromptSubmit:
		origin := OriginUser
		if prompt, ok := fields[FieldPrompt]; ok {
			// The readable prefix is enough to classify the origin but is not
			// stored: the prompt is never carried from a truncated payload.
			agentID := ""
			origin, agentID = classifyPrompt(prompt.value)
			if agentID != "" {
				data[DataFromAgentID] = agentID
			}
		}
		data[DataOrigin] = origin
	}

	result.Event = &event.Event{
		V:             event.Version,
		Kind:          kind,
		Harness:       Harness,
		Source:        Source,
		Session:       session,
		ParentSession: parent,
		TS:            event.NewTimestamp(now),
		Data:          data,
	}
	return result, nil
}

// truncatedField is one top-level string field read from a truncated payload.
// complete is false when the payload ended inside the value, in which case
// value is the readable prefix.
type truncatedField struct {
	value    string
	complete bool
}

func addTruncatedString(data map[string]any, fields map[string]truncatedField, field, key string) {
	value, ok := fields[field]
	if !ok || !value.complete || value.value == "" {
		return
	}
	data[key] = value.value
}

// scanTruncatedFields reads the top-level string fields of a JSON object that
// may have been cut short. Fields fully present before the cut are returned
// complete; the field the cut falls inside is returned as its decoded prefix
// with complete false. The second result reports whether the scan reached the
// end of the object: false means the payload was cut (or malformed) first, so a
// missing field cannot be distinguished from one that did not survive the cut.
// Non-string values are skipped, so a nested object cannot supply a top-level
// field.
func scanTruncatedFields(raw []byte) (map[string]truncatedField, bool) {
	out := make(map[string]truncatedField)
	i := skipJSONSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return out, false
	}
	i++
	for {
		i = skipJSONSpace(raw, i)
		if i >= len(raw) {
			return out, false
		}
		if raw[i] == '}' {
			return out, true
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] != '"' {
			return out, false
		}
		key, next, complete := scanJSONString(raw, i)
		if !complete {
			return out, false
		}
		i = skipJSONSpace(raw, next)
		if i >= len(raw) || raw[i] != ':' {
			return out, false
		}
		i = skipJSONSpace(raw, i+1)
		if i >= len(raw) {
			return out, false
		}
		if raw[i] == '"' {
			value, next, complete := scanJSONString(raw, i)
			out[key] = truncatedField{value: value, complete: complete}
			if !complete {
				return out, false
			}
			i = next
			continue
		}
		next, ok := skipJSONValue(raw, i)
		if !ok {
			return out, false
		}
		i = next
	}
}

func skipJSONSpace(raw []byte, i int) int {
	for i < len(raw) {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// scanJSONString decodes one JSON string starting at the opening quote. It
// stops at the closing quote (complete true) or at the end of a truncated
// payload (complete false), returning what it could decode.
func scanJSONString(raw []byte, start int) (string, int, bool) {
	var b strings.Builder
	j := start + 1
	for j < len(raw) {
		switch c := raw[j]; c {
		case '"':
			return b.String(), j + 1, true
		case '\\':
			if j+1 >= len(raw) {
				return b.String(), len(raw), false
			}
			switch esc := raw[j+1]; esc {
			case '"', '\\', '/':
				b.WriteByte(esc)
				j += 2
			case 'b':
				b.WriteByte('\b')
				j += 2
			case 'f':
				b.WriteByte('\f')
				j += 2
			case 'n':
				b.WriteByte('\n')
				j += 2
			case 'r':
				b.WriteByte('\r')
				j += 2
			case 't':
				b.WriteByte('\t')
				j += 2
			case 'u':
				if j+6 > len(raw) {
					return b.String(), len(raw), false
				}
				code, err := strconv.ParseUint(string(raw[j+2:j+6]), 16, 16)
				if err != nil {
					return b.String(), len(raw), false
				}
				j += 6
				r := rune(uint16(code))
				if utf16.IsSurrogate(r) && j+6 <= len(raw) && raw[j] == '\\' && raw[j+1] == 'u' {
					if code2, err := strconv.ParseUint(string(raw[j+2:j+6]), 16, 16); err == nil {
						j += 6
						r = utf16.DecodeRune(r, rune(uint16(code2)))
					}
				}
				b.WriteRune(r)
			default:
				b.WriteByte(esc)
				j += 2
			}
		default:
			b.WriteByte(c)
			j++
		}
	}
	return b.String(), len(raw), false
}

// skipJSONValue returns the index just past a non-string JSON value, stopping
// at the comma or closing brace that ends it at the enclosing object's level.
func skipJSONValue(raw []byte, i int) (int, bool) {
	depth := 0
	for i < len(raw) {
		switch raw[i] {
		case '"':
			_, next, complete := scanJSONString(raw, i)
			if !complete {
				return len(raw), false
			}
			i = next
		case '{', '[':
			depth++
			i++
		case '}', ']':
			if depth == 0 {
				return i, true
			}
			depth--
			i++
			if depth == 0 {
				return i, true
			}
		case ',':
			if depth == 0 {
				return i, true
			}
			i++
		default:
			i++
		}
	}
	return len(raw), false
}

// attributeSession applies the session-attribution rules from architecture.md:
// a hook whose owner process is the hosted session's harness belongs to
// cs_<crucible id>; any other hook with a valid inherited CRUCIBLE_SESSION_ID
// is a child of that session; everything else is a standalone cc_ session.
func attributeSession(ctx Context, claudeSessionID string) (session string, parent *string) {
	ownerPID, ownerFound := ownerProcess(ctx.Ancestors)
	inherited := event.ValidCrucibleID(ctx.CrucibleSessionID)

	if ownerFound && ctx.HarnessPID > 0 && ownerPID == ctx.HarnessPID && inherited {
		return event.CrucibleSession(ctx.CrucibleSessionID), nil
	}
	if inherited {
		parentSession := event.CrucibleSession(ctx.CrucibleSessionID)
		return event.ClaudeSession(claudeSessionID), &parentSession
	}
	return event.ClaudeSession(claudeSessionID), nil
}

// ownerProcess returns the nearest ancestor that is not a shell.
func ownerProcess(ancestors []Ancestor) (int, bool) {
	for _, ancestor := range ancestors {
		if ancestor.PID <= 0 {
			continue
		}
		if !isShell(ancestor.Command) {
			return ancestor.PID, true
		}
	}
	return 0, false
}

func isShell(command string) bool {
	name := strings.TrimPrefix(filepath.Base(command), "-")
	switch name {
	case "sh", "bash", "dash", "zsh", "fish", "ksh", "ash", "csh", "tcsh":
		return true
	default:
		return false
	}
}

func addToolFields(data map[string]any, fields map[string]json.RawMessage) {
	if tool, present := optionalStringOK(fields, FieldToolName); present {
		data[DataTool] = tool
	}
	if input, present := optionalAny(fields, FieldToolInput); present {
		data[DataInput] = input
	}
	if toolUseID, present := optionalStringOK(fields, FieldToolUseID); present {
		data[DataToolUseID] = toolUseID
	}
	// A tool call made inside a subagent carries its agent. A call in the main
	// session carries neither field; empty values are omitted rather than
	// stored as empty strings.
	addNonEmptyString(data, fields, FieldAgentID, DataAgentID)
	addNonEmptyString(data, fields, FieldAgentType, DataAgentType)
}

func addSubagentFields(data map[string]any, fields map[string]json.RawMessage) {
	addNonEmptyString(data, fields, FieldAgentID, DataAgentID)
	addNonEmptyString(data, fields, FieldAgentType, DataAgentType)
}

// addCommonFields passes through the fields present on most hooks. They tie
// tool calls, stops and subagents to the prompt that started the turn.
func addCommonFields(data map[string]any, fields map[string]json.RawMessage) {
	addNonEmptyString(data, fields, FieldPromptID, DataPromptID)
	addNonEmptyString(data, fields, FieldPermissionMode, DataPermissionMode)
	addNonEmptyString(data, fields, FieldEffort, DataEffort)
}

func addNonEmptyString(data map[string]any, fields map[string]json.RawMessage, field, key string) {
	if value, present := optionalStringOK(fields, field); present && value != "" {
		data[key] = value
	}
}

// agentMessagePrefix starts the prompt Claude Code submits when a background
// subagent's report reaches the parent.
const agentMessagePrefix = `<agent-message from="`

// taskNotificationPrefix starts the prompt Claude Code injects when a
// background task finishes. It is a system notice, not text the user typed.
const taskNotificationPrefix = `<task-notification>`

// classifyPrompt returns the origin recorded for a submitted prompt and, for an
// agent report, the agent ID from its tag. An agent report is checked first;
// otherwise a prompt starting with the task-notification tag is a system
// notice; every other prompt is the user's.
func classifyPrompt(prompt string) (origin, agentID string) {
	if id, isAgent := parseAgentMessage(prompt); isAgent {
		return OriginAgent, id
	}
	if strings.HasPrefix(prompt, taskNotificationPrefix) {
		return OriginSystem, ""
	}
	return OriginUser, ""
}

// agentIDPattern is the shape of a Claude Code agent ID. The tag's value is
// only trusted when it matches, so a cut or malformed payload cannot smuggle
// prompt text into from_agent_id.
var agentIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// parseAgentMessage reports whether prompt is a subagent report and returns the
// agent ID from its tag. A tag with no closing quote, an empty ID or a value
// that is not a valid agent ID is still a report, but the ID is unknown.
func parseAgentMessage(prompt string) (agentID string, isAgent bool) {
	if !strings.HasPrefix(prompt, agentMessagePrefix) {
		return "", false
	}
	rest := prompt[len(agentMessagePrefix):]
	end := strings.IndexByte(rest, '"')
	if end < 0 || end == 0 {
		return "", true
	}
	id := rest[:end]
	if !agentIDPattern.MatchString(id) {
		return "", true
	}
	return id, true
}

// requiredString decodes a required string field. A missing, empty or
// non-string value is an error.
func requiredString(fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", fmt.Errorf("claude: missing %s", name)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("claude: %s is not a string", name)
	}
	if value == "" {
		return "", fmt.Errorf("claude: %s is empty", name)
	}
	return value, nil
}

// optionalString returns the field as a string, or "" when it is absent or of
// another type.
func optionalString(fields map[string]json.RawMessage, name string) string {
	value, _ := optionalStringOK(fields, name)
	return value
}

func optionalStringOK(fields map[string]json.RawMessage, name string) (string, bool) {
	raw, ok := fields[name]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

// optionalAny returns the field decoded as any JSON value, dropped when it is
// absent or cannot be decoded.
func optionalAny(fields map[string]json.RawMessage, name string) (any, bool) {
	raw, ok := fields[name]
	if !ok {
		return nil, false
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false
	}
	return value, true
}

func optionalNumber(fields map[string]json.RawMessage, name string) (float64, bool) {
	raw, ok := fields[name]
	if !ok {
		return 0, false
	}
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false
	}
	return value, true
}

func optionalBool(fields map[string]json.RawMessage, name string) (bool, bool) {
	raw, ok := fields[name]
	if !ok {
		return false, false
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, false
	}
	return value, true
}
