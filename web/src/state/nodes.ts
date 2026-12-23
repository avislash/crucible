/**
 * PROVISIONAL node mapping.
 *
 * How events map to focusable nodes is the mock's own guess until the hub's
 * event contract defines it. Tool names are read from `data.tool`, falling
 * back to `target`.
 */

import { toolEventData } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import { approvalFields, isInternalSubagent, modelFields } from '../api/mock/provisional';
import { buildSessionIdentityResolver } from './sessionIdentity';

export type StationKind = 'shell' | 'files' | 'subagents' | 'web' | 'tools';

export type NodeRef =
  | { readonly kind: 'agent'; readonly session: string }
  | { readonly kind: 'station'; readonly session: string; readonly station: StationKind }
  | { readonly kind: 'mcp'; readonly server: string }
  | { readonly kind: 'model'; readonly provider: string }
  | { readonly kind: 'hub' };

const STATION_NAMES: Readonly<Record<StationKind, string>> = {
  shell: 'Shell',
  files: 'Files',
  subagents: 'Subagents',
  web: 'Web',
  tools: 'Tools',
};

export function stationName(station: StationKind): string {
  return STATION_NAMES[station];
}

export function nodeKey(node: NodeRef): string {
  switch (node.kind) {
    case 'agent':
      return `agent:${node.session}`;
    case 'station':
      return `station:${node.session}:${node.station}`;
    case 'mcp':
      return `mcp:${node.server}`;
    case 'model':
      return `model:${node.provider}`;
    case 'hub':
      return 'hub';
  }
}

function toolName(event: CrucibleEvent): string | undefined {
  const tool = toolEventData(event).tool;
  if (tool !== undefined && tool !== '') {
    return tool;
  }
  return event.target === '' ? undefined : event.target;
}

export function stationForTool(tool: string | undefined): StationKind | { readonly mcp: string } {
  if (tool === undefined) {
    return 'tools';
  }

  if (tool.startsWith('mcp__')) {
    const rest = tool.slice('mcp__'.length);
    const separator = rest.indexOf('__');
    if (separator > 0 && separator + 2 < rest.length) {
      return { mcp: rest.slice(0, separator) };
    }
    return 'tools';
  }

  switch (tool) {
    case 'Bash':
      return 'shell';
    case 'Read':
    case 'Edit':
    case 'MultiEdit':
    case 'Write':
    case 'NotebookEdit':
    case 'NotebookRead':
    case 'Grep':
    case 'Glob':
    case 'LS':
      return 'files';
    case 'Task':
    case 'Agent':
      return 'subagents';
    case 'WebFetch':
    case 'WebSearch':
      return 'web';
    default:
      return 'tools';
  }
}

function modelProvider(event: CrucibleEvent): string {
  return modelFields(event).provider ?? 'other';
}

export function nodesForEvent(
  event: CrucibleEvent,
  sessionOverride?: string | null,
): readonly NodeRef[] {
  const session = sessionOverride === undefined ? event.session : sessionOverride;

  switch (event.kind) {
    case 'gap': {
      const nodes: NodeRef[] = [];
      if (session !== null) {
        nodes.push({ kind: 'agent', session });
      }
      nodes.push({ kind: 'hub' });
      return nodes;
    }

    case 'metric':
      return [];

    case 'tool.start':
    case 'tool.end': {
      const nodes: NodeRef[] = [];
      if (session !== null) {
        nodes.push({ kind: 'agent', session });
      }

      const target = stationForTool(toolName(event));
      if (typeof target === 'string') {
        if (session !== null) {
          nodes.push({ kind: 'station', session, station: target });
        }
      } else {
        nodes.push({ kind: 'mcp', server: target.mcp });
        nodes.push({ kind: 'hub' });
      }
      return nodes;
    }

    case 'subagent.start':
    case 'subagent.end': {
      if (event.kind === 'subagent.end' && isInternalSubagent(event)) {
        return [];
      }

      const nodes: NodeRef[] = [];
      if (session !== null) {
        nodes.push({ kind: 'agent', session });
        nodes.push({ kind: 'station', session, station: 'subagents' });
      }
      return nodes;
    }

    case 'model.request':
    case 'model.response': {
      const nodes: NodeRef[] = [];
      if (session !== null) {
        nodes.push({ kind: 'agent', session });
      }
      nodes.push({ kind: 'model', provider: modelProvider(event) });
      nodes.push({ kind: 'hub' });
      return nodes;
    }

    case 'approval.request':
    case 'approval.decision': {
      const nodes: NodeRef[] = [];
      if (session !== null) {
        nodes.push({ kind: 'agent', session });
      }

      const target = stationForTool(approvalFields(event).tool);
      if (typeof target === 'string') {
        if (session !== null) {
          nodes.push({ kind: 'station', session, station: target });
        }
      } else {
        nodes.push({ kind: 'mcp', server: target.mcp });
      }
      nodes.push({ kind: 'hub' });
      return nodes;
    }

    default: {
      const nodes: NodeRef[] = [];
      if (session !== null) {
        nodes.push({ kind: 'agent', session });
      }
      return nodes;
    }
  }
}

export function selectNodes(events: readonly CrucibleEvent[]): readonly NodeRef[] {
  const seen = new Set<string>();
  const nodes: NodeRef[] = [];
  const resolver = buildSessionIdentityResolver(events);

  for (const event of events) {
    for (const node of nodesForEvent(event, resolver.resolveEventSession(event))) {
      const key = nodeKey(node);
      if (seen.has(key)) {
        continue;
      }
      seen.add(key);
      nodes.push(node);
    }
  }

  return nodes;
}

function modelTitle(provider: string): string {
  if (provider === 'anthropic') {
    return 'Anthropic';
  }
  if (provider === 'deepseek') {
    return 'DeepSeek';
  }
  return provider;
}

export function nodeTitle(node: NodeRef, labels: ReadonlyMap<string, string>): string {
  switch (node.kind) {
    case 'agent':
      return labels.get(node.session) ?? node.session;
    case 'station': {
      const label = labels.get(node.session) ?? node.session;
      return `${stationName(node.station)} (${label})`;
    }
    case 'mcp':
      return node.server;
    case 'model':
      return modelTitle(node.provider);
    case 'hub':
      return 'hub';
  }
}

export function nodeColor(node: NodeRef): string {
  switch (node.kind) {
    case 'agent':
    case 'hub':
      return 'var(--text)';
    case 'station':
      return 'var(--kind-tool)';
    case 'mcp':
      return 'var(--kind-mcp)';
    case 'model':
      if (node.provider === 'anthropic') {
        return 'var(--kind-cloud)';
      }
      if (node.provider === 'deepseek') {
        return 'var(--kind-spark)';
      }
      return 'var(--kind-tool)';
  }
}
