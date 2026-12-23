import type { CrucibleEvent } from './event';

export type GapReason = 'size' | 'age' | 'queue' | 'limit' | 'write' | 'rejected' | 'unrecorded';

const GAP_REASONS: readonly GapReason[] = [
  'size',
  'age',
  'queue',
  'limit',
  'write',
  'rejected',
  'unrecorded',
];

export type UnrecordedCause =
  'missing_token' | 'invalid_token' | 'revoked' | 'internal_token' | 'lookup_error';

export const UNRECORDED_CAUSES: readonly UnrecordedCause[] = [
  'missing_token',
  'invalid_token',
  'revoked',
  'internal_token',
  'lookup_error',
];

export function isUnrecordedCause(value: unknown): value is UnrecordedCause {
  return typeof value === 'string' && UNRECORDED_CAUSES.some((cause) => cause === value);
}

function isGapReason(value: unknown): value is GapReason {
  return typeof value === 'string' && GAP_REASONS.some((reason) => reason === value);
}

export function dataString(event: CrucibleEvent, key: string): string | undefined {
  const value = event.data[key];
  return typeof value === 'string' ? value : undefined;
}

export function dataNumber(event: CrucibleEvent, key: string): number | undefined {
  const value = event.data[key];
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined;
}

export function dataBoolean(event: CrucibleEvent, key: string): boolean | undefined {
  const value = event.data[key];
  return typeof value === 'boolean' ? value : undefined;
}

export function dataJson(event: CrucibleEvent, key: string): unknown {
  return event.data[key];
}

export interface SessionEventData {
  readonly claude_session_id?: string;
  readonly cwd?: string;
  readonly transcript_path?: string;
  readonly hook_event_name?: string;
  readonly source?: string;
  readonly model?: string;
  readonly reason?: string;
}

export function sessionEventData(event: CrucibleEvent): SessionEventData {
  const claudeSessionId = dataString(event, 'claude_session_id');
  const cwd = dataString(event, 'cwd');
  const transcriptPath = dataString(event, 'transcript_path');
  const hookEventName = dataString(event, 'hook_event_name');
  const source = dataString(event, 'source');
  const model = dataString(event, 'model');
  const reason = dataString(event, 'reason');
  return {
    ...(claudeSessionId === undefined ? {} : { claude_session_id: claudeSessionId }),
    ...(cwd === undefined ? {} : { cwd }),
    ...(transcriptPath === undefined ? {} : { transcript_path: transcriptPath }),
    ...(hookEventName === undefined ? {} : { hook_event_name: hookEventName }),
    ...(source === undefined ? {} : { source }),
    ...(model === undefined ? {} : { model }),
    ...(reason === undefined ? {} : { reason }),
  };
}

export interface PromptEventData {
  readonly prompt?: string;
}

export function promptEventData(event: CrucibleEvent): PromptEventData {
  const prompt = dataString(event, 'prompt');
  return prompt === undefined ? {} : { prompt };
}

export interface ToolEventData {
  readonly tool?: string;
  readonly input?: unknown;
  readonly output?: unknown;
  readonly tool_use_id?: string;
  readonly duration_ms?: number;
  readonly error?: string;
  readonly is_interrupt?: boolean;
  readonly truncated?: boolean;
}

export function toolEventData(event: CrucibleEvent): ToolEventData {
  const tool = dataString(event, 'tool');
  const hasInput = Object.hasOwn(event.data, 'input');
  const hasOutput = Object.hasOwn(event.data, 'output');
  const toolUseId = dataString(event, 'tool_use_id');
  const durationMs = dataNumber(event, 'duration_ms');
  const error = dataString(event, 'error');
  const isInterrupt = dataBoolean(event, 'is_interrupt');
  const truncated = dataBoolean(event, 'truncated');
  return {
    ...(tool === undefined ? {} : { tool }),
    ...(hasInput ? { input: event.data.input } : {}),
    ...(hasOutput ? { output: event.data.output } : {}),
    ...(toolUseId === undefined ? {} : { tool_use_id: toolUseId }),
    ...(durationMs === undefined ? {} : { duration_ms: durationMs }),
    ...(error === undefined ? {} : { error }),
    ...(isInterrupt === undefined ? {} : { is_interrupt: isInterrupt }),
    ...(truncated === undefined ? {} : { truncated }),
  };
}

export interface SubagentEventData {
  readonly agent_id?: string;
  readonly agent_type?: string;
  readonly last_assistant_message?: string;
}

export function subagentEventData(event: CrucibleEvent): SubagentEventData {
  const agentId = dataString(event, 'agent_id');
  const agentType = dataString(event, 'agent_type');
  const lastAssistantMessage = dataString(event, 'last_assistant_message');
  return {
    ...(agentId === undefined ? {} : { agent_id: agentId }),
    ...(agentType === undefined ? {} : { agent_type: agentType }),
    ...(lastAssistantMessage === undefined ? {} : { last_assistant_message: lastAssistantMessage }),
  };
}

export interface TurnEndEventData {
  readonly last_assistant_message?: string;
}

export function turnEndEventData(event: CrucibleEvent): TurnEndEventData {
  const lastAssistantMessage = dataString(event, 'last_assistant_message');
  return lastAssistantMessage === undefined ? {} : { last_assistant_message: lastAssistantMessage };
}

export interface GapEventData {
  readonly dropped?: number;
  readonly from?: string;
  readonly to?: string;
  readonly reason?: GapReason;
  readonly cause?: UnrecordedCause;
  readonly model?: string;
  readonly class?: string;
  readonly claude_session_id?: string;
  readonly request_bytes?: number;
  readonly count?: number;
}

export function gapEventData(event: CrucibleEvent): GapEventData {
  const dropped = dataNumber(event, 'dropped');
  const from = dataString(event, 'from');
  const to = dataString(event, 'to');
  const reasonValue = event.data.reason;
  const reason = isGapReason(reasonValue) ? reasonValue : undefined;
  const causeValue = event.data.cause;
  const cause = isUnrecordedCause(causeValue) ? causeValue : undefined;
  const model = dataString(event, 'model');
  const modelClass = dataString(event, 'class');
  const claudeSessionId = dataString(event, 'claude_session_id');
  const requestBytes = dataNumber(event, 'request_bytes');
  const count = dataNumber(event, 'count');
  return {
    ...(dropped === undefined ? {} : { dropped }),
    ...(from === undefined ? {} : { from }),
    ...(to === undefined ? {} : { to }),
    ...(reason === undefined ? {} : { reason }),
    ...(cause === undefined ? {} : { cause }),
    ...(model === undefined ? {} : { model }),
    ...(modelClass === undefined ? {} : { class: modelClass }),
    ...(claudeSessionId === undefined ? {} : { claude_session_id: claudeSessionId }),
    ...(requestBytes === undefined ? {} : { request_bytes: requestBytes }),
    ...(count === undefined ? {} : { count }),
  };
}
