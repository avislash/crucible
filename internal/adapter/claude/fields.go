package claude

// Claude Code hook JSON field names, from the hooks reference and confirmed
// against the owner's real Claude Code test.
const (
	FieldSessionID            = "session_id"
	FieldTranscriptPath       = "transcript_path"
	FieldCwd                  = "cwd"
	FieldHookEventName        = "hook_event_name"
	FieldSource               = "source"
	FieldModel                = "model"
	FieldReason               = "reason"
	FieldPrompt               = "prompt"
	FieldToolName             = "tool_name"
	FieldToolInput            = "tool_input"
	FieldToolUseID            = "tool_use_id"
	FieldToolResponse         = "tool_response"
	FieldDurationMS           = "duration_ms"
	FieldError                = "error"
	FieldIsInterrupt          = "is_interrupt"
	FieldAgentID              = "agent_id"
	FieldAgentType            = "agent_type"
	FieldAgentTranscriptPath  = "agent_transcript_path"
	FieldLastAssistantMessage = "last_assistant_message"
	FieldPromptID             = "prompt_id"
	FieldPermissionMode       = "permission_mode"
	FieldEffort               = "effort"
)

// Claude Code hook event names.
const (
	HookSessionStart       = "SessionStart"
	HookSessionEnd         = "SessionEnd"
	HookUserPromptSubmit   = "UserPromptSubmit"
	HookPreToolUse         = "PreToolUse"
	HookPostToolUse        = "PostToolUse"
	HookPostToolUseFailure = "PostToolUseFailure"
	HookSubagentStart      = "SubagentStart"
	HookSubagentStop       = "SubagentStop"
	HookStop               = "Stop"
)

// Event data keys produced by this adapter.
const (
	DataClaudeSessionID      = "claude_session_id"
	DataCwd                  = "cwd"
	DataTranscriptPath       = "transcript_path"
	DataHookEventName        = "hook_event_name"
	DataSource               = "source"
	DataModel                = "model"
	DataReason               = "reason"
	DataPrompt               = "prompt"
	DataTool                 = "tool"
	DataInput                = "input"
	DataOutput               = "output"
	DataToolUseID            = "tool_use_id"
	DataDurationMS           = "duration_ms"
	DataError                = "error"
	DataIsInterrupt          = "is_interrupt"
	DataAgentID              = "agent_id"
	DataAgentType            = "agent_type"
	DataAgentTranscriptPath  = "agent_transcript_path"
	DataLastAssistantMessage = "last_assistant_message"
	DataPromptID             = "prompt_id"
	DataPermissionMode       = "permission_mode"
	DataEffort               = "effort"
	DataOrigin               = "origin"
	DataFromAgentID          = "from_agent_id"
	DataInternal             = "internal"
	DataTruncated            = "truncated"
)

// Prompt origins recorded by this adapter.
const (
	OriginUser   = "user"
	OriginAgent  = "agent"
	OriginSystem = "system"
)
