import { gapEventData, sessionEventData, subagentEventData, toolEventData } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import { isInternalSubagent, modelFields, promptId } from '../api/mock/provisional';
import {
  AGENTS_ACTIVE_WINDOW_MS,
  ERROR_BADGE_FADE_MS,
  LIVE_TPS_WINDOW_MS,
  SESSION_END_FADE_MS,
  SESSION_IDLE_REMOVE_MS,
  WAVE_DURATION_MS,
} from '../map/windows';
import { nodeKey, stationForTool, type NodeRef, type StationKind } from './nodes';
import {
  cloneSessionModelState,
  emptySessionModelState,
  mergeSessionModelState,
  modelDisplay,
  recordContextEvent,
  recordHookModel,
  recordTurnCall,
  type SessionModelState,
} from './sessionModel';
import {
  ClaudeHookSessionIndex,
  claudeSessionIdCandidates,
  isConversationChild,
  isGatewayEvent,
  normalizeClaudeSessionId,
  primaryClaudeSessionId,
} from './sessionIdentity';
import { sessionLabel } from './sessionLabel';

/**
 * Per-session aggregates updated as each event arrives. They never depend on
 * the raw event window, so the live map keeps a session's graph even while
 * busy sessions push its older events out of the EventStore.
 *
 * The store is bounded by evicting sessions that ended more than
 * SESSION_END_FADE_MS ago or have been idle for SESSION_IDLE_REMOVE_MS, never
 * by event count.
 */

export interface AggregateFailure {
  readonly id: string;
  readonly ts: number;
  readonly seq: number;
  readonly session: string;
  readonly nodeKey: string;
  readonly node: NodeRef;
}

export interface AggregateStation {
  readonly uses: number;
  readonly failureCount: number;
  readonly failures: readonly AggregateFailure[];
  readonly pending: number;
  readonly lastUse: number;
  readonly lastFailureAt: number | null;
  readonly rate: number | null;
  readonly rateAt: number;
}

export interface PendingModelRecord {
  readonly ts: number;
  readonly promptId: string | undefined;
  readonly provider: string;
}

export interface SessionAggregate {
  readonly id: string;
  readonly cwd: string | undefined;
  readonly label: string;
  readonly harness: string;
  readonly machine: string;
  readonly parentSession: string | null;
  readonly hasStarted: boolean;
  readonly startedAt: number | null;
  readonly endedAt: number | null;
  readonly lastActivity: number;
  readonly local: ReadonlyMap<StationKind, AggregateStation>;
  readonly mcp: ReadonlyMap<string, AggregateStation>;
  readonly model: ReadonlyMap<string, AggregateStation>;
  readonly pendingToolCount: number;
  readonly runningSubagents: number;
  readonly pendingModels: ReadonlyMap<string, readonly PendingModelRecord[]>;
  readonly contextTokens: number | null;
  readonly contextWindow: number | null;
  readonly contextAt: number;
  readonly modelLabel: string | null;
  readonly modelLabelAt: number;
  readonly startedModel: string | null;
  readonly tokensPerSec: number | null;
  readonly tokensPerSecAt: number;
  readonly lastModelFinishedAt: number | null;
}

export interface AggregateWave {
  readonly key: string;
  readonly session: string;
  readonly at: number;
}

export interface TokenBreakdown {
  readonly input: number;
  readonly output: number;
  readonly cacheWrite: number;
  readonly cacheRead: number;
}

export interface AggregateDay extends TokenBreakdown {
  readonly tokens: number;
  readonly mcpCalls: number;
  readonly unrecorded?: number;
}

export interface AggregateHubIdentity {
  readonly name: string | null;
  readonly location: string | null;
}

export interface AggregateSnapshot {
  readonly sessions: ReadonlyMap<string, SessionAggregate>;
  readonly waves: readonly AggregateWave[];
  readonly hub: AggregateHubIdentity;
  readonly days: ReadonlyMap<string, AggregateDay>;
  /** True while the stream is replaying buffered events. */
  readonly catchingUp: boolean;
}

export interface HeaderStats {
  readonly activeAgents: number;
  readonly liveTps: number;
  readonly tokensToday: number;
  readonly workTokensToday: number;
  readonly cachedTokensToday: number;
  readonly tokenBreakdownToday: TokenBreakdown;
  readonly mcpCallsToday: number;
}

interface MutableStation {
  uses: number;
  failureCount: number;
  failures: AggregateFailure[];
  pending: number;
  lastUse: number;
  lastFailureAt: number | null;
  rate: number | null;
  rateAt: number;
}

interface MutableSession {
  id: string;
  cwd: string | undefined;
  label: string;
  harness: string;
  machine: string;
  parentSession: string | null;
  hasStarted: boolean;
  hasPromptOrTurn: boolean;
  startedAt: number | null;
  endedAt: number | null;
  lastActivity: number;
  local: Map<StationKind, MutableStation>;
  mcp: Map<string, MutableStation>;
  model: Map<string, MutableStation>;
  openTools: Map<
    string,
    | { readonly station: 'local'; readonly kind: StationKind }
    | { readonly station: 'mcp'; readonly server: string }
  >;
  pendingToolCount: number;
  runningSubagents: number;
  subagentIds: Set<string>;
  pendingModels: Map<string, PendingModelRecord[]>;
  contextTokens: number | null;
  contextWindow: number | null;
  contextAt: number;
  modelLabel: string | null;
  modelLabelAt: number;
  startedModel: string | null;
  modelState: SessionModelState;
  tokensPerSec: number | null;
  tokensPerSecAt: number;
  lastModelFinishedAt: number | null;
}

interface MutableDay {
  tokens: number;
  input: number;
  output: number;
  cacheWrite: number;
  cacheRead: number;
  mcpCalls: number;
  unrecorded?: number;
}

interface SessionIdentity {
  id: string;
  cwd: string | undefined;
  label: string;
  harness: string;
  machine: string;
  parentSession: string | null;
  hasStarted: boolean;
  hasPromptOrTurn: boolean;
  startedAt: number | null;
  startedModel: string | null;
  contextTokens: number | null;
  contextWindow: number | null;
  contextAt: number;
  modelLabel: string | null;
  modelLabelAt: number;
  modelState: SessionModelState;
  tokensPerSec: number | null;
  tokensPerSecAt: number;
  lastModelFinishedAt: number | null;
}

interface ProvisionalGatewaySession {
  readonly claudeId: string;
  minTs: number;
  maxTs: number;
}

const MAX_WAVES = 256;
const MAX_DAYS = 7;
/**
 * Evicted sessions keep their full activity stats for a while ("archived"),
 * and their identity facts for much longer, so a session that later receives
 * events during a replay comes back with its session.start data intact.
 */
const MAX_ARCHIVED_SESSIONS = 512;
const MAX_IDENTITIES = 4096;

function emptyStation(): MutableStation {
  return {
    uses: 0,
    failureCount: 0,
    failures: [],
    pending: 0,
    lastUse: 0,
    lastFailureAt: null,
    rate: null,
    rateAt: 0,
  };
}

function emptySession(event: CrucibleEvent, ts: number): MutableSession {
  const id = event.session ?? '';
  const harness = event.harness;
  return {
    id,
    cwd: undefined,
    label: sessionLabel(id, undefined, harness),
    harness,
    machine: event.machine,
    parentSession: event.parent_session,
    hasStarted: false,
    hasPromptOrTurn: false,
    startedAt: null,
    endedAt: null,
    lastActivity: ts,
    local: new Map<StationKind, MutableStation>(),
    mcp: new Map<string, MutableStation>(),
    model: new Map<string, MutableStation>(),
    openTools: new Map(),
    pendingToolCount: 0,
    runningSubagents: 0,
    subagentIds: new Set<string>(),
    pendingModels: new Map<string, PendingModelRecord[]>(),
    contextTokens: null,
    contextWindow: null,
    contextAt: 0,
    modelLabel: null,
    modelLabelAt: 0,
    startedModel: null,
    modelState: emptySessionModelState(),
    tokensPerSec: null,
    tokensPerSecAt: 0,
    lastModelFinishedAt: null,
  };
}

function stationFor<K extends string>(map: Map<K, MutableStation>, key: K): MutableStation {
  let entry = map.get(key);
  if (entry === undefined) {
    entry = emptyStation();
    map.set(key, entry);
  }
  return entry;
}

function rewriteFailure(failure: AggregateFailure, sessionId: string): AggregateFailure {
  const node: NodeRef =
    failure.node.kind === 'station' ? { ...failure.node, session: sessionId } : failure.node;
  return { ...failure, session: sessionId, node, nodeKey: nodeKey(node) };
}

function rewriteStationFailures(map: Map<string, MutableStation>, sessionId: string): void {
  for (const entry of map.values()) {
    if (entry.failures.length > 0) {
      entry.failures = entry.failures.map((failure) => rewriteFailure(failure, sessionId));
    }
  }
}

function mergeStationMap(
  target: Map<string, MutableStation>,
  source: Map<string, MutableStation>,
  sessionId: string,
): void {
  for (const [key, entry] of source) {
    const rewritten: MutableStation = {
      ...entry,
      failures: entry.failures.map((failure) => rewriteFailure(failure, sessionId)),
    };
    const existing = target.get(key);
    if (existing === undefined) {
      target.set(key, rewritten);
      continue;
    }
    existing.uses += rewritten.uses;
    existing.failureCount += rewritten.failureCount;
    existing.failures.push(...rewritten.failures);
    existing.pending += rewritten.pending;
    existing.lastUse = Math.max(existing.lastUse, rewritten.lastUse);
    if (rewritten.lastFailureAt !== null) {
      existing.lastFailureAt = Math.max(existing.lastFailureAt ?? 0, rewritten.lastFailureAt);
    }
    if (rewritten.rate !== null && rewritten.rateAt >= existing.rateAt) {
      existing.rate = rewritten.rate;
      existing.rateAt = rewritten.rateAt;
    }
  }
}

function toolNameFor(event: CrucibleEvent): string | undefined {
  const tool = toolEventData(event).tool;
  if (tool !== undefined && tool !== '') {
    return tool;
  }
  return event.target === '' ? undefined : event.target;
}

function parseTs(ts: string): number | null {
  const value = Date.parse(ts);
  return Number.isFinite(value) ? value : null;
}

export function localDayKey(ms: number): string {
  const date = new Date(ms);
  const year = date.getFullYear();
  const month = String(date.getMonth() + 1).padStart(2, '0');
  const day = String(date.getDate()).padStart(2, '0');
  return `${year}-${month}-${day}`;
}

function refreshModelDisplay(session: MutableSession): void {
  const display = modelDisplay(session.modelState);
  session.modelLabel = display.model;
  session.modelLabelAt = display.modelLabelAt;
  if (display.context === null) {
    session.contextTokens = null;
    session.contextWindow = null;
    session.contextAt = 0;
  } else {
    session.contextTokens = display.context.tokens;
    session.contextWindow = display.context.window;
    session.contextAt = display.context.at;
  }
}

function pendingModelCount(session: {
  readonly pendingModels: ReadonlyMap<string, readonly PendingModelRecord[]>;
}): number {
  let count = 0;
  for (const queue of session.pendingModels.values()) {
    count += queue.length;
  }
  return count;
}

function mergeFoldedStations<K extends string>(
  entities: readonly MutableSession[],
  select: (session: MutableSession) => Map<K, MutableStation>,
  targetId: string,
): ReadonlyMap<K, AggregateStation> {
  const merged = new Map<K, MutableStation>();
  for (const entity of entities) {
    for (const [key, entry] of select(entity)) {
      const failures = entry.failures.map((failure) => rewriteFailure(failure, targetId));
      const existing = merged.get(key);
      if (existing === undefined) {
        merged.set(key, { ...entry, failures });
        continue;
      }
      existing.uses += entry.uses;
      existing.failureCount += entry.failureCount;
      existing.failures.push(...failures);
      existing.pending += entry.pending;
      existing.lastUse = Math.max(existing.lastUse, entry.lastUse);
      if (entry.lastFailureAt !== null) {
        existing.lastFailureAt = Math.max(existing.lastFailureAt ?? 0, entry.lastFailureAt);
      }
      if (entry.rate !== null && entry.rateAt >= existing.rateAt) {
        existing.rate = entry.rate;
        existing.rateAt = entry.rateAt;
      }
    }
  }
  return merged;
}

function foldHostedSession(
  parent: MutableSession,
  children: readonly MutableSession[],
): SessionAggregate {
  const entities: readonly MutableSession[] = [parent, ...children];
  let current = parent;
  for (const child of children) {
    if (child.lastActivity > current.lastActivity) {
      current = child;
    }
  }

  let startedAt: number | null = parent.startedAt;
  let lastActivity = parent.lastActivity;
  let tokensPerSec = parent.tokensPerSec;
  let tokensPerSecAt = parent.tokensPerSecAt;
  let lastModelFinishedAt = parent.lastModelFinishedAt;
  let pendingToolCount = parent.pendingToolCount;
  let runningSubagents = parent.runningSubagents;
  const pendingModels = new Map<string, PendingModelRecord[]>();
  for (const [provider, queue] of parent.pendingModels) {
    pendingModels.set(provider, [...queue]);
  }

  for (const child of children) {
    if (child.startedAt !== null && (startedAt === null || child.startedAt < startedAt)) {
      startedAt = child.startedAt;
    }
    lastActivity = Math.max(lastActivity, child.lastActivity);
    if (child.tokensPerSecAt > tokensPerSecAt) {
      tokensPerSec = child.tokensPerSec;
      tokensPerSecAt = child.tokensPerSecAt;
    }
    if (child.lastModelFinishedAt !== null) {
      lastModelFinishedAt = Math.max(
        lastModelFinishedAt ?? child.lastModelFinishedAt,
        child.lastModelFinishedAt,
      );
    }
    pendingToolCount += child.pendingToolCount;
    runningSubagents += child.runningSubagents;
    for (const [provider, queue] of child.pendingModels) {
      const existing = pendingModels.get(provider);
      if (existing === undefined) {
        pendingModels.set(provider, [...queue]);
      } else {
        existing.push(...queue);
      }
    }
  }

  return {
    id: parent.id,
    cwd: current.cwd,
    label: sessionLabel(parent.id, current.cwd, current.harness),
    harness: current.harness,
    machine: current.machine,
    parentSession: parent.parentSession,
    hasStarted: entities.some((entity) => entity.hasStarted),
    startedAt,
    endedAt: current.endedAt,
    lastActivity,
    local: mergeFoldedStations(entities, (session) => session.local, parent.id),
    mcp: mergeFoldedStations(entities, (session) => session.mcp, parent.id),
    model: mergeFoldedStations(entities, (session) => session.model, parent.id),
    pendingToolCount,
    runningSubagents,
    pendingModels,
    contextTokens: current.contextTokens,
    contextWindow: current.contextWindow,
    contextAt: current.contextAt,
    modelLabel: current.modelLabel,
    modelLabelAt: current.modelLabelAt,
    startedModel: current.startedModel,
    tokensPerSec,
    tokensPerSecAt,
    lastModelFinishedAt,
  };
}

export class SessionAggregateStore {
  private readonly sessions = new Map<string, MutableSession>();
  private readonly archived = new Map<string, MutableSession>();
  private readonly identities = new Map<string, SessionIdentity>();
  private readonly hooks = new ClaudeHookSessionIndex();
  private readonly provisionalGateway = new Map<string, ProvisionalGatewaySession>();
  private readonly rawClaudeIds = new Map<string, string>();
  private readonly firstHookEventAt = new Map<string, number>();
  private readonly waves: AggregateWave[] = [];
  private readonly days = new Map<string, MutableDay>();
  private hub: AggregateHubIdentity = { name: null, location: null };
  private sequence = 0;
  private latestEventTs = 0;
  private catchingUp = false;
  private version = 0;
  private cached: AggregateSnapshot | null = null;
  private cachedVersion = -1;

  add(event: CrucibleEvent): void {
    this.sequence += 1;
    const ts = parseTs(event.ts);
    if (ts === null) {
      return;
    }
    if (ts > this.latestEventTs) {
      this.latestEventTs = ts;
    }

    let changed = false;

    let sessionId: string | null = event.session;
    if (sessionId !== null) {
      if (isGatewayEvent(event)) {
        sessionId = this.resolveGatewaySession(event, ts);
      } else {
        if (this.observeHookSession(event, ts)) {
          changed = true;
        }
        sessionId = event.session;
      }
    } else if (event.kind === 'gap') {
      sessionId = this.resolveGapSession(event, ts);
    }

    if (event.kind === 'metric' && event.data.host === 'hub') {
      const location = typeof event.data.location === 'string' ? event.data.location : null;
      const nextName = 'hub';
      const nextLocation = location !== null && location !== '' ? location : this.hub.location;
      if (this.hub.name !== nextName || this.hub.location !== nextLocation) {
        this.hub = { name: nextName, location: nextLocation };
        changed = true;
      }
    }

    if (event.kind === 'model.response') {
      const fields = modelFields(event);
      this.addDay(
        localDayKey(ts),
        {
          input: fields.tokens_in ?? 0,
          output: fields.tokens_out ?? 0,
          cacheWrite: fields.cache_write ?? 0,
          cacheRead: fields.cache_read ?? 0,
        },
        0,
      );
      changed = true;
    }

    if (event.kind === 'gap' && gapEventData(event).reason === 'unrecorded') {
      const count = gapEventData(event).count ?? 1;
      this.addDay(localDayKey(ts), null, 0, count);
      changed = true;
    }

    if (event.kind === 'turn.end' && sessionId !== null) {
      this.waves.push({ key: event.id, session: sessionId, at: ts });
      while (this.waves.length > MAX_WAVES) {
        this.waves.shift();
      }
      changed = true;
    }

    if (sessionId === null) {
      if (changed) {
        this.touch();
      }
      return;
    }

    let session = this.sessions.get(sessionId);
    if (session === undefined) {
      const archived = this.archived.get(sessionId);
      if (archived !== undefined) {
        this.archived.delete(sessionId);
        session = archived;
        // The identity outlives the archived activity stats. Re-apply its
        // model selection state so a restored session never loses its main
        // model or per-model turn readings.
        const identity = this.identities.get(sessionId);
        if (
          identity !== undefined &&
          mergeSessionModelState(session.modelState, identity.modelState)
        ) {
          refreshModelDisplay(session);
        }
      } else {
        session = emptySession(event, ts);
        session.id = sessionId;
        session.label = sessionLabel(sessionId, undefined, event.harness);
        const identity = this.identities.get(sessionId);
        if (identity !== undefined) {
          this.applyIdentity(session, identity);
        }
      }
      this.sessions.set(sessionId, session);
      changed = true;
    }

    if (session.harness !== event.harness) {
      session.harness = event.harness;
      session.label = sessionLabel(session.id, session.cwd, session.harness);
      changed = true;
    }
    if (session.parentSession === null && event.parent_session !== null) {
      session.parentSession = this.canonicalSessionIdFor(event.parent_session);
      changed = true;
    }
    if (ts > session.lastActivity) {
      session.lastActivity = ts;
      changed = true;
    }

    if (!isGatewayEvent(event) && recordHookModel(session.modelState, event, ts)) {
      session.startedModel = session.modelState.hookModel;
      refreshModelDisplay(session);
      changed = true;
    }

    if ((event.kind === 'prompt' || event.kind === 'turn.end') && !session.hasPromptOrTurn) {
      session.hasPromptOrTurn = true;
      changed = true;
    }

    switch (event.kind) {
      case 'session.start': {
        const data = sessionEventData(event);
        session.hasStarted = true;
        session.startedAt = ts;
        session.endedAt = null;
        if (data.cwd !== undefined) {
          session.cwd = data.cwd;
          session.label = sessionLabel(session.id, session.cwd, session.harness);
        }
        changed = true;
        break;
      }

      case 'session.end': {
        session.endedAt = ts;
        changed = true;
        break;
      }

      case 'tool.start': {
        const target = stationForTool(toolNameFor(event));
        const data = toolEventData(event);
        const toolUseId = data.tool_use_id;
        const duplicate =
          toolUseId !== undefined && toolUseId !== '' && session.openTools.has(toolUseId);
        if (duplicate) {
          break;
        }

        session.pendingToolCount += 1;
        if (typeof target === 'string') {
          const entry = stationFor(session.local, target);
          entry.uses += 1;
          entry.pending += 1;
          entry.lastUse = Math.max(entry.lastUse, ts);
          if (toolUseId !== undefined && toolUseId !== '') {
            session.openTools.set(toolUseId, { station: 'local', kind: target });
          }
        } else {
          const entry = stationFor(session.mcp, target.mcp);
          entry.uses += 1;
          entry.pending += 1;
          entry.lastUse = Math.max(entry.lastUse, ts);
          if (toolUseId !== undefined && toolUseId !== '') {
            session.openTools.set(toolUseId, { station: 'mcp', server: target.mcp });
          }
          this.addDay(localDayKey(ts), null, 1);
        }
        changed = true;
        break;
      }

      case 'tool.end': {
        const target = stationForTool(toolNameFor(event));
        const data = toolEventData(event);
        const toolUseId = data.tool_use_id;
        const opened =
          toolUseId !== undefined && toolUseId !== ''
            ? session.openTools.get(toolUseId)
            : undefined;

        if (opened !== undefined && toolUseId !== undefined) {
          session.openTools.delete(toolUseId);
          if (opened.station === 'local') {
            const entry = session.local.get(opened.kind);
            if (entry !== undefined) {
              entry.pending = Math.max(0, entry.pending - 1);
              entry.lastUse = Math.max(entry.lastUse, ts);
            }
          } else {
            const entry = session.mcp.get(opened.server);
            if (entry !== undefined) {
              entry.pending = Math.max(0, entry.pending - 1);
              entry.lastUse = Math.max(entry.lastUse, ts);
            }
          }
          session.pendingToolCount = Math.max(0, session.pendingToolCount - 1);
        } else if (toolUseId === undefined || toolUseId === '') {
          session.pendingToolCount = Math.max(0, session.pendingToolCount - 1);
          if (typeof target === 'string') {
            const entry = session.local.get(target);
            if (entry !== undefined) {
              entry.pending = Math.max(0, entry.pending - 1);
              entry.lastUse = Math.max(entry.lastUse, ts);
            }
          } else {
            const entry = session.mcp.get(target.mcp);
            if (entry !== undefined) {
              entry.pending = Math.max(0, entry.pending - 1);
              entry.lastUse = Math.max(entry.lastUse, ts);
            }
          }
        }

        if (data.error !== undefined && data.error !== '') {
          const node: NodeRef =
            typeof target === 'string'
              ? { kind: 'station', session: session.id, station: target }
              : { kind: 'mcp', server: target.mcp };
          const key = nodeKey(node);
          const entry =
            typeof target === 'string'
              ? stationFor(session.local, target)
              : stationFor(session.mcp, target.mcp);
          entry.failureCount += 1;
          entry.lastFailureAt = Math.max(entry.lastFailureAt ?? 0, ts);
          entry.failures.push({
            id: event.id,
            ts,
            seq: this.sequence,
            session: session.id,
            nodeKey: key,
            node,
          });
        }
        changed = true;
        break;
      }

      case 'model.request':
      case 'model.response': {
        const fields = modelFields(event);
        const provider = fields.provider ?? 'other';
        const entry = stationFor(session.model, provider);
        entry.lastUse = Math.max(entry.lastUse, ts);

        if (event.kind === 'model.request') {
          entry.uses += 1;
          const queue = session.pendingModels.get(provider) ?? [];
          queue.push({ ts, promptId: promptId(event), provider });
          session.pendingModels.set(provider, queue);
          entry.pending = queue.length;
        } else {
          const queue = session.pendingModels.get(provider) ?? [];
          const id = promptId(event);
          const matching =
            id === undefined ? -1 : queue.findIndex((pending) => pending.promptId === id);
          if (queue.length > 0) {
            queue.splice(matching >= 0 ? matching : 0, 1);
          }
          if (queue.length === 0) {
            session.pendingModels.delete(provider);
          } else {
            session.pendingModels.set(provider, queue);
          }
          entry.pending = queue.length;
          if (fields.tokens_per_s !== undefined && ts >= entry.rateAt) {
            entry.rate = fields.tokens_per_s;
            entry.rateAt = ts;
          }
          if (fields.tokens_per_s !== undefined && ts >= session.tokensPerSecAt) {
            session.tokensPerSec = fields.tokens_per_s;
            session.tokensPerSecAt = ts;
          }
          session.lastModelFinishedAt = Math.max(session.lastModelFinishedAt ?? ts, ts);
        }

        if (recordTurnCall(session.modelState, event, ts)) {
          refreshModelDisplay(session);
        }
        changed = true;
        break;
      }

      case 'context': {
        if (recordContextEvent(session.modelState, event, ts)) {
          refreshModelDisplay(session);
          changed = true;
        }
        break;
      }

      case 'subagent.start': {
        const agentId = subagentEventData(event).agent_id;
        if (agentId !== undefined && agentId !== '') {
          if (!session.subagentIds.has(agentId)) {
            session.subagentIds.add(agentId);
            session.runningSubagents += 1;
          }
        } else {
          session.runningSubagents += 1;
        }
        if (session.parentSession === null) {
          const entry = stationFor(session.local, 'subagents');
          entry.lastUse = Math.max(entry.lastUse, ts);
        }
        changed = true;
        break;
      }

      case 'subagent.end': {
        if (isInternalSubagent(event)) {
          break;
        }
        const agentId = subagentEventData(event).agent_id;
        if (agentId !== undefined && agentId !== '') {
          if (session.subagentIds.delete(agentId)) {
            session.runningSubagents = Math.max(0, session.runningSubagents - 1);
          }
        } else {
          session.runningSubagents = Math.max(0, session.runningSubagents - 1);
        }
        if (session.parentSession === null) {
          const entry = stationFor(session.local, 'subagents');
          entry.lastUse = Math.max(entry.lastUse, ts);
        }
        changed = true;
        break;
      }

      default:
        break;
    }

    this.remember(session);
    if (this.ensureConversationHost(session, event, ts)) {
      changed = true;
    }

    if (changed) {
      this.touch();
    }
  }

  private observeHookSession(event: CrucibleEvent, ts: number): boolean {
    if (event.session === null) {
      return false;
    }
    const claudeId = primaryClaudeSessionId(event);
    if (claudeId === undefined) {
      return false;
    }
    if (!this.rawClaudeIds.has(event.session)) {
      this.rawClaudeIds.set(event.session, claudeId);
    }
    const previous = this.firstHookEventAt.get(event.session);
    const firstTs = previous === undefined ? ts : Math.min(previous, ts);
    this.firstHookEventAt.set(event.session, firstTs);
    this.hooks.addHookEvent(claudeId, event.session, event.kind, ts, firstTs);
    return this.claimProvisionalGateway(claudeId, event.session);
  }

  /**
   * Gateway events that arrived before any hook session was known sat in their
   * fallback `cc_` session. When a hook session appears whose window covers all
   * of those events, move the provisional aggregates onto it.
   */
  private claimProvisionalGateway(claudeId: string, hookSessionId: string): boolean {
    const key = normalizeClaudeSessionId(claudeId);
    const window = this.hooks.windowFor(key, hookSessionId);
    let changed = false;
    for (const [sessionId, provisional] of [...this.provisionalGateway]) {
      if (provisional.claudeId !== key) {
        continue;
      }
      if (sessionId === hookSessionId) {
        this.provisionalGateway.delete(sessionId);
        continue;
      }
      if (window === undefined) {
        continue;
      }
      const first = window.start;
      const last = window.end;
      if (first <= provisional.minTs && (last === null || provisional.maxTs <= last)) {
        this.mergeSessions(sessionId, hookSessionId);
        this.provisionalGateway.delete(sessionId);
        changed = true;
      }
    }
    return changed;
  }

  private resolveGatewaySession(event: CrucibleEvent, ts: number): string {
    const raw = event.session ?? '';
    for (const candidate of claudeSessionIdCandidates(event)) {
      const resolved = this.hooks.resolveAt(candidate, ts);
      if (resolved !== undefined) {
        if (resolved === raw) {
          this.provisionalGateway.delete(raw);
        }
        return resolved;
      }
    }
    const claudeId = primaryClaudeSessionId(event);
    if (claudeId !== undefined) {
      if (!this.rawClaudeIds.has(raw)) {
        this.rawClaudeIds.set(raw, claudeId);
      }
      const provisional = this.provisionalGateway.get(raw);
      if (provisional === undefined) {
        this.provisionalGateway.set(raw, {
          claudeId: normalizeClaudeSessionId(claudeId),
          minTs: ts,
          maxTs: ts,
        });
      } else {
        provisional.minTs = Math.min(provisional.minTs, ts);
        provisional.maxTs = Math.max(provisional.maxTs, ts);
      }
    }
    return raw;
  }

  private resolveGapSession(event: CrucibleEvent, ts: number): string | null {
    for (const candidate of claudeSessionIdCandidates(event)) {
      const resolved = this.hooks.resolveAt(candidate, ts);
      if (resolved !== undefined) {
        return resolved;
      }
    }
    return null;
  }

  private canonicalSessionIdFor(raw: string): string {
    if (this.hooks.hasSession(raw)) {
      return raw;
    }
    const claudeId =
      this.rawClaudeIds.get(raw) ??
      (raw.startsWith('cc_') ? normalizeClaudeSessionId(raw) : undefined);
    if (claudeId === undefined) {
      return raw;
    }
    return this.hooks.latestSession(claudeId) ?? raw;
  }

  private adoptSession(session: MutableSession, targetId: string): void {
    session.id = targetId;
    session.label = sessionLabel(targetId, session.cwd, session.harness);
    rewriteStationFailures(session.local, targetId);
    rewriteStationFailures(session.mcp, targetId);
    rewriteStationFailures(session.model, targetId);
  }

  private combineSessions(target: MutableSession, source: MutableSession): void {
    target.cwd ??= source.cwd;
    if (target.harness === '') {
      target.harness = source.harness;
    }
    if (target.machine === '') {
      target.machine = source.machine;
    }
    target.parentSession ??= source.parentSession;
    target.hasStarted = target.hasStarted || source.hasStarted;
    target.hasPromptOrTurn = target.hasPromptOrTurn || source.hasPromptOrTurn;
    if (
      source.startedAt !== null &&
      (target.startedAt === null || source.startedAt < target.startedAt)
    ) {
      target.startedAt = source.startedAt;
    }
    if (source.endedAt !== null && (target.endedAt === null || source.endedAt > target.endedAt)) {
      target.endedAt = source.endedAt;
    }
    target.lastActivity = Math.max(target.lastActivity, source.lastActivity);
    target.startedModel ??= source.startedModel;
    mergeSessionModelState(target.modelState, source.modelState);
    if (target.modelState.hookModel !== null) {
      target.startedModel = target.modelState.hookModel;
    }
    refreshModelDisplay(target);
    target.pendingToolCount += source.pendingToolCount;
    target.runningSubagents += source.runningSubagents;
    for (const id of source.subagentIds) {
      target.subagentIds.add(id);
    }
    for (const [id, open] of source.openTools) {
      if (!target.openTools.has(id)) {
        target.openTools.set(id, open);
      }
    }

    mergeStationMap(target.local, source.local, target.id);
    mergeStationMap(target.mcp, source.mcp, target.id);
    mergeStationMap(target.model, source.model, target.id);

    for (const [provider, queue] of source.pendingModels) {
      const existing = target.pendingModels.get(provider);
      if (existing === undefined) {
        target.pendingModels.set(provider, [...queue]);
      } else {
        existing.push(...queue);
      }
    }

    if (source.tokensPerSecAt > target.tokensPerSecAt) {
      target.tokensPerSec = source.tokensPerSec;
      target.tokensPerSecAt = source.tokensPerSecAt;
    }
    if (source.lastModelFinishedAt !== null) {
      target.lastModelFinishedAt = Math.max(
        target.lastModelFinishedAt ?? source.lastModelFinishedAt,
        source.lastModelFinishedAt,
      );
    }
    target.label = sessionLabel(target.id, target.cwd, target.harness);
  }

  private mergeSessions(sourceId: string, targetId: string): void {
    if (sourceId === targetId) {
      return;
    }
    const source = this.sessions.get(sourceId) ?? this.archived.get(sourceId);
    const target = this.sessions.get(targetId) ?? this.archived.get(targetId);
    const targetIdentity = this.identities.get(targetId);
    if (source !== undefined) {
      this.sessions.delete(sourceId);
      this.archived.delete(sourceId);
      if (target === undefined) {
        // The target's activity stats are gone, but its identity (and with it
        // the main model and turn readings) may still be retained. Carry that
        // model selection state onto the adopted session.
        if (targetIdentity !== undefined) {
          mergeSessionModelState(source.modelState, targetIdentity.modelState);
        }
        this.adoptSession(source, targetId);
        refreshModelDisplay(source);
        this.sessions.set(targetId, source);
      } else if (target !== source) {
        if (targetIdentity !== undefined) {
          mergeSessionModelState(target.modelState, targetIdentity.modelState);
        }
        this.combineSessions(target, source);
      }
      this.identities.delete(sourceId);
      this.identities.delete(targetId);
    }
    for (let index = 0; index < this.waves.length; index += 1) {
      const wave = this.waves[index];
      if (wave?.session === sourceId) {
        this.waves[index] = { ...wave, session: targetId };
      }
    }
  }

  private conversationChildMap(): Map<string, MutableSession[]> {
    const childrenByHost = new Map<string, MutableSession[]>();
    for (const session of this.sessions.values()) {
      if (
        !isConversationChild({
          parentSession: session.parentSession,
          hasStarted: session.hasStarted,
          hasPromptOrTurn: session.hasPromptOrTurn,
        }) ||
        session.parentSession === null ||
        session.parentSession === session.id ||
        !this.sessions.has(session.parentSession)
      ) {
        continue;
      }
      const list = childrenByHost.get(session.parentSession);
      if (list === undefined) {
        childrenByHost.set(session.parentSession, [session]);
      } else {
        list.push(session);
      }
    }
    return childrenByHost;
  }

  snapshot(now: number): AggregateSnapshot {
    if (this.evict(now)) {
      this.touch();
    }
    if (this.cached !== null && this.cachedVersion === this.version) {
      return this.cached;
    }

    const childMap = this.conversationChildMap();
    const foldedChildren = new Map<string, string>();
    for (const [hostId, children] of childMap) {
      for (const child of children) {
        foldedChildren.set(child.id, hostId);
      }
    }

    const sessions = new Map<string, SessionAggregate>();
    for (const [id, session] of this.sessions) {
      if (foldedChildren.has(id)) {
        continue;
      }
      const children = childMap.get(id);
      if (children !== undefined && children.length > 0) {
        sessions.set(id, foldHostedSession(session, children));
        continue;
      }
      const hostId =
        session.parentSession === null ? undefined : foldedChildren.get(session.parentSession);
      if (hostId !== undefined) {
        sessions.set(id, { ...session, parentSession: hostId });
      } else {
        sessions.set(id, session);
      }
    }
    const snapshot: AggregateSnapshot = {
      sessions,
      waves: this.catchingUp ? [] : this.waves.slice(),
      hub: { ...this.hub },
      days: new Map(this.days),
      catchingUp: this.catchingUp,
    };
    this.cached = snapshot;
    this.cachedVersion = this.version;
    return snapshot;
  }

  private addDay(
    day: string,
    tokens: TokenBreakdown | null,
    mcpCalls: number,
    unrecorded = 0,
  ): void {
    const current = this.days.get(day) ?? {
      tokens: 0,
      input: 0,
      output: 0,
      cacheWrite: 0,
      cacheRead: 0,
      mcpCalls: 0,
    };
    const input = tokens?.input ?? 0;
    const output = tokens?.output ?? 0;
    const cacheWrite = tokens?.cacheWrite ?? 0;
    const cacheRead = tokens?.cacheRead ?? 0;
    const nextUnrecorded = (current.unrecorded ?? 0) + unrecorded;
    this.days.set(day, {
      tokens: current.tokens + input + output + cacheWrite + cacheRead,
      input: current.input + input,
      output: current.output + output,
      cacheWrite: current.cacheWrite + cacheWrite,
      cacheRead: current.cacheRead + cacheRead,
      mcpCalls: current.mcpCalls + mcpCalls,
      ...(nextUnrecorded > 0 ? { unrecorded: nextUnrecorded } : {}),
    });
    while (this.days.size > MAX_DAYS) {
      const oldest = this.days.keys().next().value;
      if (oldest === undefined) {
        break;
      }
      this.days.delete(oldest);
    }
  }

  private evict(now: number): boolean {
    let changed = false;
    const evictionNow = this.catchingUp && this.latestEventTs > 0 ? this.latestEventTs : now;

    const childMap = this.conversationChildMap();
    const foldedChildren = new Set<string>();
    for (const children of childMap.values()) {
      for (const child of children) {
        foldedChildren.add(child.id);
      }
    }

    const evictedIds = new Set<string>();
    for (const [id, session] of this.sessions) {
      if (foldedChildren.has(id)) {
        continue;
      }
      const children = childMap.get(id) ?? [];
      let current = session;
      let lastActivity = session.lastActivity;
      for (const child of children) {
        if (child.lastActivity > lastActivity) {
          lastActivity = child.lastActivity;
          current = child;
        }
      }
      const endedAge = current.endedAt === null ? null : evictionNow - current.endedAt;
      const idleAge = evictionNow - lastActivity;
      if (
        (endedAge !== null && endedAge >= SESSION_END_FADE_MS) ||
        (current.endedAt === null && idleAge >= SESSION_IDLE_REMOVE_MS)
      ) {
        evictedIds.add(id);
        for (const child of children) {
          evictedIds.add(child.id);
        }
      }
    }

    for (const id of evictedIds) {
      const session = this.sessions.get(id);
      if (session !== undefined) {
        this.sessions.delete(id);
        this.retain(id, session);
        changed = true;
      }
    }

    for (const session of this.sessions.values()) {
      for (const map of [session.local, session.mcp, session.model]) {
        for (const entry of map.values()) {
          if (entry.failures.length === 0) {
            continue;
          }
          const kept = entry.failures.filter(
            (failure) => evictionNow - failure.ts < ERROR_BADGE_FADE_MS || failure.ts > evictionNow,
          );
          if (kept.length !== entry.failures.length) {
            entry.failures = kept;
            changed = true;
          }
        }
      }
    }

    let writeIndex = 0;
    for (const wave of this.waves) {
      if (evictionNow - wave.at > WAVE_DURATION_MS) {
        changed = true;
        continue;
      }
      this.waves[writeIndex] = wave;
      writeIndex += 1;
    }
    if (writeIndex !== this.waves.length) {
      this.waves.length = writeIndex;
    }

    return changed;
  }

  private applyIdentity(session: MutableSession, identity: SessionIdentity): void {
    session.cwd = identity.cwd;
    session.label = identity.label;
    session.harness = identity.harness;
    session.machine = identity.machine;
    session.parentSession = identity.parentSession;
    session.hasStarted = identity.hasStarted;
    session.hasPromptOrTurn = identity.hasPromptOrTurn;
    session.startedAt = identity.startedAt;
    session.startedModel = identity.startedModel;
    session.contextTokens = identity.contextTokens;
    session.contextWindow = identity.contextWindow;
    session.contextAt = identity.contextAt;
    session.modelLabel = identity.modelLabel;
    session.modelLabelAt = identity.modelLabelAt;
    session.modelState = cloneSessionModelState(identity.modelState);
    refreshModelDisplay(session);
    session.tokensPerSec = identity.tokensPerSec;
    session.tokensPerSecAt = identity.tokensPerSecAt;
    session.lastModelFinishedAt = identity.lastModelFinishedAt;
  }

  private ensureConversationHost(child: MutableSession, event: CrucibleEvent, ts: number): boolean {
    if (
      !isConversationChild({
        parentSession: child.parentSession,
        hasStarted: child.hasStarted,
        hasPromptOrTurn: child.hasPromptOrTurn,
      }) ||
      child.parentSession === null ||
      child.parentSession === child.id
    ) {
      return false;
    }
    const hostId = child.parentSession;
    if (this.sessions.has(hostId)) {
      return false;
    }
    const archived = this.archived.get(hostId);
    if (archived !== undefined) {
      this.archived.delete(hostId);
      this.sessions.set(hostId, archived);
      const identity = this.identities.get(hostId);
      if (
        identity !== undefined &&
        mergeSessionModelState(archived.modelState, identity.modelState)
      ) {
        refreshModelDisplay(archived);
      }
      return true;
    }
    const host = emptySession(event, ts);
    host.id = hostId;
    host.parentSession = null;
    // The host's own events predate the conversation that brought it back.
    host.lastActivity = 0;
    host.label = sessionLabel(hostId, undefined, event.harness);
    const identity = this.identities.get(hostId);
    if (identity !== undefined) {
      this.applyIdentity(host, identity);
    }
    this.sessions.set(hostId, host);
    return true;
  }

  setCatchingUp(catching: boolean): void {
    if (this.catchingUp === catching) {
      return;
    }
    this.catchingUp = catching;
    this.touch();
  }

  private remember(session: MutableSession): void {
    const id = session.id;
    let identity = this.identities.get(id);
    if (identity === undefined) {
      identity = {
        id,
        cwd: session.cwd,
        label: session.label,
        harness: session.harness,
        machine: session.machine,
        parentSession: session.parentSession,
        hasStarted: session.hasStarted,
        hasPromptOrTurn: session.hasPromptOrTurn,
        startedAt: session.startedAt,
        startedModel: session.startedModel,
        contextTokens: session.contextTokens,
        contextWindow: session.contextWindow,
        contextAt: session.contextAt,
        modelLabel: session.modelLabel,
        modelLabelAt: session.modelLabelAt,
        modelState: cloneSessionModelState(session.modelState),
        tokensPerSec: session.tokensPerSec,
        tokensPerSecAt: session.tokensPerSecAt,
        lastModelFinishedAt: session.lastModelFinishedAt,
      };
    } else {
      identity.cwd = session.cwd;
      identity.label = session.label;
      identity.harness = session.harness;
      identity.machine = session.machine;
      identity.parentSession = session.parentSession;
      identity.hasStarted = session.hasStarted;
      identity.hasPromptOrTurn = session.hasPromptOrTurn;
      identity.startedAt = session.startedAt;
      identity.startedModel = session.startedModel;
      identity.contextTokens = session.contextTokens;
      identity.contextWindow = session.contextWindow;
      identity.contextAt = session.contextAt;
      identity.modelLabel = session.modelLabel;
      identity.modelLabelAt = session.modelLabelAt;
      identity.modelState = cloneSessionModelState(session.modelState);
      identity.tokensPerSec = session.tokensPerSec;
      identity.tokensPerSecAt = session.tokensPerSecAt;
      identity.lastModelFinishedAt = session.lastModelFinishedAt;
    }
    this.identities.delete(id);
    this.identities.set(id, identity);
    while (this.identities.size > MAX_IDENTITIES) {
      const oldest = this.identities.keys().next().value;
      if (oldest === undefined) {
        break;
      }
      this.identities.delete(oldest);
    }
  }

  private retain(id: string, session: MutableSession): void {
    this.archived.delete(id);
    this.archived.set(id, session);
    while (this.archived.size > MAX_ARCHIVED_SESSIONS) {
      const oldest = this.archived.keys().next().value;
      if (oldest === undefined) {
        break;
      }
      this.archived.delete(oldest);
    }
  }

  private touch(): void {
    this.version += 1;
    this.cached = null;
  }
}

export function deriveHeaderStats(snapshot: AggregateSnapshot, now: number): HeaderStats {
  let activeAgents = 0;
  let liveTps = 0;

  for (const session of snapshot.sessions.values()) {
    const activeWindowStart = now - AGENTS_ACTIVE_WINDOW_MS;
    if (session.endedAt === null && session.lastActivity >= activeWindowStart) {
      activeAgents += 1;
    }

    if (session.endedAt !== null) {
      continue;
    }
    const inFlight = pendingModelCount(session) > 0;
    const finishedRecently =
      session.lastModelFinishedAt !== null &&
      now - session.lastModelFinishedAt <= LIVE_TPS_WINDOW_MS;
    if (inFlight || finishedRecently) {
      liveTps += session.tokensPerSec ?? 0;
    }
  }

  const day = snapshot.days.get(localDayKey(now));
  const input = day?.input ?? 0;
  const output = day?.output ?? 0;
  const cacheWrite = day?.cacheWrite ?? 0;
  const cacheRead = day?.cacheRead ?? 0;

  return {
    activeAgents,
    liveTps: Math.round(liveTps),
    tokensToday: day?.tokens ?? 0,
    workTokensToday: input + output,
    cachedTokensToday: cacheWrite + cacheRead,
    tokenBreakdownToday: { input, output, cacheWrite, cacheRead },
    mcpCallsToday: day?.mcpCalls ?? 0,
  };
}
