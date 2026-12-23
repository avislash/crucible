import type { ClearedFailures } from '../state/clearedFailures';
import { isFailureSeen } from '../state/clearedFailures';
import { nodeKey, stationName, type NodeRef } from '../state/nodes';
import type { AggregateSnapshot, SessionAggregate } from '../state/sessionAggregates';
import { NODE_IDLE_REMOVE_MS } from '../map/windows';
import { providerTitle, type MapModel } from '../map/derive';
import { seenState } from '../machines/derive';
import { filterFailures, type FeedItem } from './derive';

export type NodePickerGroup = 'models' | 'local' | 'mcp';

export const NODE_GROUP_LABELS: Readonly<Record<NodePickerGroup, string>> = {
  models: 'Models',
  local: 'Local tools',
  mcp: 'MCP servers',
};

const GROUP_ORDER: readonly NodePickerGroup[] = ['models', 'local', 'mcp'];
const NO_DISMISSED: ReadonlySet<string> = new Set<string>();

export interface SessionPickerEntry {
  readonly id: string;
  readonly label: string;
  readonly lastActivity: number;
  readonly activity: string;
  readonly fresh: boolean;
  readonly failureCount: number;
}

export interface NodePickerEntry {
  readonly key: string;
  readonly label: string;
  readonly name: string;
  readonly node: NodeRef;
  readonly lastUse: number;
  readonly count: number | null;
  readonly older: boolean;
  readonly group: NodePickerGroup | null;
  readonly failureCount: number;
}

export interface NodePickerGroups {
  readonly active: readonly NodePickerEntry[];
  readonly older: readonly NodePickerEntry[];
  readonly total: number;
}

function countFailuresForKey(
  feed: readonly FeedItem[],
  key: string,
  cleared: ClearedFailures,
  dismissed: ReadonlySet<string>,
): number {
  return filterFailures(feed, key, cleared, false, dismissed).items.length;
}

/** Root sessions on the map plus the hidden ones behind "+N more". */
export function buildSessionPickerEntries(
  model: MapModel,
  now: number,
  cleared: ClearedFailures,
  feed: readonly FeedItem[],
  dismissed: ReadonlySet<string> = NO_DISMISSED,
): readonly SessionPickerEntry[] {
  const seen = new Set<string>();
  const entries: SessionPickerEntry[] = [];
  const add = (id: string, label: string, lastActivity: number): void => {
    if (seen.has(id)) {
      return;
    }
    seen.add(id);
    const state = seenState(new Date(lastActivity).toISOString(), now);
    entries.push({
      id,
      label,
      lastActivity,
      activity: state.text,
      fresh: state.fresh,
      failureCount: countFailuresForKey(feed, `agent:${id}`, cleared, dismissed),
    });
  };
  for (const agent of model.agents) {
    add(agent.id, agent.label, agent.lastActivity);
  }
  for (const session of [...model.hiddenSessions, ...model.pinnedSessions]) {
    add(session.id, session.label, session.lastActivity);
  }
  return entries.sort((left, right) => {
    const byTime = right.lastActivity - left.lastActivity;
    return byTime !== 0 ? byTime : left.id.localeCompare(right.id);
  });
}

export function shortNodeName(node: NodeRef): string {
  switch (node.kind) {
    case 'agent':
      return 'All nodes';
    case 'station':
      return stationName(node.station);
    case 'mcp':
      return node.server;
    case 'model':
      return providerTitle(node.provider);
    case 'hub':
      return 'hub';
  }
}

function isNodeOlder(lastUse: number, active: boolean, now: number): boolean {
  if (active || lastUse <= 0) {
    return false;
  }
  return now - lastUse >= NODE_IDLE_REMOVE_MS;
}

function groupRank(group: NodePickerGroup | null): number {
  if (group === null) {
    return -1;
  }
  const index = GROUP_ORDER.indexOf(group);
  return index === -1 ? GROUP_ORDER.length : index;
}

function sortEntries(entries: readonly NodePickerEntry[]): readonly NodePickerEntry[] {
  return [...entries].sort((left, right) => {
    const byGroup = groupRank(left.group) - groupRank(right.group);
    if (byGroup !== 0) {
      return byGroup;
    }
    const byTime = right.lastUse - left.lastUse;
    return byTime !== 0 ? byTime : left.label.localeCompare(right.label);
  });
}

function aggregateFailureCount(
  failures: readonly { readonly id: string; readonly ts: number }[],
  clearedUpTo: ClearedFailures[string] | undefined,
  dismissed: ReadonlySet<string>,
): number {
  let count = 0;
  for (const failure of failures) {
    if (!isFailureSeen(failure.ts, failure.id, clearedUpTo, dismissed)) {
      count += 1;
    }
  }
  return count;
}

function entryFailureCount(
  feed: readonly FeedItem[] | undefined,
  key: string,
  cleared: ClearedFailures,
  dismissed: ReadonlySet<string>,
  failures: readonly { readonly id: string; readonly ts: number }[],
): number {
  if (feed !== undefined) {
    return countFailuresForKey(feed, key, cleared, dismissed);
  }
  return aggregateFailureCount(failures, cleared[key], dismissed);
}

function buildFailureEntries(
  session: SessionAggregate,
  now: number,
  cleared: ClearedFailures,
  dismissed: ReadonlySet<string>,
  feed: readonly FeedItem[] | undefined,
): NodePickerGroups {
  const entries: NodePickerEntry[] = [];

  const agentNode: NodeRef = { kind: 'agent', session: session.id };
  const agentKey = nodeKey(agentNode);
  const agentCount = entryFailureCount(feed, agentKey, cleared, dismissed, []);
  if (agentCount > 0) {
    entries.push({
      key: agentKey,
      label: `All nodes ${agentCount}`,
      name: 'All nodes',
      node: agentNode,
      lastUse: session.lastActivity,
      count: agentCount,
      older: false,
      group: null,
      failureCount: agentCount,
    });
  }

  for (const [kind, entry] of session.local) {
    const node: NodeRef = { kind: 'station', session: session.id, station: kind };
    const key = nodeKey(node);
    const count = entryFailureCount(feed, key, cleared, dismissed, entry.failures);
    if (count === 0) {
      continue;
    }
    const name = stationName(kind);
    const running = kind === 'subagents' ? session.runningSubagents : 0;
    entries.push({
      key,
      label: `${name} ${count}`,
      name,
      node,
      lastUse: entry.lastUse,
      count,
      older: isNodeOlder(entry.lastUse, entry.pending > 0 || running > 0, now),
      group: 'local',
      failureCount: count,
    });
  }

  for (const [server, entry] of session.mcp) {
    const node: NodeRef = { kind: 'mcp', server };
    const key = nodeKey(node);
    const count = entryFailureCount(feed, key, cleared, dismissed, entry.failures);
    if (count === 0) {
      continue;
    }
    entries.push({
      key,
      label: `${server} ${count}`,
      name: server,
      node,
      lastUse: entry.lastUse,
      count,
      older: isNodeOlder(entry.lastUse, entry.pending > 0, now),
      group: 'mcp',
      failureCount: count,
    });
  }

  for (const [provider, entry] of session.model) {
    const node: NodeRef = { kind: 'model', provider };
    const key = nodeKey(node);
    const count = entryFailureCount(feed, key, cleared, dismissed, entry.failures);
    if (count === 0) {
      continue;
    }
    const name = providerTitle(provider);
    entries.push({
      key,
      label: `${name} ${count}`,
      name,
      node,
      lastUse: entry.lastUse,
      count,
      older: isNodeOlder(entry.lastUse, entry.pending > 0, now),
      group: 'models',
      failureCount: count,
    });
  }

  const active = sortEntries(entries.filter((entry) => !entry.older));
  const older = sortEntries(entries.filter((entry) => entry.older));
  return { active, older, total: entries.length };
}

/** The chosen session's nodes: All nodes, local stations, MCP servers and models. */
export function buildNodePickerEntries(
  snapshot: AggregateSnapshot,
  sessionId: string,
  now: number,
  options: {
    readonly failuresMode: boolean;
    readonly cleared: ClearedFailures;
    readonly dismissed?: ReadonlySet<string>;
    readonly feed?: readonly FeedItem[];
  },
): NodePickerGroups {
  const session = snapshot.sessions.get(sessionId);
  if (session === undefined) {
    return { active: [], older: [], total: 0 };
  }
  const dismissed = options.dismissed ?? NO_DISMISSED;
  if (options.failuresMode) {
    return buildFailureEntries(session, now, options.cleared, dismissed, options.feed);
  }

  const agentNode: NodeRef = { kind: 'agent', session: sessionId };
  const agentKey = nodeKey(agentNode);
  const allNodes: NodePickerEntry = {
    key: agentKey,
    label: 'All nodes',
    name: 'All nodes',
    node: agentNode,
    lastUse: session.lastActivity,
    count: null,
    older: false,
    group: null,
    failureCount: entryFailureCount(options.feed, agentKey, options.cleared, dismissed, []),
  };
  const entries: NodePickerEntry[] = [];

  for (const [kind, entry] of session.local) {
    const running = kind === 'subagents' ? session.runningSubagents : 0;
    if (!(entry.uses > 0 || running > 0 || entry.pending > 0)) {
      continue;
    }
    const node: NodeRef = { kind: 'station', session: sessionId, station: kind };
    const name = stationName(kind);
    const key = nodeKey(node);
    entries.push({
      key,
      label: name,
      name,
      node,
      lastUse: entry.lastUse,
      count: null,
      older: isNodeOlder(entry.lastUse, entry.pending > 0 || running > 0, now),
      group: 'local',
      failureCount: entryFailureCount(
        options.feed,
        key,
        options.cleared,
        dismissed,
        entry.failures,
      ),
    });
  }

  for (const [server, entry] of session.mcp) {
    if (!(entry.uses > 0 || entry.failureCount > 0 || entry.pending > 0)) {
      continue;
    }
    const node: NodeRef = { kind: 'mcp', server };
    const key = nodeKey(node);
    entries.push({
      key,
      label: server,
      name: server,
      node,
      lastUse: entry.lastUse,
      count: null,
      older: isNodeOlder(entry.lastUse, entry.pending > 0, now),
      group: 'mcp',
      failureCount: entryFailureCount(
        options.feed,
        key,
        options.cleared,
        dismissed,
        entry.failures,
      ),
    });
  }

  for (const [provider, entry] of session.model) {
    if (!(entry.uses > 0 || entry.lastUse > 0 || entry.pending > 0)) {
      continue;
    }
    const node: NodeRef = { kind: 'model', provider };
    const name = providerTitle(provider);
    const key = nodeKey(node);
    entries.push({
      key,
      label: name,
      name,
      node,
      lastUse: entry.lastUse,
      count: null,
      older: isNodeOlder(entry.lastUse, entry.pending > 0, now),
      group: 'models',
      failureCount: entryFailureCount(
        options.feed,
        key,
        options.cleared,
        dismissed,
        entry.failures,
      ),
    });
  }

  const active = sortEntries(entries.filter((entry) => !entry.older));
  const older = sortEntries(entries.filter((entry) => entry.older));
  return {
    active: [allNodes, ...active],
    older,
    total: entries.length + 1,
  };
}

export function filterPickerOptions<T extends { readonly label: string }>(
  entries: readonly T[],
  query: string,
): readonly T[] {
  const needle = query.trim().toLowerCase();
  if (needle === '') {
    return entries;
  }
  return entries.filter((entry) => entry.label.toLowerCase().includes(needle));
}
