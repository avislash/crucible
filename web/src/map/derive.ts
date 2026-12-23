import type { CrucibleEvent } from '../api/event';
import { isFailureSeen, type ClearedFailures, type ClearedPoint } from '../state/clearedFailures';
import {
  SessionAggregateStore,
  type AggregateFailure,
  type AggregateSnapshot,
  type AggregateStation,
  type SessionAggregate,
} from '../state/sessionAggregates';
import { nodeKey, stationName, type NodeRef, type StationKind } from '../state/nodes';
import { harnessDisplayName } from '../state/sessionLabel';
import { STATION_ORDER } from './layout';
import { assignSlots, type SlotAssignment } from './slots';
import {
  BUSY_WINDOW_MS,
  ERROR_BADGE_FADE_MS,
  ERROR_BADGE_FULL_MS,
  FAILURE_HIGHLIGHT_MS,
  FAILURE_WINDOW_MS,
  IDLE_DIM_OPACITY,
  LIVE_WINDOW_MS,
  MAX_CHILDREN,
  MAX_HUB_STATIONS,
  MAX_ROOT_AGENTS,
  NODE_IDLE_DIM_MS,
  NODE_IDLE_REMOVE_MS,
  SESSION_END_FADE_MS,
  SESSION_IDLE_FADE_START_MS,
  SPINNER_DELAY_MS,
  WAVE_DURATION_MS,
} from './windows';

export {
  BUSY_WINDOW_MS,
  ERROR_BADGE_FADE_MS,
  ERROR_BADGE_FULL_MS,
  FAILURE_HIGHLIGHT_MS,
  FAILURE_WINDOW_MS,
  IDLE_DIM_OPACITY,
  LIVE_WINDOW_MS,
  MAX_CHILDREN,
  MAX_HUB_STATIONS,
  MAX_ROOT_AGENTS,
  NODE_IDLE_DIM_MS,
  NODE_IDLE_REMOVE_MS,
  SESSION_END_FADE_MS,
  SESSION_IDLE_FADE_START_MS,
  SPINNER_DELAY_MS,
  WAVE_DURATION_MS,
};

export interface MapChild {
  readonly id: string;
  readonly label: string;
  readonly contextPercent: number | null;
  readonly lastActivity: number;
  readonly live: boolean;
  readonly opacity: number;
}

export interface MapAgent {
  readonly id: string;
  readonly label: string;
  readonly harness: string;
  readonly displayName: string;
  readonly coreName: string;
  readonly model: string | null;
  readonly contextPercent: number | null;
  readonly lastActivity: number;
  readonly stationKinds: readonly StationKind[];
  readonly children: readonly MapChild[];
  readonly runningSubagents: number;
  readonly opacity: number;
}

export type MapStationKind = 'local' | 'model' | 'mcp';

export interface MapStation {
  readonly key: string;
  readonly node: NodeRef;
  readonly kind: MapStationKind;
  readonly stationKind?: StationKind;
  readonly provider?: string;
  readonly server?: string;
  readonly name: string;
  readonly uses: number;
  readonly failures: number;
  readonly busy: boolean;
  readonly live: boolean;
  readonly lastActivity: number | null;
  readonly lastFailureAt: number | null;
  readonly rate: number | null;
  readonly running: number;
  readonly subLabel: string;
  readonly errorBadge: number;
  readonly errorBadgeOpacity: number;
  readonly lastFailureId: string | null;
  readonly opacity: number;
}

export interface MapSpoke {
  readonly key: string;
  readonly agentId: string;
  readonly stationKey: string;
  readonly uses: number;
  readonly live: boolean;
  readonly failedRecently: boolean;
  readonly rate: number | null;
  readonly index: number;
  readonly opacity: number;
}

export interface MapChildSpoke {
  readonly key: string;
  readonly childId: string;
  readonly parentId: string;
  readonly live: boolean;
  readonly opacity: number;
}

export interface MapWave {
  readonly key: string;
  readonly agentId: string;
  readonly at: number;
}

export interface MapLongGeneration {
  readonly key: string;
  readonly agentId: string;
  readonly stationKey: string;
  readonly provider: string;
  readonly since: number;
}

export interface MapHubIdentity {
  readonly name: string | null;
  readonly location: string | null;
}

export interface MapRootSession {
  readonly id: string;
  readonly label: string;
  readonly machine: string;
  readonly lastActivity: number;
}

export interface MapModel {
  readonly agents: readonly MapAgent[];
  readonly hiddenAgents: number;
  readonly hiddenSessions: readonly MapRootSession[];
  readonly pinnedSessions: readonly MapRootSession[];
  readonly slots: SlotAssignment;
  readonly stations: readonly MapStation[];
  readonly spokes: readonly MapSpoke[];
  readonly childSpokes: readonly MapChildSpoke[];
  readonly waves: readonly MapWave[];
  readonly longGenerations: readonly MapLongGeneration[];
  readonly hub: MapHubIdentity;
  readonly models: readonly string[];
  readonly mcpServers: readonly string[];
}

export interface DeriveMapOptions {
  readonly clearedFailures?: ClearedFailures;
  readonly dismissedFailures?: ReadonlySet<string>;
  readonly pinnedAgents?: readonly string[];
  readonly slots?: SlotAssignment;
}

const NO_DISMISSED: ReadonlySet<string> = new Set<string>();

interface StationBadge {
  readonly count: number;
  readonly opacity: number;
  readonly latestFailureId: string | null;
}

interface GlobalModelStats {
  uses: number;
  pending: number;
  lastUse: number;
  rate: number | null;
  rateAt: number;
}

interface GlobalMcpStats {
  uses: number;
  pending: number;
  lastUse: number;
  failureCount: number;
  failures: AggregateFailure[];
  lastFailureAt: number | null;
}

interface RootEntry {
  readonly session: SessionAggregate;
  readonly opacity: number;
}

interface ChildEntry {
  readonly session: SessionAggregate;
  readonly opacity: number;
}

function percentOf(tokens: number, window: number): number {
  return Math.min(100, Math.max(0, Math.round((tokens / window) * 100)));
}

function plural(count: number, singular: string, pluralForm: string): string {
  return count === 1 ? singular : pluralForm;
}

export { harnessDisplayName };

export function coreDisplayName(harness: string): string {
  return harnessDisplayName(harness).toUpperCase();
}

export function modelDisplayName(model: string | null): string {
  if (model === null || model === '') {
    return '—';
  }
  return model.startsWith('claude-') ? model.slice('claude-'.length) : model;
}

export function providerTitle(provider: string): string {
  if (provider === 'anthropic') {
    return 'Anthropic';
  }
  if (provider === 'deepseek') {
    return 'DeepSeek';
  }
  return provider;
}

function providerRank(provider: string): number {
  if (provider === 'anthropic') {
    return 0;
  }
  if (provider === 'deepseek') {
    return 1;
  }
  return 2;
}

function compareProviders(left: string, right: string): number {
  const rank = providerRank(left) - providerRank(right);
  return rank !== 0 ? rank : left.localeCompare(right);
}

function isLive(lastUse: number, now: number): boolean {
  return lastUse > 0 && now - lastUse < LIVE_WINDOW_MS;
}

function isBusy(lastUse: number, now: number): boolean {
  return lastUse > 0 && now - lastUse < BUSY_WINDOW_MS;
}

function subLabelFor(kind: StationKind, uses: number, running: number): string {
  switch (kind) {
    case 'shell':
      return `${uses} ${plural(uses, 'cmd', 'cmds')}`;
    case 'files':
      return `${uses} ${plural(uses, 'op', 'ops')}`;
    case 'subagents':
      return `${running} running`;
    case 'web':
    case 'tools':
      return `${uses} ${plural(uses, 'call', 'calls')}`;
  }
}

function sessionOpacity(session: SessionAggregate, now: number): number {
  if (session.endedAt !== null) {
    const opacity = 1 - (now - session.endedAt) / SESSION_END_FADE_MS;
    return Math.max(0, Math.min(1, opacity));
  }
  const idle = now - session.lastActivity;
  if (idle > SESSION_IDLE_FADE_START_MS) {
    const opacity = 1 - (idle - SESSION_IDLE_FADE_START_MS) / SESSION_END_FADE_MS;
    return Math.max(0, Math.min(1, opacity));
  }
  return 1;
}

function isCleared(
  failure: AggregateFailure,
  clearedUpTo: ClearedPoint | undefined,
  dismissed: ReadonlySet<string>,
): boolean {
  return isFailureSeen(failure.ts, failure.id, clearedUpTo, dismissed);
}

function badgeFor(
  failures: readonly AggregateFailure[],
  now: number,
  clearedUpTo: ClearedPoint | undefined,
  dismissed: ReadonlySet<string>,
): StationBadge {
  let count = 0;
  let newest: AggregateFailure | null = null;
  for (const failure of failures) {
    if (isCleared(failure, clearedUpTo, dismissed)) {
      continue;
    }
    const age = now - failure.ts;
    if (age >= ERROR_BADGE_FADE_MS) {
      continue;
    }
    count += 1;
    if (newest === null || failure.ts > newest.ts) {
      newest = failure;
    }
  }

  if (count === 0 || newest === null) {
    return { count: 0, opacity: 0, latestFailureId: null };
  }

  const age = Math.max(0, now - newest.ts);
  if (age <= ERROR_BADGE_FULL_MS) {
    return { count, opacity: 1, latestFailureId: newest.id };
  }
  const opacity = Math.max(
    0,
    Math.min(1, (ERROR_BADGE_FADE_MS - age) / (ERROR_BADGE_FADE_MS - ERROR_BADGE_FULL_MS)),
  );
  return { count, opacity, latestFailureId: newest.id };
}

function failedRecently(
  failures: readonly AggregateFailure[],
  now: number,
  clearedUpTo: ClearedPoint | undefined,
  dismissed: ReadonlySet<string>,
): boolean {
  for (const failure of failures) {
    if (isCleared(failure, clearedUpTo, dismissed)) {
      continue;
    }
    if (now - failure.ts <= FAILURE_HIGHLIGHT_MS) {
      return true;
    }
  }
  return false;
}

function idleOpacity(lastUse: number, active: boolean, now: number): number | null {
  if (active) {
    return 1;
  }
  if (lastUse <= 0) {
    return 1;
  }
  const age = now - lastUse;
  if (age >= NODE_IDLE_REMOVE_MS) {
    return null;
  }
  if (age >= NODE_IDLE_DIM_MS) {
    return IDLE_DIM_OPACITY;
  }
  return 1;
}

interface LocalStationView {
  readonly kind: StationKind;
  readonly entry: AggregateStation;
  readonly opacity: number;
}

function localStationViews(
  session: SessionAggregate,
  now: number,
  rootOpacity: number,
): readonly LocalStationView[] {
  const views: LocalStationView[] = [];
  for (const kind of STATION_ORDER) {
    const entry = session.local.get(kind);
    if (entry === undefined) {
      continue;
    }
    const running = kind === 'subagents' ? session.runningSubagents : 0;
    if (!(entry.uses > 0 || running > 0)) {
      continue;
    }
    const active = entry.pending > 0 || running > 0;
    const opacity = idleOpacity(entry.lastUse, active, now);
    if (opacity === null) {
      continue;
    }
    views.push({ kind, entry, opacity: opacity * rootOpacity });
  }
  return views;
}

function modelSpokeOpacity(
  session: SessionAggregate,
  provider: string,
  now: number,
): number | null {
  const entry = session.model.get(provider);
  if (entry === undefined) {
    return null;
  }
  return idleOpacity(entry.lastUse, entry.pending > 0, now);
}

function mcpSpokeOpacity(session: SessionAggregate, server: string, now: number): number | null {
  const entry = session.mcp.get(server);
  if (entry === undefined) {
    return null;
  }
  return idleOpacity(entry.lastUse, entry.pending > 0, now);
}

function aggregateGlobalStats(
  snapshot: AggregateSnapshot,
  now: number,
): {
  readonly models: Map<string, GlobalModelStats>;
  readonly mcp: Map<string, GlobalMcpStats>;
} {
  const models = new Map<string, GlobalModelStats>();
  const mcp = new Map<string, GlobalMcpStats>();

  for (const session of snapshot.sessions.values()) {
    for (const [provider, entry] of session.model) {
      if (entry.uses <= 0 && entry.lastUse <= 0) {
        continue;
      }
      let global = models.get(provider);
      if (global === undefined) {
        global = { uses: 0, pending: 0, lastUse: 0, rate: null, rateAt: 0 };
        models.set(provider, global);
      }
      global.uses += entry.uses;
      global.pending += entry.pending;
      global.lastUse = Math.max(global.lastUse, entry.lastUse);
      if (entry.rate !== null && entry.rateAt >= global.rateAt) {
        global.rate = entry.rate;
        global.rateAt = entry.rateAt;
      }
    }

    for (const [server, entry] of session.mcp) {
      if (entry.uses <= 0 && entry.failureCount <= 0) {
        continue;
      }
      let global = mcp.get(server);
      if (global === undefined) {
        global = {
          uses: 0,
          pending: 0,
          lastUse: 0,
          failureCount: 0,
          failures: [],
          lastFailureAt: null,
        };
        mcp.set(server, global);
      }
      global.uses += entry.uses;
      global.pending += entry.pending;
      global.lastUse = Math.max(global.lastUse, entry.lastUse);
      global.failureCount += entry.failureCount;
      for (const failure of entry.failures) {
        if (now - failure.ts < ERROR_BADGE_FADE_MS || failure.ts > now) {
          global.failures.push(failure);
        }
      }
      if (entry.lastFailureAt !== null) {
        global.lastFailureAt = Math.max(global.lastFailureAt ?? 0, entry.lastFailureAt);
      }
    }
  }

  return { models, mcp };
}

function sessionInfo(session: SessionAggregate): MapRootSession {
  return {
    id: session.id,
    label: session.label,
    machine: session.machine,
    lastActivity: session.lastActivity,
  };
}

function pendingModelCount(session: SessionAggregate): number {
  let count = 0;
  for (const queue of session.pendingModels.values()) {
    count += queue.length;
  }
  return count;
}

export function deriveMap(
  events: readonly CrucibleEvent[],
  now: number,
  options: DeriveMapOptions = {},
): MapModel {
  const store = new SessionAggregateStore();
  for (const event of events) {
    store.add(event);
  }
  return deriveMapFromAggregates(store.snapshot(now), now, options);
}

export function deriveMapFromAggregates(
  snapshot: AggregateSnapshot,
  now: number,
  options: DeriveMapOptions = {},
): MapModel {
  const clearedFailures = options.clearedFailures ?? {};
  const dismissedFailures = options.dismissedFailures ?? NO_DISMISSED;
  const catchingUp = snapshot.catchingUp;
  const pinSet = new Set(options.pinnedAgents ?? []);

  const allRoots: RootEntry[] = [];
  for (const session of snapshot.sessions.values()) {
    if (session.parentSession !== null || !session.hasStarted) {
      continue;
    }
    const opacity = sessionOpacity(session, now);
    if (opacity <= 0) {
      continue;
    }
    allRoots.push({ session, opacity });
  }
  allRoots.sort((left, right) => {
    const byTime = right.session.lastActivity - left.session.lastActivity;
    return byTime !== 0 ? byTime : left.session.id.localeCompare(right.session.id);
  });

  const pinnedRoots = allRoots
    .filter((entry) => pinSet.has(entry.session.id))
    .slice(0, MAX_ROOT_AGENTS);
  const pinnedIds = new Set(pinnedRoots.map((entry) => entry.session.id));
  const unpinnedRoots = allRoots.filter((entry) => !pinnedIds.has(entry.session.id));
  const visibleRoots = [
    ...pinnedRoots,
    ...unpinnedRoots.slice(0, Math.max(0, MAX_ROOT_AGENTS - pinnedRoots.length)),
  ];
  const slots = assignSlots(
    visibleRoots.map((entry) => ({
      id: entry.session.id,
      startedAt: entry.session.startedAt,
    })),
    options.slots,
  );
  visibleRoots.sort((left, right) => {
    const leftSlot = slots[left.session.id] ?? MAX_ROOT_AGENTS;
    const rightSlot = slots[right.session.id] ?? MAX_ROOT_AGENTS;
    if (leftSlot !== rightSlot) {
      return leftSlot - rightSlot;
    }
    return left.session.id.localeCompare(right.session.id);
  });
  const visibleRootIds = new Set(visibleRoots.map((entry) => entry.session.id));
  const hiddenRoots = allRoots.filter((entry) => !visibleRootIds.has(entry.session.id));

  const childrenByRoot = new Map<string, readonly ChildEntry[]>();
  const visibleSessionIds = new Set<string>();
  for (const root of visibleRoots) {
    visibleSessionIds.add(root.session.id);
    const children: ChildEntry[] = [];
    for (const session of snapshot.sessions.values()) {
      if (session.parentSession !== root.session.id) {
        continue;
      }
      const opacity = sessionOpacity(session, now);
      if (opacity <= 0) {
        continue;
      }
      children.push({ session, opacity });
    }
    children.sort((left, right) => {
      const leftAt = left.session.startedAt ?? left.session.lastActivity;
      const rightAt = right.session.startedAt ?? right.session.lastActivity;
      const byTime = leftAt - rightAt;
      return byTime !== 0 ? byTime : left.session.id.localeCompare(right.session.id);
    });
    const capped = children.slice(0, MAX_CHILDREN);
    childrenByRoot.set(root.session.id, capped);
    for (const child of capped) {
      visibleSessionIds.add(child.session.id);
    }
  }

  const hubGlobal = aggregateGlobalStats(snapshot, now);

  const visibleProviders: string[] = [];
  for (const [provider, entry] of hubGlobal.models) {
    if (entry.uses <= 0 && entry.lastUse <= 0) {
      continue;
    }
    if (idleOpacity(entry.lastUse, entry.pending > 0, now) !== null) {
      visibleProviders.push(provider);
    }
  }
  visibleProviders.sort(compareProviders);
  const cappedModels = visibleProviders.slice(0, MAX_HUB_STATIONS);

  const visibleServers: string[] = [];
  for (const [server, entry] of hubGlobal.mcp) {
    if (idleOpacity(entry.lastUse, entry.pending > 0, now) !== null) {
      visibleServers.push(server);
    }
  }
  visibleServers.sort((left, right) => left.localeCompare(right));
  const cappedMcp = visibleServers.slice(0, Math.max(0, MAX_HUB_STATIONS - cappedModels.length));

  const stations: MapStation[] = [];
  const agents: MapAgent[] = [];

  for (const root of visibleRoots) {
    const session = root.session;
    const localViews = localStationViews(session, now, root.opacity);
    const stationKinds = localViews.map((view) => view.kind);

    for (const view of localViews) {
      const entry = view.entry;
      const node: NodeRef = { kind: 'station', session: session.id, station: view.kind };
      const stationKey = `station:${session.id}:${view.kind}`;
      const key = `station:${session.id}:${view.kind}`;
      const badge = badgeFor(entry.failures, now, clearedFailures[key], dismissedFailures);
      const running = view.kind === 'subagents' ? (catchingUp ? 0 : session.runningSubagents) : 0;
      stations.push({
        key: stationKey,
        node,
        kind: 'local',
        stationKind: view.kind,
        name: stationName(view.kind),
        uses: entry.uses,
        failures: entry.failureCount,
        busy: !catchingUp && (entry.pending > 0 || isBusy(entry.lastUse, now)),
        live: !catchingUp && (entry.pending > 0 || isLive(entry.lastUse, now)),
        lastActivity: entry.lastUse > 0 ? entry.lastUse : null,
        lastFailureAt: entry.lastFailureAt,
        rate: null,
        running,
        subLabel: subLabelFor(view.kind, entry.uses, running),
        errorBadge: badge.count,
        errorBadgeOpacity: badge.opacity,
        lastFailureId: badge.latestFailureId,
        opacity: view.opacity,
      });
    }

    const children: MapChild[] = (childrenByRoot.get(session.id) ?? []).map((child) => {
      const childSession = child.session;
      const contextPercent =
        childSession.contextTokens !== null &&
        childSession.contextWindow !== null &&
        childSession.contextWindow > 0
          ? percentOf(childSession.contextTokens, childSession.contextWindow)
          : null;
      const live =
        !catchingUp &&
        childSession.endedAt === null &&
        (childSession.pendingToolCount > 0 ||
          pendingModelCount(childSession) > 0 ||
          isLive(childSession.lastActivity, now));
      return {
        id: childSession.id,
        label: childSession.label,
        contextPercent,
        lastActivity: childSession.lastActivity,
        live,
        opacity: child.opacity,
      };
    });

    const contextPercent =
      session.contextTokens !== null && session.contextWindow !== null && session.contextWindow > 0
        ? percentOf(session.contextTokens, session.contextWindow)
        : null;

    agents.push({
      id: session.id,
      label: session.label,
      harness: session.harness,
      displayName: harnessDisplayName(session.harness),
      coreName: session.label,
      model: session.modelLabel ?? session.startedModel ?? null,
      contextPercent,
      lastActivity: session.lastActivity,
      stationKinds,
      children,
      runningSubagents: catchingUp ? 0 : session.runningSubagents,
      opacity: root.opacity,
    });
  }

  for (const provider of cappedModels) {
    const entry = hubGlobal.models.get(provider);
    const lastActivity = entry?.lastUse ?? 0;
    const opacity = idleOpacity(lastActivity, (entry?.pending ?? 0) > 0, now) ?? 1;
    const rate = catchingUp ? null : (entry?.rate ?? null);
    stations.push({
      key: `model:${provider}`,
      node: { kind: 'model', provider },
      kind: 'model',
      provider,
      name: providerTitle(provider),
      uses: entry?.uses ?? 0,
      failures: 0,
      busy: !catchingUp && ((entry?.pending ?? 0) > 0 || isBusy(lastActivity, now)),
      live: !catchingUp && ((entry?.pending ?? 0) > 0 || isLive(lastActivity, now)),
      lastActivity: lastActivity > 0 ? lastActivity : null,
      lastFailureAt: null,
      rate,
      running: 0,
      subLabel: rate === null ? '— tok/s' : `${Math.round(rate)} tok/s`,
      errorBadge: 0,
      errorBadgeOpacity: 0,
      lastFailureId: null,
      opacity,
    });
  }

  for (const server of cappedMcp) {
    const entry = hubGlobal.mcp.get(server);
    const lastActivity = entry?.lastUse ?? 0;
    const opacity = idleOpacity(lastActivity, (entry?.pending ?? 0) > 0, now) ?? 1;
    const badge = badgeFor(
      entry?.failures ?? [],
      now,
      clearedFailures[`mcp:${server}`],
      dismissedFailures,
    );
    const uses = entry?.uses ?? 0;
    stations.push({
      key: `mcp:${server}`,
      node: { kind: 'mcp', server },
      kind: 'mcp',
      server,
      name: server,
      uses,
      failures: entry?.failureCount ?? 0,
      busy: !catchingUp && ((entry?.pending ?? 0) > 0 || isBusy(lastActivity, now)),
      live: !catchingUp && ((entry?.pending ?? 0) > 0 || isLive(lastActivity, now)),
      lastActivity: lastActivity > 0 ? lastActivity : null,
      lastFailureAt: entry?.lastFailureAt ?? null,
      rate: null,
      running: 0,
      subLabel: `${uses} ${plural(uses, 'call', 'calls')}`,
      errorBadge: badge.count,
      errorBadgeOpacity: badge.opacity,
      lastFailureId: badge.latestFailureId,
      opacity,
    });
  }

  const spokes: MapSpoke[] = [];

  for (const root of visibleRoots) {
    const session = root.session;
    const localViews = localStationViews(session, now, root.opacity);
    for (const view of localViews) {
      const stationKey = `station:${session.id}:${view.kind}`;
      const key = `station:${session.id}:${view.kind}`;
      spokes.push({
        key: `${session.id}\u0000${stationKey}`,
        agentId: session.id,
        stationKey,
        uses: view.entry.uses,
        live: !catchingUp && (view.entry.pending > 0 || isLive(view.entry.lastUse, now)),
        failedRecently: failedRecently(
          view.entry.failures,
          now,
          clearedFailures[key],
          dismissedFailures,
        ),
        rate: null,
        index: 0,
        opacity: view.opacity,
      });
    }

    for (const provider of cappedModels) {
      const entry = session.model.get(provider);
      if (entry === undefined || entry.uses <= 0) {
        continue;
      }
      const idle = modelSpokeOpacity(session, provider, now);
      if (idle === null) {
        continue;
      }
      spokes.push({
        key: `${session.id}\u0000model:${provider}`,
        agentId: session.id,
        stationKey: `model:${provider}`,
        uses: entry.uses,
        live: !catchingUp && (entry.pending > 0 || isLive(entry.lastUse, now)),
        failedRecently: false,
        rate: catchingUp ? null : entry.rate,
        index: 0,
        opacity: idle * root.opacity,
      });
    }

    for (const server of cappedMcp) {
      const entry = session.mcp.get(server);
      if (entry === undefined || entry.uses <= 0) {
        continue;
      }
      const idle = mcpSpokeOpacity(session, server, now);
      if (idle === null) {
        continue;
      }
      spokes.push({
        key: `${session.id}\u0000mcp:${server}`,
        agentId: session.id,
        stationKey: `mcp:${server}`,
        uses: entry.uses,
        live: !catchingUp && (entry.pending > 0 || isLive(entry.lastUse, now)),
        failedRecently: failedRecently(
          entry.failures,
          now,
          clearedFailures[`mcp:${server}`],
          dismissedFailures,
        ),
        rate: null,
        index: 0,
        opacity: idle * root.opacity,
      });
    }
  }

  spokes.sort((left, right) => left.key.localeCompare(right.key));
  const indexedSpokes = spokes.map((spoke, index) => ({ ...spoke, index }));

  const childSpokes: MapChildSpoke[] = [];
  for (const root of visibleRoots) {
    for (const child of childrenByRoot.get(root.session.id) ?? []) {
      const childSession = child.session;
      const live =
        !catchingUp &&
        childSession.endedAt === null &&
        (childSession.pendingToolCount > 0 ||
          pendingModelCount(childSession) > 0 ||
          isLive(childSession.lastActivity, now));
      childSpokes.push({
        key: `child:${childSession.id}`,
        childId: childSession.id,
        parentId: root.session.id,
        live,
        opacity: child.opacity * root.opacity,
      });
    }
  }
  childSpokes.sort((left, right) => left.key.localeCompare(right.key));

  const waves = (catchingUp ? [] : snapshot.waves)
    .filter(
      (wave) =>
        visibleSessionIds.has(wave.session) && wave.at <= now && now - wave.at <= WAVE_DURATION_MS,
    )
    .map((wave) => ({ key: wave.key, agentId: wave.session, at: wave.at }))
    .sort((left, right) => {
      const byTime = left.at - right.at;
      return byTime !== 0 ? byTime : left.key.localeCompare(right.key);
    });

  const longGenerations: MapLongGeneration[] = [];
  for (const sessionId of catchingUp ? [] : visibleSessionIds) {
    const session = snapshot.sessions.get(sessionId);
    if (session === undefined) {
      continue;
    }
    for (const [provider, queue] of session.pendingModels) {
      if (!cappedModels.includes(provider)) {
        continue;
      }
      const oldest = queue.find((pending) => now - pending.ts > SPINNER_DELAY_MS);
      if (oldest !== undefined) {
        longGenerations.push({
          key: `${sessionId}:${provider}:${oldest.ts}`,
          agentId: sessionId,
          stationKey: `model:${provider}`,
          provider,
          since: oldest.ts,
        });
      }
    }
  }
  longGenerations.sort((left, right) => left.key.localeCompare(right.key));

  return {
    agents,
    hiddenAgents: hiddenRoots.length,
    hiddenSessions: hiddenRoots.map((entry) => sessionInfo(entry.session)),
    pinnedSessions: visibleRoots
      .filter((entry) => pinSet.has(entry.session.id))
      .map((entry) => sessionInfo(entry.session)),
    slots,
    stations,
    spokes: indexedSpokes,
    childSpokes,
    waves,
    longGenerations,
    hub: snapshot.hub,
    models: cappedModels,
    mcpServers: cappedMcp,
  };
}

export interface FocusState {
  readonly active: boolean;
  readonly nodes: ReadonlySet<string>;
  readonly spokes: ReadonlySet<string>;
}

export function focusState(model: MapModel, selected: NodeRef | null): FocusState {
  if (selected === null) {
    return { active: false, nodes: new Set<string>(), spokes: new Set<string>() };
  }

  const nodes = new Set<string>();
  const spokes = new Set<string>();
  const selectedKey = nodeKey(selected);
  nodes.add(selectedKey);

  const linkSpoke = (spoke: MapSpoke): void => {
    spokes.add(spoke.key);
    nodes.add(`agent:${spoke.agentId}`);
    nodes.add(spoke.stationKey);
  };

  switch (selected.kind) {
    case 'agent': {
      const root = model.agents.find((agent) => agent.id === selected.session);
      if (root !== undefined) {
        for (const child of root.children) {
          nodes.add(`agent:${child.id}`);
        }
        for (const spoke of model.spokes) {
          if (spoke.agentId === root.id) {
            linkSpoke(spoke);
          }
        }
        for (const childSpoke of model.childSpokes) {
          if (childSpoke.parentId === root.id) {
            spokes.add(childSpoke.key);
          }
        }
      } else {
        for (const childSpoke of model.childSpokes) {
          if (childSpoke.childId === selected.session) {
            spokes.add(childSpoke.key);
            nodes.add(`agent:${childSpoke.parentId}`);
          }
        }
      }
      break;
    }

    case 'station': {
      for (const spoke of model.spokes) {
        if (spoke.stationKey === selectedKey) {
          linkSpoke(spoke);
        }
      }
      break;
    }

    case 'model':
    case 'mcp': {
      for (const spoke of model.spokes) {
        if (spoke.stationKey === selectedKey) {
          linkSpoke(spoke);
        }
      }
      nodes.add('hub');
      break;
    }

    case 'hub': {
      nodes.add('hub');
      for (const station of model.stations) {
        if (station.kind === 'model' || station.kind === 'mcp') {
          nodes.add(station.key);
        }
      }
      for (const spoke of model.spokes) {
        const station = model.stations.find((entry) => entry.key === spoke.stationKey);
        if (station !== undefined && (station.kind === 'model' || station.kind === 'mcp')) {
          linkSpoke(spoke);
        }
      }
      break;
    }
  }

  return { active: true, nodes, spokes };
}
