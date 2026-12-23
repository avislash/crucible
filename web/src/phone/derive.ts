import {
  dataString,
  promptEventData,
  toolEventData,
  turnEndEventData,
  type ToolEventData,
} from '../api/data';
import type { CrucibleEvent } from '../api/event';
import {
  approvalFields,
  modelFields,
  promptOrigin,
  type MachineRole,
  type ModelProvider,
} from '../api/mock/provisional';
import { classifyTool, inputString } from '../feed/classify';
import { formatClock, formatTokens } from '../feed/format';
import {
  deriveMachines,
  OFFLINE_AFTER_MS,
  type HardwareMachine,
  type MachineBar,
} from '../hardware/derive';
import {
  selectMachines,
  selectSessionLabels,
  selectSessions,
  type SessionSummary,
} from '../state/selectors';
import {
  SessionAggregateStore,
  type AggregateSnapshot,
  type SessionAggregate,
} from '../state/sessionAggregates';
import {
  buildSessionIdentityResolver,
  isGatewayEvent,
  type SessionIdentityResolver,
} from '../state/sessionIdentity';
import {
  accumulateSessionModel,
  emptySessionModelState,
  modelDisplay,
} from '../state/sessionModel';
import { harnessDisplayName, sessionLabel } from '../state/sessionLabel';
import { selectTurns, type Turn } from '../state/turns';

/** How long a reported model response still counts toward a session's tok/s. */
export const TPS_WINDOW_MS = 10_000;
/** Phone screens use a warmer amber threshold than the desktop hardware panel. */
export const PHONE_WARM_C = 74;
export const PHONE_HOT_C = 80;

function parseTs(ts: string): number {
  const value = Date.parse(ts);
  return Number.isFinite(value) ? value : 0;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function firstStringValue(input: unknown): string | undefined {
  if (!isRecord(input)) {
    return undefined;
  }
  for (const value of Object.values(input)) {
    if (typeof value === 'string' && value !== '') {
      return value;
    }
  }
  return undefined;
}

export { harnessDisplayName };

/* ------------------------------------------------------------------------- */
/* Pending approvals                                                          */
/* ------------------------------------------------------------------------- */

export interface PendingApproval {
  readonly key: string;
  readonly session: string;
  readonly summary: string;
}

export interface ApprovalSummary {
  readonly count: number;
  readonly first: PendingApproval | null;
}

function pendingApprovalMap(
  events: readonly CrucibleEvent[],
  resolver: SessionIdentityResolver = buildSessionIdentityResolver(events),
): Map<string, PendingApproval> {
  const labels = selectSessionLabels(events);
  const pending = new Map<string, PendingApproval>();

  for (const event of events) {
    const session = resolver.resolveEventSession(event);
    if (session === null) {
      continue;
    }

    if (event.kind === 'approval.request') {
      const fields = approvalFields(event);
      const approvalId = fields.approval_id;
      const key = `${session}\u0000${
        approvalId !== undefined && approvalId !== '' ? approvalId : event.id
      }`;
      const label = labels.get(session) ?? sessionLabel(session, undefined, event.harness);
      const action = fields.action ?? fields.tool ?? 'approval';
      pending.set(key, { key, session, summary: `${label} wants to ${action}` });
    } else if (event.kind === 'approval.decision') {
      const approvalId = approvalFields(event).approval_id;
      if (approvalId !== undefined && approvalId !== '') {
        pending.delete(`${session}\u0000${approvalId}`);
      }
    }
  }

  return pending;
}

export function derivePendingApprovals(events: readonly CrucibleEvent[]): ApprovalSummary {
  const pending = pendingApprovalMap(events);
  let first: PendingApproval | null = null;
  for (const approval of pending.values()) {
    first = approval;
    break;
  }
  return { count: pending.size, first };
}

/* ------------------------------------------------------------------------- */
/* Context, tok/s and model kind                                              */
/* ------------------------------------------------------------------------- */

export interface ContextReading {
  readonly percent: number | null;
  readonly tokensUsed: number | null;
  readonly window: number | null;
}

function contextPercent(tokensUsed: number, window: number): number {
  return Math.min(100, Math.max(0, Math.round((tokensUsed / window) * 100)));
}

function contextReadingFromAggregate(session: SessionAggregate): ContextReading {
  if (
    session.contextTokens === null ||
    session.contextWindow === null ||
    session.contextWindow <= 0
  ) {
    return { percent: null, tokensUsed: null, window: null };
  }
  return {
    percent: contextPercent(session.contextTokens, session.contextWindow),
    tokensUsed: session.contextTokens,
    window: session.contextWindow,
  };
}

export function deriveSessionContext(
  snapshot: AggregateSnapshot,
  events: readonly CrucibleEvent[],
  session: string,
): ContextReading {
  const aggregate = snapshot.sessions.get(session);
  if (aggregate !== undefined) {
    return contextReadingFromAggregate(aggregate);
  }
  return deriveContext(events, session);
}

export function deriveContext(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver = buildSessionIdentityResolver(events),
): ContextReading {
  const state = emptySessionModelState();
  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session) {
      continue;
    }
    accumulateSessionModel(state, event, parseTs(event.ts), {
      gateway: isGatewayEvent(event),
    });
  }

  const context = modelDisplay(state).context;
  if (context === null) {
    return { percent: null, tokensUsed: null, window: null };
  }
  return {
    percent: contextPercent(context.tokens, context.window),
    tokensUsed: context.tokens,
    window: context.window,
  };
}

function sessionTps(
  events: readonly CrucibleEvent[],
  session: string,
  now: number,
  resolver: SessionIdentityResolver = buildSessionIdentityResolver(events),
): number | null {
  let latest: { ts: number; rate: number } | null = null;

  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session || event.kind !== 'model.response') {
      continue;
    }
    const rate = modelFields(event).tokens_per_s;
    if (rate === undefined) {
      continue;
    }
    const ts = parseTs(event.ts);
    if (latest === null || ts >= latest.ts) {
      latest = { ts, rate };
    }
  }

  if (latest === null || now - latest.ts > TPS_WINDOW_MS) {
    return null;
  }
  return Math.round(latest.rate);
}

function providerForModel(model: string | undefined): ModelProvider | null {
  if (model === undefined) {
    return null;
  }
  const lower = model.toLowerCase();
  if (lower.includes('deepseek')) {
    return 'deepseek';
  }
  if (
    lower.includes('claude') ||
    lower.includes('opus') ||
    lower.includes('sonnet') ||
    lower.includes('haiku')
  ) {
    return 'anthropic';
  }
  return null;
}

function sessionProvider(session: SessionAggregate): string | null {
  let provider: string | null = null;
  let latest = Number.NEGATIVE_INFINITY;

  for (const [key, entry] of session.model) {
    if (entry.uses <= 0 && entry.lastUse <= 0) {
      continue;
    }
    if (entry.lastUse >= latest) {
      latest = entry.lastUse;
      provider = key;
    }
  }

  if (provider !== null) {
    return provider;
  }
  return providerForModel(session.modelLabel ?? session.startedModel ?? undefined);
}

function providerDot(provider: string | null): string {
  switch (provider) {
    case 'anthropic':
      return 'var(--kind-cloud)';
    case 'deepseek':
      return 'var(--kind-spark)';
    default:
      return 'var(--text-muted)';
  }
}

/* ------------------------------------------------------------------------- */
/* Tools and model calls                                                      */
/* ------------------------------------------------------------------------- */

function toolName(event: CrucibleEvent, data: ToolEventData): string {
  if (data.tool !== undefined && data.tool !== '') {
    return data.tool;
  }
  if (event.target !== '') {
    return event.target;
  }
  return 'tool';
}

function toolPairKey(event: CrucibleEvent, data: ToolEventData): string {
  const id = data.tool_use_id;
  return id !== undefined && id !== '' ? id : event.id;
}

export function toolArgument(tool: string, input: unknown): string {
  switch (tool) {
    case 'Bash':
      return inputString(input, 'command') ?? '';
    case 'Read':
    case 'Write':
    case 'Edit':
    case 'MultiEdit':
    case 'NotebookEdit':
    case 'NotebookRead':
      return inputString(input, 'file_path') ?? inputString(input, 'notebook_path') ?? '';
    case 'Grep':
    case 'Glob':
      return inputString(input, 'pattern') ?? '';
    case 'LS':
      return inputString(input, 'path') ?? '';
    case 'WebFetch':
      return inputString(input, 'url') ?? '';
    case 'WebSearch':
      return inputString(input, 'query') ?? '';
    case 'Task':
    case 'Agent': {
      const description = inputString(input, 'description');
      const subagentType = inputString(input, 'subagent_type');
      if (description !== undefined) {
        return subagentType === undefined ? description : `${description} (${subagentType})`;
      }
      return subagentType ?? '';
    }
    default:
      return firstStringValue(input) ?? '';
  }
}

export function formatToolOutput(value: unknown): string | null {
  if (value === undefined || value === null) {
    return null;
  }
  if (typeof value === 'string') {
    return value === '' ? null : value;
  }
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return null;
  }
}

interface RunningToolInfo {
  readonly key: string;
  readonly tool: string;
  readonly command: string;
  readonly ts: number;
}

function latestRunningTool(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver = buildSessionIdentityResolver(events),
): RunningToolInfo | null {
  const pending = new Map<string, RunningToolInfo>();

  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session) {
      continue;
    }
    if (event.kind !== 'tool.start' && event.kind !== 'tool.end') {
      continue;
    }

    const data = toolEventData(event);
    const key = toolPairKey(event, data);
    if (event.kind === 'tool.start') {
      const tool = toolName(event, data);
      pending.set(key, {
        key,
        tool,
        command: classifyTool(tool, data.input, event.machine).command,
        ts: parseTs(event.ts),
      });
    } else {
      pending.delete(key);
    }
  }

  let latest: RunningToolInfo | null = null;
  for (const info of pending.values()) {
    if (latest === null || info.ts >= latest.ts) {
      latest = info;
    }
  }
  return latest;
}

function hasPendingModel(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver = buildSessionIdentityResolver(events),
): boolean {
  let pending = 0;

  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session) {
      continue;
    }
    if (event.kind === 'model.request') {
      pending += 1;
    } else if (event.kind === 'model.response') {
      pending = Math.max(0, pending - 1);
    }
  }

  return pending > 0;
}

/* ------------------------------------------------------------------------- */
/* Home: agents and model totals                                              */
/* ------------------------------------------------------------------------- */

export interface AgentCard {
  readonly session: string;
  readonly name: string;
  readonly harnessName: string;
  readonly percent: number | null;
  readonly dot: string;
  readonly doing: string;
  readonly meta: string;
  readonly child: boolean;
  readonly parentSession: string | null;
  readonly parentName: string | null;
  readonly machine: string;
  readonly model: string | null;
  readonly provider: string | null;
  readonly tps: number;
}

interface AgentContext {
  readonly events: readonly CrucibleEvent[];
  readonly waiting: ReadonlySet<string>;
  readonly now: number;
  readonly resolver: SessionIdentityResolver;
}

function hasPendingAggregateModel(session: SessionAggregate): boolean {
  for (const queue of session.pendingModels.values()) {
    if (queue.length > 0) {
      return true;
    }
  }
  return false;
}

function aggregateTps(session: SessionAggregate, now: number): number | null {
  if (session.tokensPerSec === null || now - session.tokensPerSecAt > TPS_WINDOW_MS) {
    return null;
  }
  return Math.round(session.tokensPerSec);
}

function agentCard(
  context: AgentContext,
  session: SessionAggregate,
  parentSession: string | null,
  parentName: string | null,
  child: boolean,
): AgentCard {
  const provider = sessionProvider(session);
  const contextReading = contextReadingFromAggregate(session);
  const waitingForApproval = context.waiting.has(session.id);
  const running = latestRunningTool(context.events, session.id, context.resolver);
  const modelPending = hasPendingAggregateModel(session);

  const doing = waitingForApproval
    ? 'Waiting for your approval'
    : running !== null
      ? `Running ${running.command}`
      : 'Idle';

  const tps =
    waitingForApproval || (running === null && !modelPending)
      ? 0
      : (aggregateTps(session, context.now) ?? 0);

  const model = session.modelLabel ?? session.startedModel ?? null;
  const meta = child
    ? `${model ?? 'model'} · from ${parentName ?? 'parent'} · ${tps} tok/s`
    : waitingForApproval
      ? `${model ?? 'model'} · ${session.machine} · paused`
      : `${model ?? 'model'} · ${session.machine} · ${tps} tok/s`;

  return {
    session: session.id,
    name: session.label,
    harnessName: harnessDisplayName(session.harness),
    percent: contextReading.percent,
    dot: providerDot(provider),
    doing: child ? `↳ ${doing}` : doing,
    meta,
    child,
    parentSession,
    parentName,
    machine: session.machine,
    model,
    provider,
    tps,
  };
}

export function deriveAgentsFromAggregates(
  snapshot: AggregateSnapshot,
  events: readonly CrucibleEvent[],
  now: number,
): readonly AgentCard[] {
  const resolver = buildSessionIdentityResolver(events);
  const pending = pendingApprovalMap(events, resolver);
  const waiting = new Set<string>();
  for (const approval of pending.values()) {
    waiting.add(approval.session);
  }

  const context: AgentContext = { events, waiting, now, resolver };
  const active = [...snapshot.sessions.values()].filter(
    (session) => session.hasStarted && session.endedAt === null,
  );
  const roots = active.filter((session) => session.parentSession === null);
  const cards: AgentCard[] = [];

  for (const root of roots) {
    cards.push(agentCard(context, root, null, null, false));

    const children = active.filter((session) => session.parentSession === root.id);
    children.forEach((child) => {
      cards.push(agentCard(context, child, root.id, root.label, true));
    });
  }

  return cards;
}

export function deriveAgents(events: readonly CrucibleEvent[], now: number): readonly AgentCard[] {
  const store = new SessionAggregateStore();
  for (const event of events) {
    store.add(event);
  }
  return deriveAgentsFromAggregates(store.snapshot(now), events, now);
}

export interface ModelTotals {
  readonly anthropic: number;
  readonly deepseek: number;
}

export function modelTotals(agents: readonly AgentCard[]): ModelTotals {
  let anthropic = 0;
  let deepseek = 0;

  for (const agent of agents) {
    if (agent.provider === 'anthropic') {
      anthropic += agent.tps;
    } else if (agent.provider === 'deepseek') {
      deepseek += agent.tps;
    }
  }

  return { anthropic, deepseek };
}

export interface ModelCard {
  readonly provider: string;
  readonly label: string;
  readonly dotColor: string;
  readonly tps: number | null;
}

function modelCardLabel(provider: string): string {
  if (provider === 'anthropic') {
    return 'Anthropic';
  }
  if (provider === 'deepseek') {
    return 'DeepSeek · Sparks';
  }
  return provider;
}

function compareModelProviders(left: string, right: string): number {
  if (left === 'anthropic') {
    return right === 'anthropic' ? 0 : -1;
  }
  if (right === 'anthropic') {
    return 1;
  }
  return left.localeCompare(right);
}

export function deriveModelCards(snapshot: AggregateSnapshot, now: number): readonly ModelCard[] {
  const cards = new Map<string, { tps: number; hasRate: boolean }>();

  for (const session of snapshot.sessions.values()) {
    for (const [provider, entry] of session.model) {
      if (entry.uses <= 0 && entry.lastUse <= 0) {
        continue;
      }
      let card = cards.get(provider);
      if (card === undefined) {
        card = { tps: 0, hasRate: false };
        cards.set(provider, card);
      }
      if (entry.rate !== null) {
        card.hasRate = true;
        if (now - entry.rateAt <= TPS_WINDOW_MS) {
          card.tps += Math.round(entry.rate);
        }
      }
    }
  }

  return [...cards.entries()]
    .map(([provider, card]) => ({
      provider,
      label: modelCardLabel(provider),
      dotColor: providerDot(provider),
      tps: card.hasRate ? card.tps : null,
    }))
    .sort((left, right) => compareModelProviders(left.provider, right.provider));
}

/* ------------------------------------------------------------------------- */
/* Phone temperature thresholds                                               */
/* ------------------------------------------------------------------------- */

export type PhoneTemperatureTone = 'normal' | 'warm' | 'hot' | 'muted';

export function phoneTemperatureTone(value: number | null): PhoneTemperatureTone {
  if (value === null) {
    return 'muted';
  }
  if (value >= PHONE_HOT_C) {
    return 'hot';
  }
  if (value >= PHONE_WARM_C) {
    return 'warm';
  }
  return 'normal';
}

export function phoneTemperatureText(value: number | null): string {
  return value === null ? '—' : `${Math.round(value)}°C`;
}

function machineDotFor(machine: HardwareMachine): string {
  if (!machine.online) {
    return 'var(--text-muted)';
  }
  const temperature = machine.metrics.temperatureC;
  if (temperature !== null && temperature >= PHONE_HOT_C) {
    return 'var(--danger)';
  }
  if (temperature !== null && temperature >= PHONE_WARM_C) {
    return 'var(--warn)';
  }
  return 'var(--ok)';
}

/* ------------------------------------------------------------------------- */
/* Home: machines row                                                         */
/* ------------------------------------------------------------------------- */

export interface MachineDot {
  readonly host: string;
  readonly color: string;
}

export interface MachineSummary {
  readonly dots: readonly MachineDot[];
  readonly warning: string | null;
}

export function deriveMachineSummary(
  events: readonly CrucibleEvent[],
  now: number,
): MachineSummary {
  const hardware = deriveMachines(events, now);
  const byHost = new Map<string, HardwareMachine>();
  for (const machine of hardware) {
    byHost.set(machine.host, machine);
  }

  const dots = selectMachines(events).map((host) => {
    const machine = byHost.get(host);
    return {
      host,
      color: machine === undefined ? 'var(--text-muted)' : machineDotFor(machine),
    };
  });

  let hottest: HardwareMachine | null = null;
  for (const machine of hardware) {
    const temperature = machine.metrics.temperatureC;
    if (!machine.online || temperature === null || temperature < PHONE_WARM_C) {
      continue;
    }
    if (hottest === null || temperature > (hottest.metrics.temperatureC ?? 0)) {
      hottest = machine;
    }
  }

  if (hottest === null) {
    return { dots, warning: null };
  }

  const temperature = Math.round(hottest.metrics.temperatureC ?? 0);
  return {
    dots,
    warning: `${hottest.host} ${temperature >= PHONE_HOT_C ? 'hot' : 'warm'}`,
  };
}

/* ------------------------------------------------------------------------- */
/* Machines screen                                                            */
/* ------------------------------------------------------------------------- */

export interface PhoneMachine {
  readonly host: string;
  readonly role: MachineRole;
  readonly description: string;
  readonly online: boolean;
  readonly dot: string;
  readonly powerText: string;
  readonly temperatureText: string;
  readonly temperatureTone: PhoneTemperatureTone;
  readonly temperatureC: number | null;
  readonly bars: readonly MachineBar[];
  readonly note: string | null;
}

export interface PhoneMachines {
  readonly machines: readonly PhoneMachine[];
  readonly hottest: PhoneMachine | null;
}

function clientNote(
  sessions: readonly SessionSummary[],
  host: string,
  role: MachineRole,
): string | null {
  if (role !== 'client') {
    return null;
  }

  const onHost = sessions.filter((session) => session.active && session.machine === host);
  if (onHost.length === 0) {
    return null;
  }

  const delegated = onHost.filter((session) => session.parentSession !== null).length;
  const sessionText = `${onHost.length} session${onHost.length === 1 ? '' : 's'}`;
  if (delegated === 0) {
    return sessionText;
  }
  return `${sessionText} · ${delegated} delegated job${delegated === 1 ? '' : 's'}`;
}

export function derivePhoneMachines(events: readonly CrucibleEvent[], now: number): PhoneMachines {
  const hardware = deriveMachines(events, now);
  const sessions = selectSessions(events);

  const machines = hardware.map((machine) => {
    const temperature = machine.metrics.temperatureC;
    return {
      host: machine.host,
      role: machine.role,
      description: machine.description,
      online: machine.online,
      dot: machineDotFor(machine),
      powerText: machine.powerText,
      temperatureText: phoneTemperatureText(temperature),
      temperatureTone: phoneTemperatureTone(temperature),
      temperatureC: temperature,
      bars: machine.bars,
      note: clientNote(sessions, machine.host, machine.role),
    };
  });

  let hottest: PhoneMachine | null = null;
  for (const machine of machines) {
    if (!machine.online || machine.temperatureC === null || machine.temperatureC < PHONE_WARM_C) {
      continue;
    }
    if (hottest === null || machine.temperatureC > (hottest.temperatureC ?? 0)) {
      hottest = machine;
    }
  }

  return { machines, hottest };
}

/* ------------------------------------------------------------------------- */
/* Session rows                                                               */
/* ------------------------------------------------------------------------- */

export interface SessionRow {
  readonly id: string;
  readonly badge: string;
  readonly badgeTone: 'claude' | 'hermes' | 'other';
  readonly title: string;
  readonly where: string;
  readonly state: string;
  readonly stateTone: 'ok' | 'danger' | 'warn' | 'muted';
  readonly summary: string | null;
  readonly stats: string | null;
  readonly active: boolean;
  readonly machine: string;
  readonly cwd: string | null;
  readonly model: string | null;
  readonly harness: string;
  readonly label: string;
}

export interface SessionRows {
  readonly running: readonly SessionRow[];
  readonly past: readonly SessionRow[];
}

function badgeFor(harness: string): Pick<SessionRow, 'badge' | 'badgeTone'> {
  if (harness === 'claude-code') {
    return { badge: 'CC', badgeTone: 'claude' };
  }
  if (harness === 'hermes') {
    return { badge: 'HE', badgeTone: 'hermes' };
  }
  const badge = harness.slice(0, 2).toUpperCase();
  return { badge: badge === '' ? '??' : badge, badgeTone: 'other' };
}

export function firstPrompt(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver = buildSessionIdentityResolver(events),
): string | null {
  let fallback: string | null = null;

  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session || event.kind !== 'prompt') {
      continue;
    }
    const text = promptEventData(event).prompt;
    if (text === undefined || text.trim() === '') {
      continue;
    }
    if (promptOrigin(event) === 'user') {
      return text;
    }
    fallback ??= text;
  }

  return fallback;
}

export function lastAssistantMessage(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver = buildSessionIdentityResolver(events),
): string | null {
  let last: string | null = null;

  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session || event.kind !== 'turn.end') {
      continue;
    }
    const text = turnEndEventData(event).last_assistant_message;
    if (text !== undefined && text !== '') {
      last = text;
    }
  }

  return last;
}

function sessionTokens(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver,
): number | null {
  let total = 0;
  let found = false;

  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session || event.kind !== 'model.response') {
      continue;
    }
    const fields = modelFields(event);
    const input = fields.tokens_in ?? 0;
    const output = fields.tokens_out ?? 0;
    if (input === 0 && output === 0) {
      continue;
    }
    total += input + output;
    found = true;
  }

  return found ? total : null;
}

function statsFor(
  events: readonly CrucibleEvent[],
  session: string,
  turns: readonly Turn[],
  resolver: SessionIdentityResolver,
): string | null {
  const parts: string[] = [];
  const turnCount = turns.filter((turn) => turn.session === session).length;
  if (turnCount > 0) {
    parts.push(`${turnCount} turn${turnCount === 1 ? '' : 's'}`);
  }

  const tokens = sessionTokens(events, session, resolver);
  if (tokens !== null) {
    parts.push(`${formatTokens(tokens)} tokens`);
  }

  const context = deriveContext(events, session, resolver);
  if (context.percent !== null) {
    parts.push(`${context.percent}% context`);
  }

  return parts.length === 0 ? null : parts.join(' · ');
}

function lastMetricAt(events: readonly CrucibleEvent[], host: string): number | null {
  let last: number | null = null;

  for (const event of events) {
    if (event.kind !== 'metric' || dataString(event, 'host') !== host) {
      continue;
    }
    const ts = parseTs(event.ts);
    if (last === null || ts > last) {
      last = ts;
    }
  }

  return last;
}

function isMachineOffline(events: readonly CrucibleEvent[], host: string, now: number): boolean {
  const last = lastMetricAt(events, host);
  return last !== null && now - last >= OFFLINE_AFTER_MS;
}

function sessionRow(
  events: readonly CrucibleEvent[],
  session: SessionSummary,
  labels: ReadonlyMap<string, string>,
  turns: readonly Turn[],
  waiting: ReadonlySet<string>,
  resolver: SessionIdentityResolver,
  now: number,
): SessionRow {
  const label = labels.get(session.id) ?? sessionLabel(session.id, session.cwd, session.harness);
  const badge = badgeFor(session.harness);
  const title = firstPrompt(events, session.id, resolver) ?? label;
  const where = session.cwd === undefined ? session.machine : `${session.machine} · ${session.cwd}`;
  const offline = isMachineOffline(events, session.machine, now);
  const isWaiting = waiting.has(session.id);

  let state: string;
  let stateTone: SessionRow['stateTone'];
  if (isWaiting) {
    state = 'waiting';
    stateTone = 'danger';
  } else if (offline) {
    state = 'offline';
    stateTone = 'warn';
  } else if (session.active) {
    state = 'running';
    stateTone = 'ok';
  } else {
    const time = session.endedAt === undefined ? '' : formatClock(session.endedAt).slice(0, 5);
    state = time === '' ? 'ended' : time;
    stateTone = 'muted';
  }

  return {
    id: session.id,
    badge: badge.badge,
    badgeTone: badge.badgeTone,
    title,
    where,
    state,
    stateTone,
    summary: lastAssistantMessage(events, session.id, resolver),
    stats: statsFor(events, session.id, turns, resolver),
    active: session.active,
    machine: session.machine,
    cwd: session.cwd ?? null,
    model: session.model ?? null,
    harness: session.harness,
    label,
  };
}

export function lastEventTime(events: readonly CrucibleEvent[]): string | null {
  let latest = 0;
  for (const event of events) {
    const eventTs = parseTs(event.ts);
    if (eventTs > latest) {
      latest = eventTs;
    }
  }
  return latest === 0 ? null : formatClock(new Date(latest).toISOString()).slice(0, 5);
}

export function deriveSessionRows(events: readonly CrucibleEvent[], now: number): SessionRows {
  const sessions = selectSessions(events).filter((session) => session.startedAt !== undefined);
  const labels = selectSessionLabels(events);
  const turns = selectTurns(events);
  const resolver = buildSessionIdentityResolver(events);
  const pending = pendingApprovalMap(events, resolver);
  const waiting = new Set<string>();
  for (const approval of pending.values()) {
    waiting.add(approval.session);
  }

  const runningSessions = sessions
    .filter((session) => session.active)
    .sort((left, right) => parseTs(right.lastEventAt) - parseTs(left.lastEventAt));
  const pastSessions = sessions
    .filter((session) => !session.active)
    .sort((left, right) => {
      const byEnded = parseTs(right.endedAt ?? '') - parseTs(left.endedAt ?? '');
      return byEnded !== 0 ? byEnded : parseTs(right.lastEventAt) - parseTs(left.lastEventAt);
    });

  return {
    running: runningSessions.map((session) =>
      sessionRow(events, session, labels, turns, waiting, resolver, now),
    ),
    past: pastSessions.map((session) =>
      sessionRow(events, session, labels, turns, waiting, resolver, now),
    ),
  };
}

/* ------------------------------------------------------------------------- */
/* Session transcript                                                         */
/* ------------------------------------------------------------------------- */

export type ToolStatus = 'running' | 'ok' | 'error' | 'delegated';

export interface TranscriptPrompt {
  readonly kind: 'prompt';
  readonly key: string;
  readonly text: string;
}

export interface TranscriptAssistant {
  readonly kind: 'assistant';
  readonly key: string;
  readonly text: string;
}

export interface TranscriptTool {
  readonly kind: 'tool';
  readonly key: string;
  readonly tool: string;
  readonly arg: string;
  readonly status: ToolStatus;
  readonly output: string | null;
}

interface MutableTranscriptTool {
  readonly kind: 'tool';
  readonly key: string;
  readonly tool: string;
  readonly arg: string;
  status: ToolStatus;
  output: string | null;
}

export interface TranscriptDelegated {
  readonly kind: 'delegated';
  readonly key: string;
  readonly session: string;
  readonly label: string;
  readonly detail: string | null;
  readonly output: string | null;
}

export type TranscriptItem =
  TranscriptPrompt | TranscriptAssistant | TranscriptTool | TranscriptDelegated;

export interface RunningLine {
  readonly text: string;
  readonly tone: 'warn';
}

export interface Transcript {
  readonly items: readonly TranscriptItem[];
  readonly running: RunningLine | null;
}

function toolOutput(data: ToolEventData): string | null {
  const output = formatToolOutput(data.output);
  if (output !== null) {
    return output;
  }
  if (data.truncated === true) {
    return '(details dropped: payload too large)';
  }
  if (data.error !== undefined && data.error !== '') {
    return data.error;
  }
  return null;
}

export function deriveTranscript(
  events: readonly CrucibleEvent[],
  session: string,
  now: number,
  active: boolean,
): Transcript {
  const labels = selectSessionLabels(events);
  const sessions = selectSessions(events);
  const resolver = buildSessionIdentityResolver(events);
  const childSessions = sessions.filter((entry) => entry.parentSession === session);

  const items: TranscriptItem[] = [];
  const tools = new Map<string, MutableTranscriptTool>();
  const delegated = new Set<string>();

  for (const event of events) {
    if (
      event.kind === 'session.start' &&
      event.parent_session !== null &&
      resolver.resolveSessionId(event.parent_session) === session
    ) {
      const childId = resolver.resolveEventSession(event);
      if (childId === null || childId === session) {
        continue;
      }
      const childLabel =
        labels.get(childId) ??
        sessionLabel(childId, sessions.find((entry) => entry.id === childId)?.cwd, event.harness);
      const detail =
        firstPrompt(events, childId, resolver) ??
        sessions.find((entry) => entry.id === childId)?.cwd ??
        null;
      items.push({
        kind: 'delegated',
        key: `delegated:${childId}`,
        session: childId,
        label: childLabel,
        detail,
        output: lastAssistantMessage(events, childId, resolver),
      });
      delegated.add(childId);
      continue;
    }

    if (resolver.resolveEventSession(event) !== session) {
      continue;
    }

    switch (event.kind) {
      case 'prompt': {
        if (promptOrigin(event) !== 'user') {
          break;
        }
        const text = promptEventData(event).prompt;
        if (text === undefined || text === '') {
          break;
        }
        items.push({ kind: 'prompt', key: event.id, text });
        break;
      }

      case 'turn.end': {
        const text = turnEndEventData(event).last_assistant_message;
        if (text === undefined || text === '') {
          break;
        }
        items.push({ kind: 'assistant', key: event.id, text });
        break;
      }

      case 'tool.start': {
        const data = toolEventData(event);
        const key = toolPairKey(event, data);
        const existing = tools.get(key);
        if (existing?.status === 'running') {
          break;
        }
        const tool = toolName(event, data);
        const item: MutableTranscriptTool = {
          kind: 'tool',
          key: `tool:${key}`,
          tool,
          arg: toolArgument(tool, data.input),
          status: 'running',
          output: null,
        };
        tools.set(key, item);
        items.push(item);
        break;
      }

      case 'tool.end': {
        const data = toolEventData(event);
        const key = toolPairKey(event, data);
        const existing = tools.get(key);
        const output = toolOutput(data);
        const status: ToolStatus = data.error !== undefined && data.error !== '' ? 'error' : 'ok';

        if (existing !== undefined) {
          existing.status = status;
          existing.output = output;
          break;
        }

        const tool = toolName(event, data);
        items.push({
          kind: 'tool',
          key: `tool:${key}`,
          tool,
          arg: toolArgument(tool, data.input),
          status,
          output,
        });
        break;
      }

      default:
        break;
    }
  }

  for (const child of childSessions) {
    if (delegated.has(child.id)) {
      continue;
    }
    items.push({
      kind: 'delegated',
      key: `delegated:${child.id}`,
      session: child.id,
      label: labels.get(child.id) ?? sessionLabel(child.id, child.cwd, child.harness),
      detail: firstPrompt(events, child.id, resolver) ?? child.cwd ?? null,
      output: lastAssistantMessage(events, child.id, resolver),
    });
    delegated.add(child.id);
  }

  let running: RunningLine | null = null;
  if (active) {
    const tool = latestRunningTool(events, session, resolver);
    const tps = sessionTps(events, session, now, resolver);
    const rate = tps === null ? '— tok/s' : `${tps} tok/s`;
    if (tool !== null) {
      running = { text: `Running ${tool.command} · ${rate}`, tone: 'warn' };
    } else if (hasPendingModel(events, session, resolver)) {
      running = { text: `Running model · ${rate}`, tone: 'warn' };
    }
  }

  return { items, running };
}

/* ------------------------------------------------------------------------- */
/* Offline last-known agents                                                  */
/* ------------------------------------------------------------------------- */

export interface OfflineAgent {
  readonly session: string;
  readonly name: string;
  readonly doing: string;
}

function offlineDoing(doing: string): string {
  if (doing === 'Waiting for your approval') {
    return 'was waiting for approval';
  }
  if (doing === 'Idle') {
    return 'was idle';
  }
  return `was ${doing.charAt(0).toLowerCase()}${doing.slice(1)}`;
}

export function offlineAgentsFromAgents(agents: readonly AgentCard[]): readonly OfflineAgent[] {
  return agents
    .filter((agent) => !agent.child)
    .map((agent) => ({
      session: agent.session,
      name: agent.name,
      doing: offlineDoing(agent.doing),
    }));
}

export function deriveOfflineAgents(
  events: readonly CrucibleEvent[],
  now: number,
): readonly OfflineAgent[] {
  return offlineAgentsFromAgents(deriveAgents(events, now));
}

/* ------------------------------------------------------------------------- */
/* Session screen header                                                      */
/* ------------------------------------------------------------------------- */

export interface SessionHeader {
  readonly title: string;
  readonly subtitle: string;
}

export function sessionHeader(session: SessionSummary): SessionHeader {
  return {
    title: sessionLabel(session.id, session.cwd, session.harness),
    subtitle: `${harnessDisplayName(session.harness)} · ${session.cwd ?? '—'} · ${session.machine} · ${session.model ?? '—'}`,
  };
}
