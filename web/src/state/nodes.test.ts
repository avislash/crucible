import { describe, expect, it } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import {
  nodeColor,
  nodeKey,
  nodesForEvent,
  nodeTitle,
  selectNodes,
  stationForTool,
  type NodeRef,
} from './nodes';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const SESSION = 'cs_0123456789abcdef';
const OTHER_SESSION = 'cs_1111111111111111';
const LABELS = new Map<string, string>([
  [SESSION, 'claude'],
  [OTHER_SESSION, 'claude-2'],
]);
let nextIndex = 0;

function encodeBase32(value: number, length: number): string {
  let out = '';
  let current = value;
  for (let index = 0; index < length; index += 1) {
    out = `${ID_CHARS[current % ID_CHARS.length] ?? '0'}${out}`;
    current = Math.floor(current / ID_CHARS.length);
  }
  return out;
}

function makeEvent(overrides: Readonly<Record<string, unknown>>): CrucibleEvent {
  const index = nextIndex;
  nextIndex += 1;
  const result = parseEvent({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(Date.parse('2026-11-24T14:00:00.000Z') + index * 1000).toISOString(),
    machine: 'laptop',
    session: SESSION,
    parent_session: null,
    harness: 'claude-code',
    kind: 'prompt',
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  });
  if (!result.ok) {
    throw new Error(result.error);
  }
  return result.event;
}

function keysFor(overrides: Readonly<Record<string, unknown>>): readonly string[] {
  return nodesForEvent(makeEvent(overrides)).map(nodeKey);
}

describe('nodesForEvent', () => {
  it('maps a shell tool to the agent and shell station', () => {
    expect(
      keysFor({
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', input: { command: 'go test ./...' } },
      }),
    ).toEqual([`agent:${SESSION}`, `station:${SESSION}:shell`]);
  });

  it('maps file tools to the files station', () => {
    for (const tool of [
      'Read',
      'Edit',
      'MultiEdit',
      'Write',
      'NotebookEdit',
      'NotebookRead',
      'Grep',
      'Glob',
      'LS',
    ]) {
      expect(keysFor({ kind: 'tool.start', target: tool, data: { tool, input: {} } })).toEqual([
        `agent:${SESSION}`,
        `station:${SESSION}:files`,
      ]);
    }
  });

  it('maps task tools to the subagents station', () => {
    for (const tool of ['Task', 'Agent']) {
      expect(keysFor({ kind: 'tool.start', target: tool, data: { tool, input: {} } })).toEqual([
        `agent:${SESSION}`,
        `station:${SESSION}:subagents`,
      ]);
    }
  });

  it('maps web tools to the web station', () => {
    for (const tool of ['WebFetch', 'WebSearch']) {
      expect(keysFor({ kind: 'tool.start', target: tool, data: { tool, input: {} } })).toEqual([
        `agent:${SESSION}`,
        `station:${SESSION}:web`,
      ]);
    }
  });

  it('maps MCP tools to the server and the hub', () => {
    expect(
      keysFor({
        kind: 'tool.start',
        target: 'mcp__search__query',
        data: { tool: 'mcp__search__query', input: { query: 'release notes' } },
      }),
    ).toEqual([`agent:${SESSION}`, 'mcp:search', 'hub']);
  });

  it('falls back to the target when data.tool is missing', () => {
    expect(keysFor({ kind: 'tool.start', target: 'Bash', data: {} })).toEqual([
      `agent:${SESSION}`,
      `station:${SESSION}:shell`,
    ]);
  });

  it('maps missing and unknown tools to the tools station', () => {
    expect(keysFor({ kind: 'tool.start', target: '', data: {} })).toEqual([
      `agent:${SESSION}`,
      `station:${SESSION}:tools`,
    ]);
    expect(
      keysFor({ kind: 'tool.start', target: 'Unknown', data: { tool: 'Unknown', input: {} } }),
    ).toEqual([`agent:${SESSION}`, `station:${SESSION}:tools`]);
  });

  it('maps subagent events to the subagents station', () => {
    expect(keysFor({ kind: 'subagent.start', data: { agent_type: 'Explore' } })).toEqual([
      `agent:${SESSION}`,
      `station:${SESSION}:subagents`,
    ]);
    expect(keysFor({ kind: 'subagent.end', data: { last_assistant_message: 'done' } })).toEqual([
      `agent:${SESSION}`,
      `station:${SESSION}:subagents`,
    ]);
  });

  it('maps an internal subagent.end to no nodes', () => {
    expect(keysFor({ kind: 'subagent.end', data: { internal: true } })).toEqual([]);
  });

  it('maps model events to the provider model and the hub', () => {
    expect(keysFor({ kind: 'model.request', data: { provider: 'anthropic', model: 'm' } })).toEqual(
      [`agent:${SESSION}`, 'model:anthropic', 'hub'],
    );
    expect(keysFor({ kind: 'model.response', data: { provider: 'deepseek', model: 'm' } })).toEqual(
      [`agent:${SESSION}`, 'model:deepseek', 'hub'],
    );
    expect(keysFor({ kind: 'model.request', data: { model: 'm' } })).toEqual([
      `agent:${SESSION}`,
      'model:other',
      'hub',
    ]);
  });

  it('maps approvals to the tool node and the hub', () => {
    expect(
      keysFor({
        kind: 'approval.request',
        data: { approval_id: 'a1', action: 'run-bash', tool: 'Bash' },
      }),
    ).toEqual([`agent:${SESSION}`, `station:${SESSION}:shell`, 'hub']);
    expect(
      keysFor({
        kind: 'approval.decision',
        data: { approval_id: 'a1', decision: 'approved', tool: 'mcp__search__query' },
      }),
    ).toEqual([`agent:${SESSION}`, 'mcp:search', 'hub']);
  });

  it('maps gaps to the hub only and metrics to nothing', () => {
    expect(keysFor({ kind: 'gap', session: null, data: { dropped: 1 } })).toEqual(['hub']);
    expect(keysFor({ kind: 'metric', data: { host: 'laptop' } })).toEqual([]);
  });

  it('maps prompt, turn, session, context and tool.intent events to the agent only', () => {
    for (const kind of [
      'prompt',
      'turn.end',
      'session.start',
      'session.end',
      'context',
      'tool.intent',
    ]) {
      expect(keysFor({ kind, data: {} })).toEqual([`agent:${SESSION}`]);
    }
  });

  it('builds stable keys for every node kind', () => {
    const nodes: readonly NodeRef[] = [
      { kind: 'agent', session: SESSION },
      { kind: 'station', session: SESSION, station: 'shell' },
      { kind: 'mcp', server: 'search' },
      { kind: 'model', provider: 'anthropic' },
      { kind: 'hub' },
    ];
    expect(nodes.map(nodeKey)).toEqual([
      `agent:${SESSION}`,
      `station:${SESSION}:shell`,
      'mcp:search',
      'model:anthropic',
      'hub',
    ]);
  });

  it('maps tool names to station targets', () => {
    expect(stationForTool('Bash')).toBe('shell');
    expect(stationForTool('Read')).toBe('files');
    expect(stationForTool('Task')).toBe('subagents');
    expect(stationForTool('WebFetch')).toBe('web');
    expect(stationForTool(undefined)).toBe('tools');
    expect(stationForTool('Other')).toBe('tools');
    expect(stationForTool('mcp__search__query')).toEqual({ mcp: 'search' });
    expect(stationForTool('mcp__broken')).toBe('tools');
  });
});

describe('selectNodes', () => {
  it('keeps unique nodes in first appearance order', () => {
    const events = [
      makeEvent({ kind: 'session.start' }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', input: { command: 'one' } },
      }),
      makeEvent({
        kind: 'tool.start',
        target: 'Read',
        data: { tool: 'Read', input: {} },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash' },
      }),
      makeEvent({
        kind: 'model.request',
        data: { provider: 'anthropic', model: 'm' },
      }),
      makeEvent({ kind: 'gap', session: null, data: { dropped: 1 } }),
    ];

    expect(selectNodes(events).map(nodeKey)).toEqual([
      `agent:${SESSION}`,
      `station:${SESSION}:shell`,
      `station:${SESSION}:files`,
      'model:anthropic',
      'hub',
    ]);
  });
});

describe('nodeTitle', () => {
  it('uses the session label, station names and model names', () => {
    expect(nodeTitle({ kind: 'agent', session: SESSION }, LABELS)).toBe('claude');
    expect(nodeTitle({ kind: 'agent', session: OTHER_SESSION }, LABELS)).toBe('claude-2');
    expect(nodeTitle({ kind: 'station', session: SESSION, station: 'shell' }, LABELS)).toBe(
      'Shell (claude)',
    );
    expect(nodeTitle({ kind: 'mcp', server: 'search' }, LABELS)).toBe('search');
    expect(nodeTitle({ kind: 'model', provider: 'anthropic' }, LABELS)).toBe('Anthropic');
    expect(nodeTitle({ kind: 'model', provider: 'deepseek' }, LABELS)).toBe('DeepSeek');
    expect(nodeTitle({ kind: 'model', provider: 'other' }, LABELS)).toBe('other');
    expect(nodeTitle({ kind: 'hub' }, LABELS)).toBe('hub');
  });

  it('falls back to the session id without a label', () => {
    expect(nodeTitle({ kind: 'agent', session: SESSION }, new Map())).toBe(SESSION);
    expect(nodeTitle({ kind: 'station', session: SESSION, station: 'files' }, new Map())).toBe(
      `Files (${SESSION})`,
    );
  });
});

describe('nodeColor', () => {
  it('uses token colors for every node kind', () => {
    expect(nodeColor({ kind: 'agent', session: SESSION })).toBe('var(--text)');
    expect(nodeColor({ kind: 'hub' })).toBe('var(--text)');
    expect(nodeColor({ kind: 'station', session: SESSION, station: 'web' })).toBe(
      'var(--kind-tool)',
    );
    expect(nodeColor({ kind: 'mcp', server: 'search' })).toBe('var(--kind-mcp)');
    expect(nodeColor({ kind: 'model', provider: 'anthropic' })).toBe('var(--kind-cloud)');
    expect(nodeColor({ kind: 'model', provider: 'deepseek' })).toBe('var(--kind-spark)');
    expect(nodeColor({ kind: 'model', provider: 'other' })).toBe('var(--kind-tool)');
  });
});
