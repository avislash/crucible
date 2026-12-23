/**
 * PROVISIONAL field names for event kinds the hub has not defined yet.
 *
 * These are the mock's own guesses for `model.request`, `model.response`,
 * `approval.request`, `approval.decision`, `context` and `metric` payloads.
 * Replace this file when the hub's event contract defines the real names.
 */

import type { CrucibleEvent } from '../event';
import { dataBoolean, dataNumber, dataString } from '../data';

/**
 * PROVISIONAL exit code for mock terminal sessions. The hub has not defined
 * real session exit codes yet; replace this when it does.
 */
export const MOCK_EXIT_CODE = 0;

export type ModelProvider = 'anthropic' | 'deepseek';
export type ModelFamily = 'opus' | 'sonnet' | 'haiku' | 'fable';
export type ModelClass = 'turn' | 'title' | 'quota' | 'other';
export type ApprovalDecision = 'approved' | 'denied';

export interface ModelFields {
  readonly model: string;
  readonly provider?: ModelProvider;
  readonly model_family?: ModelFamily;
  readonly class: ModelClass;
  readonly tokens_in: number;
  readonly tokens_out: number;
  readonly cache_write: number;
  readonly cache_read: number;
  readonly thinking?: number;
  readonly context_tokens?: number;
  readonly context_window?: number;
  readonly ttft_ms?: number;
  readonly tokens_per_s?: number;
  readonly stop_reason?: string;
  readonly reason?: string;
}

export function modelData(fields: ModelFields): Readonly<Record<string, unknown>> {
  return {
    model: fields.model,
    ...(fields.provider === undefined ? {} : { provider: fields.provider }),
    ...(fields.model_family === undefined ? {} : { model_family: fields.model_family }),
    class: fields.class,
    tokens_in: fields.tokens_in,
    tokens_out: fields.tokens_out,
    cache_write: fields.cache_write,
    cache_read: fields.cache_read,
    ...(fields.thinking === undefined ? {} : { thinking: fields.thinking }),
    ...(fields.context_tokens === undefined ? {} : { context_tokens: fields.context_tokens }),
    ...(fields.context_window === undefined ? {} : { context_window: fields.context_window }),
    ...(fields.ttft_ms === undefined ? {} : { ttft_ms: fields.ttft_ms }),
    ...(fields.tokens_per_s === undefined ? {} : { tokens_per_s: fields.tokens_per_s }),
    ...(fields.stop_reason === undefined ? {} : { stop_reason: fields.stop_reason }),
    ...(fields.reason === undefined ? {} : { reason: fields.reason }),
  };
}

export interface ApprovalFields {
  readonly approval_id: string;
  readonly action: string;
  readonly rule: string;
  readonly tool: string;
  readonly decision?: ApprovalDecision;
  readonly decided_by?: string;
}

export function approvalData(fields: ApprovalFields): Readonly<Record<string, unknown>> {
  return {
    approval_id: fields.approval_id,
    action: fields.action,
    rule: fields.rule,
    tool: fields.tool,
    ...(fields.decision === undefined ? {} : { decision: fields.decision }),
    ...(fields.decided_by === undefined ? {} : { decided_by: fields.decided_by }),
  };
}

export interface ContextFields {
  readonly tokens_used: number;
  readonly window: number;
}

export function contextData(fields: ContextFields): Readonly<Record<string, unknown>> {
  return {
    tokens_used: fields.tokens_used,
    window: fields.window,
  };
}

export interface MetricFields {
  readonly host: string;
  readonly name: string;
  readonly value: number;
  readonly unit: string;
}

export function metricData(fields: MetricFields): Readonly<Record<string, unknown>> {
  return {
    host: fields.host,
    name: fields.name,
    value: fields.value,
    unit: fields.unit,
  };
}

/**
 * PROVISIONAL machine registry.
 *
 * The hub has no machine registry until M6. These entries are the mock's own
 * guesses, keyed by metric host: the role, the fixed description prefix, the
 * RAM/disk/unified-memory totals and the location or role detail the hardware
 * panel shows. Replace this when the hub's machine registry defines the real
 * data.
 */
export type MachineRole = 'client' | 'hub' | 'spark';

export interface ProvisionalMachine {
  readonly role: MachineRole;
  readonly description: string;
  readonly ramTotalGb?: number;
  readonly diskTotalGb?: number;
  readonly unifiedMemoryTotalGb?: number;
  readonly location?: string;
  readonly roleDetail?: string;
  /** Shown instead of a wattage when the host reports no power metric. */
  readonly powerFallback?: string;
}

export const PROVISIONAL_MACHINES: Readonly<Record<string, ProvisionalMachine>> = {
  laptop: {
    role: 'client',
    description: 'client',
    ramTotalGb: 32,
  },
  hub: {
    role: 'hub',
    description: 'hub',
    ramTotalGb: 16,
    diskTotalGb: 512,
    location: 'Ohio',
    powerFallback: 'VPS',
  },
  'spark-01': {
    role: 'spark',
    description: 'DGX Spark',
    unifiedMemoryTotalGb: 128,
    roleDetail: 'model server',
  },
  'spark-02': {
    role: 'spark',
    description: 'DGX Spark',
    unifiedMemoryTotalGb: 128,
    roleDetail: 'model server',
  },
};

export function provisionalMachine(host: string): ProvisionalMachine | undefined {
  return PROVISIONAL_MACHINES[host];
}

/**
 * Hook fields seen in the owner's Claude Code test, not yet emitted by the
 * adapter. Provisional until the backend's event contract defines them.
 */

export function promptId(event: CrucibleEvent): string | undefined {
  const value = dataString(event, 'prompt_id');
  return value === undefined || value === '' ? undefined : value;
}

export function promptOrigin(event: CrucibleEvent): 'user' | 'agent' {
  return dataString(event, 'origin') === 'agent' ? 'agent' : 'user';
}

export function isInternalSubagent(event: CrucibleEvent): boolean {
  return event.kind === 'subagent.end' && dataBoolean(event, 'internal') === true;
}

export interface ToolAgent {
  readonly agentId: string;
  readonly agentType: string | undefined;
}

export function toolAgent(event: CrucibleEvent): ToolAgent | undefined {
  if (event.kind !== 'tool.start' && event.kind !== 'tool.end') {
    return undefined;
  }
  const agentId = dataString(event, 'agent_id');
  if (agentId === undefined || agentId === '') {
    return undefined;
  }
  return { agentId, agentType: dataString(event, 'agent_type') };
}

/**
 * Whether a model call belongs to the session's main conversation. Side calls
 * (`title`, `quota`, `other`) still count toward tokens, tok/s and provider
 * stations but must not replace the session's context or model label. Events
 * from older gateways without a `class` field are main calls.
 */
export function isTurnModelCall(event: CrucibleEvent): boolean {
  const classText = dataString(event, 'class');
  return classText === undefined || classText === '' || classText === 'turn';
}

export interface ModelFieldValues {
  readonly model?: string;
  readonly provider?: ModelProvider;
  readonly model_family?: ModelFamily;
  readonly class?: ModelClass;
  readonly tokens_in?: number;
  readonly tokens_out?: number;
  readonly cache_write?: number;
  readonly cache_read?: number;
  readonly thinking?: number;
  readonly context_tokens?: number;
  readonly context_window?: number;
  readonly ttft_ms?: number;
  readonly tokens_per_s?: number;
  readonly stop_reason?: string;
  readonly reason?: string;
}

export function modelFields(event: CrucibleEvent): ModelFieldValues {
  const model = dataString(event, 'model');
  const providerText = dataString(event, 'provider');
  const provider =
    providerText === 'anthropic' || providerText === 'deepseek' ? providerText : undefined;
  const familyText = dataString(event, 'model_family');
  const modelFamily =
    familyText === 'opus' ||
    familyText === 'sonnet' ||
    familyText === 'haiku' ||
    familyText === 'fable'
      ? familyText
      : undefined;
  const classText = dataString(event, 'class');
  const modelClass =
    classText === 'turn' || classText === 'title' || classText === 'quota' || classText === 'other'
      ? classText
      : undefined;
  // The gateway emits the Anthropic usage names; the mock still uses the
  // provisional aliases. Accept both and normalize to the mock's names.
  const tokensIn = dataNumber(event, 'input_tokens') ?? dataNumber(event, 'tokens_in');
  const tokensOut = dataNumber(event, 'output_tokens') ?? dataNumber(event, 'tokens_out');
  const cacheWrite =
    dataNumber(event, 'cache_creation_input_tokens') ?? dataNumber(event, 'cache_write');
  const cacheRead = dataNumber(event, 'cache_read_input_tokens') ?? dataNumber(event, 'cache_read');
  const thinking = dataNumber(event, 'thinking');
  const contextTokens = dataNumber(event, 'context_tokens');
  const contextWindow = dataNumber(event, 'context_window');
  const ttftMs = dataNumber(event, 'ttft_ms');
  const tokensPerS = dataNumber(event, 'tokens_per_s');
  const stopReason = dataString(event, 'stop_reason');
  const reason = dataString(event, 'reason');
  return {
    ...(model === undefined ? {} : { model }),
    ...(provider === undefined ? {} : { provider }),
    ...(modelFamily === undefined ? {} : { model_family: modelFamily }),
    ...(modelClass === undefined ? {} : { class: modelClass }),
    ...(tokensIn === undefined ? {} : { tokens_in: tokensIn }),
    ...(tokensOut === undefined ? {} : { tokens_out: tokensOut }),
    ...(cacheWrite === undefined ? {} : { cache_write: cacheWrite }),
    ...(cacheRead === undefined ? {} : { cache_read: cacheRead }),
    ...(thinking === undefined ? {} : { thinking }),
    ...(contextTokens === undefined ? {} : { context_tokens: contextTokens }),
    ...(contextWindow === undefined ? {} : { context_window: contextWindow }),
    ...(ttftMs === undefined ? {} : { ttft_ms: ttftMs }),
    ...(tokensPerS === undefined ? {} : { tokens_per_s: tokensPerS }),
    ...(stopReason === undefined ? {} : { stop_reason: stopReason }),
    ...(reason === undefined ? {} : { reason }),
  };
}

export interface ContextFieldValues {
  readonly tokens_used?: number;
  readonly window?: number;
}

export function contextFields(event: CrucibleEvent): ContextFieldValues {
  const tokensUsed = dataNumber(event, 'tokens_used');
  const window = dataNumber(event, 'window');
  return {
    ...(tokensUsed === undefined ? {} : { tokens_used: tokensUsed }),
    ...(window === undefined ? {} : { window }),
  };
}

export interface ApprovalFieldValues {
  readonly approval_id?: string;
  readonly action?: string;
  readonly rule?: string;
  readonly tool?: string;
  readonly decision?: ApprovalDecision;
  readonly decided_by?: string;
}

export function approvalFields(event: CrucibleEvent): ApprovalFieldValues {
  const approvalId = dataString(event, 'approval_id');
  const action = dataString(event, 'action');
  const rule = dataString(event, 'rule');
  const tool = dataString(event, 'tool');
  const decisionText = dataString(event, 'decision');
  const decision =
    decisionText === 'approved' || decisionText === 'denied' ? decisionText : undefined;
  const decidedBy = dataString(event, 'decided_by');
  return {
    ...(approvalId === undefined ? {} : { approval_id: approvalId }),
    ...(action === undefined ? {} : { action }),
    ...(rule === undefined ? {} : { rule }),
    ...(tool === undefined ? {} : { tool }),
    ...(decision === undefined ? {} : { decision }),
    ...(decidedBy === undefined ? {} : { decided_by: decidedBy }),
  };
}
