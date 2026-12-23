import { afterEach, describe, expect, it, vi } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { MockHub } from '../api/mock/mockHub';
import { approvalData, contextData, modelData } from '../api/mock/provisional';
import { SCENARIO_DURATION_MS } from '../api/mock/scenario';
import { parseEvent } from '../api/validate';
import { EventStore, type EventStoreStats } from '../state/eventStore';
import { selectNodes, type NodeRef } from '../state/nodes';
import { inspectNode, oneLine, overviewStats } from './inspect';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const SESSION = 'cs_0123456789abcdef';
const OTHER_SESSION = 'cs_1111111111111111';
const BASE_TIME = Date.parse('2026-11-24T14:00:00.000Z');
const EMPTY_STATS: EventStoreStats = { invalid: 0, duplicates: 0, evicted: 0 };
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
    ts: new Date(BASE_TIME + index * 1000).toISOString(),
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

const AGENT: NodeRef = { kind: 'agent', session: SESSION };
const SHELL: NodeRef = { kind: 'station', session: SESSION, station: 'shell' };
const SEARCH: NodeRef = { kind: 'mcp', server: 'search' };
const ANTHROPIC: NodeRef = { kind: 'model', provider: 'anthropic' };
const HUB: NodeRef = { kind: 'hub' };

function rowValue(detail: ReturnType<typeof inspectNode>, label: string): string | undefined {
  return detail.rows.find((row) => row.label === label)?.value;
}

function ioPairs(detail: ReturnType<typeof inspectNode>): readonly string[] {
  return detail.io.map((item) => `${item.dir} ${item.peer} ${item.text}`);
}

describe('inspectNode agent rows', () => {
  it('reads model, context, tokens, tool calls, status and held approvals', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: { model: 'claude-opus-5-5' } }),
      makeEvent({
        kind: 'model.response',
        data: modelData({
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 40,
          cache_write: 25,
          cache_read: 50,
          thinking: 0,
          context_tokens: 0,
          context_window: 200000,
          ttft_ms: 0,
          tokens_per_s: 54.2,
          stop_reason: 'end_turn',
        }),
      }),
      makeEvent({ kind: 'context', data: contextData({ tokens_used: 5000, window: 20000 }) }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 't1',
          prompt_id: 'p1',
        },
      }),
    ];

    const detail = inspectNode(events, AGENT, EMPTY_STATS);
    expect(detail.title).toBe('Claude Code · 0123');
    expect(detail.kindLine).toBe('Agent · Claude Code · laptop');
    const hermes = inspectNode(
      [
        makeEvent({
          session: OTHER_SESSION,
          harness: 'hermes',
          kind: 'session.start',
          data: { model: 'deepseek-v3' },
        }),
      ],
      { kind: 'agent', session: OTHER_SESSION },
      EMPTY_STATS,
    );
    expect(hermes.title).toBe('Hermes · 1111');
    expect(hermes.kindLine).toBe('Agent · Hermes · laptop');
    expect(rowValue(detail, 'Model')).toBe('claude-opus-5-5');
    expect(rowValue(detail, 'Context')).toBe('25% of window');
    expect(rowValue(detail, 'Tokens in / out')).toBe('175 / 40');
    expect(rowValue(detail, 'Tool calls')).toBe('1');
    expect(rowValue(detail, 'Status')).toBe('running');
    expect(detail.rows.find((row) => row.label === 'Held for approval')).toBeUndefined();

    const held = inspectNode(
      [
        ...events,
        makeEvent({
          kind: 'approval.request',
          data: approvalData({
            approval_id: 'a1',
            action: 'run-bash',
            rule: 'bash-allowlist',
            tool: 'Bash',
          }),
        }),
      ],
      AGENT,
      EMPTY_STATS,
    );
    const heldRow = held.rows.find((row) => row.label === 'Held for approval');
    expect(heldRow).toEqual({ label: 'Held for approval', value: '1', tone: 'danger' });

    const ended = inspectNode(
      [...events, makeEvent({ kind: 'session.end', data: {} })],
      AGENT,
      EMPTY_STATS,
    );
    expect(rowValue(ended, 'Status')).toBe('ended');
  });

  it('uses the newest model response model when session.start has none', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({ kind: 'model.request', data: { provider: 'anthropic', model: 'old' } }),
      makeEvent({ kind: 'model.response', data: { provider: 'anthropic', model: 'new' } }),
    ];

    expect(rowValue(inspectNode(events, AGENT, EMPTY_STATS), 'Model')).toBe('new');
  });

  it('ignores side-class model calls for the model label and context', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({
        kind: 'model.response',
        data: {
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          tokens_in: 100,
          tokens_out: 50,
          context_tokens: 860000,
          context_window: 1000000,
        },
      }),
      makeEvent({
        kind: 'model.response',
        data: modelData({
          model: 'claude-haiku-5-5',
          provider: 'anthropic',
          class: 'title',
          tokens_in: 1,
          tokens_out: 1,
          cache_write: 0,
          cache_read: 0,
          thinking: 0,
          context_tokens: 40000,
          context_window: 200000,
          ttft_ms: 0,
          tokens_per_s: 10,
          stop_reason: 'end_turn',
        }),
      }),
      makeEvent({
        kind: 'model.response',
        data: modelData({
          model: 'claude-haiku-5-5',
          provider: 'anthropic',
          class: 'other',
          tokens_in: 1,
          tokens_out: 1,
          cache_write: 0,
          cache_read: 0,
          thinking: 0,
          context_tokens: 1500,
          context_window: 200000,
          ttft_ms: 0,
          tokens_per_s: 10,
          stop_reason: 'end_turn',
        }),
      }),
    ];

    const detail = inspectNode(events, AGENT, EMPTY_STATS);
    expect(rowValue(detail, 'Model')).toBe('claude-opus-5-5');
    expect(rowValue(detail, 'Context')).toBe('86% of window');
  });
});

describe('inspectNode station and MCP rows', () => {
  it('counts calls, running and failures', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 's1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', error: 'exit status 1', tool_use_id: 's2', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', output: { stdout: 'ok' }, tool_use_id: 's3', prompt_id: 'p1' },
      }),
    ];

    const detail = inspectNode(events, SHELL, EMPTY_STATS);
    expect(detail.kindLine).toBe('Local tool · Bash · laptop');
    expect(rowValue(detail, 'Calls')).toBe('3');
    expect(rowValue(detail, 'Running')).toBe('1');
    expect(rowValue(detail, 'Failures')).toBe('1');
  });

  it('lists the distinct MCP clients', () => {
    const events = [
      makeEvent({
        kind: 'tool.start',
        target: 'mcp__search__query',
        data: {
          tool: 'mcp__search__query',
          input: { query: 'one' },
          tool_use_id: 'm1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        session: OTHER_SESSION,
        kind: 'tool.start',
        target: 'mcp__search__query',
        data: {
          tool: 'mcp__search__query',
          input: { query: 'two' },
          tool_use_id: 'm2',
          prompt_id: 'p1',
        },
      }),
    ];

    const detail = inspectNode(events, SEARCH, EMPTY_STATS);
    expect(detail.kindLine).toBe('MCP server on hub');
    expect(rowValue(detail, 'Calls')).toBe('2');
    expect(rowValue(detail, 'Running')).toBe('2');
    expect(rowValue(detail, 'Failures')).toBe('0');
    expect(rowValue(detail, 'Clients')).toBe('Claude Code · 0123, Claude Code · 1111');
  });
});

describe('inspectNode model rows', () => {
  it('counts requests, sums tokens, reads the last rate and lists models', () => {
    const events = [
      makeEvent({
        kind: 'model.request',
        data: { provider: 'anthropic', model: 'claude-opus-5-5', tokens_in: 10, cache_read: 5 },
      }),
      makeEvent({
        kind: 'model.response',
        data: {
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          tokens_in: 10,
          cache_read: 5,
          tokens_out: 20,
          tokens_per_s: 50.4,
        },
      }),
      makeEvent({
        kind: 'model.request',
        data: { provider: 'anthropic', model: 'claude-haiku' },
      }),
      makeEvent({
        kind: 'model.response',
        data: {
          provider: 'anthropic',
          model: 'claude-haiku',
          tokens_out: 5,
          tokens_per_s: 30.6,
        },
      }),
    ];

    const detail = inspectNode(events, ANTHROPIC, EMPTY_STATS);
    expect(detail.kindLine).toBe('Cloud model · via hub');
    expect(rowValue(detail, 'Requests')).toBe('2');
    expect(rowValue(detail, 'Tokens in / out')).toBe('15 / 25');
    expect(rowValue(detail, 'Last rate')).toBe('31 tok/s');
    expect(rowValue(detail, 'Models')).toBe('claude-opus-5-5, claude-haiku');
  });

  it('shows dashes when a provider has no data', () => {
    const detail = inspectNode([], ANTHROPIC, EMPTY_STATS);
    expect(rowValue(detail, 'Requests')).toBe('0');
    expect(rowValue(detail, 'Tokens in / out')).toBe('—');
    expect(rowValue(detail, 'Last rate')).toBe('—');
    expect(rowValue(detail, 'Models')).toBe('—');
  });
});

describe('inspectNode hub rows', () => {
  it('reads server, request, event and gap counters', () => {
    const events = [
      makeEvent({
        kind: 'tool.start',
        target: 'mcp__search__query',
        data: {
          tool: 'mcp__search__query',
          input: { query: 'one' },
          tool_use_id: 'h1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({ kind: 'model.request', data: { provider: 'anthropic', model: 'm' } }),
      makeEvent({ kind: 'gap', session: null, data: { dropped: 12 } }),
    ];

    const stats: EventStoreStats = { invalid: 2, duplicates: 3, evicted: 1 };
    const detail = inspectNode(events, HUB, stats);
    expect(detail.title).toBe('hub');
    expect(detail.kindLine).toBe('Hub · gateway, MCP and events');
    expect(rowValue(detail, 'MCP servers')).toBe('1');
    expect(rowValue(detail, 'Model requests')).toBe('1');
    expect(rowValue(detail, 'Events stored')).toBe('3');
    expect(rowValue(detail, 'Invalid dropped')).toBe('2');
    expect(rowValue(detail, 'Duplicates dropped')).toBe('3');
    expect(rowValue(detail, 'Gaps')).toBe('1');
    expect(rowValue(detail, 'Events lost')).toBe('12');
  });
});

describe('inspectNode IO', () => {
  it('shows an agent directions, peers and texts', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({ kind: 'prompt', data: { prompt: 'Fix the build.', origin: 'user' } }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 't1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: {
          tool: 'Bash',
          tool_use_id: 't1',
          output: { stdout: 'ok' },
          duration_ms: 1400,
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'model.request',
        data: {
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          tokens_in: 1420,
          cache_read: 1024,
          cache_write: 0,
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'model.response',
        data: {
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          tokens_out: 212,
          stop_reason: 'tool_use',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'subagent.start',
        data: { agent_type: 'Explore', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'subagent.end',
        data: { last_assistant_message: 'Found it.', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'approval.request',
        target: 'Bash',
        data: approvalData({
          approval_id: 'a1',
          action: 'run-bash',
          rule: 'bash-allowlist',
          tool: 'Bash',
        }),
      }),
      makeEvent({
        kind: 'approval.decision',
        target: 'Bash',
        data: approvalData({
          approval_id: 'a1',
          action: 'run-bash',
          rule: 'bash-allowlist',
          tool: 'Bash',
          decision: 'approved',
          decided_by: 'owner',
        }),
      }),
      makeEvent({ kind: 'turn.end', data: { last_assistant_message: 'Done.' } }),
    ];

    expect(ioPairs(inspectNode(events, AGENT, EMPTY_STATS))).toEqual([
      'IN you Fix the build.',
      'OUT → Shell go test ./...',
      'IN ← Shell ok · 1.4s',
      'OUT → Anthropic messages.create claude-opus-5-5 (2.4k in)',
      'IN ← Anthropic 212 out · tool_use',
      'OUT → Subagents start Explore',
      'IN ← Subagents Found it.',
      'OUT → hub held: run-bash',
      'IN ← hub approved by owner',
      'OUT → you Done.',
    ]);
  });

  it('mirrors the same events for a station', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 't1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: {
          tool: 'Bash',
          tool_use_id: 't1',
          output: 'ok',
          duration_ms: 1400,
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'approval.request',
        target: 'Bash',
        data: approvalData({
          approval_id: 'a1',
          action: 'run-bash',
          rule: 'bash-allowlist',
          tool: 'Bash',
        }),
      }),
      makeEvent({
        kind: 'approval.decision',
        target: 'Bash',
        data: approvalData({
          approval_id: 'a1',
          action: 'run-bash',
          rule: 'bash-allowlist',
          tool: 'Bash',
          decision: 'approved',
          decided_by: 'owner',
        }),
      }),
    ];

    expect(ioPairs(inspectNode(events, SHELL, EMPTY_STATS))).toEqual([
      'IN ← Claude Code · 0123 go test ./...',
      'OUT → Claude Code · 0123 ok · 1.4s',
      'IN ← Claude Code · 0123 held: run-bash',
      'OUT → Claude Code · 0123 approved by owner',
    ]);
  });

  it('prefers the failure text over the output', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: {
          tool: 'Bash',
          error: 'exit status 1',
          output: 'ignored',
          duration_ms: 1000,
          tool_use_id: 'f1',
          prompt_id: 'p1',
        },
      }),
    ];

    expect(ioPairs(inspectNode(events, AGENT, EMPTY_STATS))).toEqual([
      'IN ← Shell failed: exit status 1',
    ]);
  });

  it('summarizes string, stdout and unknown outputs', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({
        kind: 'tool.end',
        target: 'Read',
        data: { tool: 'Read', output: 'all good', tool_use_id: 'o1', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Read',
        data: {
          tool: 'Read',
          output: { stdout: 'stdout text' },
          tool_use_id: 'o2',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Read',
        data: { tool: 'Read', output: { lines: 42 }, tool_use_id: 'o3', prompt_id: 'p1' },
      }),
    ];

    expect(ioPairs(inspectNode(events, AGENT, EMPTY_STATS))).toEqual([
      'IN ← Files all good',
      'IN ← Files stdout text',
      'IN ← Files ok',
    ]);
  });

  it('prefixes hub texts with the source node title and shows gaps', () => {
    const events = [
      makeEvent({
        kind: 'tool.start',
        target: 'mcp__search__query',
        data: {
          tool: 'mcp__search__query',
          input: { query: 'release notes' },
          tool_use_id: 'h1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'model.response',
        data: {
          provider: 'anthropic',
          model: 'm',
          tokens_out: 2,
          stop_reason: 'end_turn',
        },
      }),
      makeEvent({
        kind: 'gap',
        session: null,
        data: {
          dropped: 12,
          from: '2026-11-24T13:59:55.000Z',
          to: '2026-11-24T14:00:00.000Z',
          reason: 'queue',
        },
      }),
    ];

    expect(ioPairs(inspectNode(events, HUB, EMPTY_STATS))).toEqual([
      'IN ← Claude Code · 0123 search: search.query release notes',
      'OUT → Claude Code · 0123 Anthropic: 2 out · end_turn',
      'IN outbox ~5 s of events lost',
    ]);
  });

  it('keeps the newest 100 IO items in chronological order', () => {
    const events: CrucibleEvent[] = [];
    for (let index = 0; index < 150; index += 1) {
      events.push(
        makeEvent({ kind: 'prompt', data: { prompt: `prompt ${index}`, origin: 'user' } }),
      );
    }

    const detail = inspectNode(events, AGENT, EMPTY_STATS);
    expect(detail.io).toHaveLength(100);
    expect(detail.io[0]?.text).toBe('prompt 50');
    expect(detail.io[99]?.text).toBe('prompt 149');
  });

  it('has no IO for an empty store', () => {
    expect(inspectNode([], HUB, EMPTY_STATS).io).toEqual([]);
  });
});

describe('oneLine', () => {
  it('keeps the first line and marks more lines', () => {
    expect(oneLine('hello')).toBe('hello');
    expect(oneLine('hello\nworld')).toBe('hello …');
    expect(oneLine('  spaced  ')).toBe('spaced');
    expect(oneLine('')).toBe('');
  });

  it('caps long text with an ellipsis', () => {
    expect(oneLine('abcdefghij', 5)).toBe('abcd…');
    expect(oneLine('a'.repeat(400))).toHaveLength(300);
    expect(oneLine('a'.repeat(400)).endsWith('…')).toBe(true);
  });

  it('does not interpret markup', () => {
    expect(oneLine('<b>x</b>')).toBe('<b>x</b>');
  });
});

describe('overviewStats', () => {
  const now = BASE_TIME;

  it('uses the 60 second window and reads the newest rates', () => {
    const events = [
      makeEvent({
        ts: new Date(now - 59_000).toISOString(),
        kind: 'model.response',
        data: { provider: 'anthropic', tokens_per_s: 54.2 },
      }),
      makeEvent({
        ts: new Date(now - 61_000).toISOString(),
        kind: 'model.response',
        data: { provider: 'anthropic', tokens_per_s: 99.9 },
      }),
      makeEvent({
        ts: new Date(now).toISOString(),
        kind: 'model.response',
        data: { provider: 'deepseek', tokens_per_s: 30.6 },
      }),
      makeEvent({ ts: new Date(now - 30_000).toISOString(), kind: 'model.request', data: {} }),
      makeEvent({ ts: new Date(now - 60_000).toISOString(), kind: 'model.request', data: {} }),
      makeEvent({ ts: new Date(now - 60_001).toISOString(), kind: 'model.request', data: {} }),
      makeEvent({ ts: new Date(now + 1000).toISOString(), kind: 'model.request', data: {} }),
    ];

    expect(overviewStats(events, now)).toEqual({
      anthropicTps: 54,
      deepseekTps: 31,
      modelCallsPerMin: 2,
      heldForApproval: 0,
    });
  });

  it('returns null rates when there are no responses in the window', () => {
    const events = [
      makeEvent({ ts: new Date(now - 1000).toISOString(), kind: 'model.request', data: {} }),
    ];

    expect(overviewStats(events, now)).toEqual({
      anthropicTps: null,
      deepseekTps: null,
      modelCallsPerMin: 1,
      heldForApproval: 0,
    });
  });

  it('falls back to counting responses when there are no requests', () => {
    const events = [
      makeEvent({
        ts: new Date(now - 1000).toISOString(),
        kind: 'model.response',
        data: { provider: 'anthropic', tokens_per_s: 10 },
      }),
      makeEvent({
        ts: new Date(now - 2000).toISOString(),
        kind: 'model.response',
        data: { provider: 'deepseek', tokens_per_s: 20 },
      }),
    ];

    expect(overviewStats(events, now).modelCallsPerMin).toBe(2);
  });

  it('counts held approvals that have no later decision', () => {
    const events = [
      makeEvent({
        ts: new Date(now - 5000).toISOString(),
        kind: 'approval.request',
        data: { approval_id: 'a1', action: 'run-bash', tool: 'Bash' },
      }),
      makeEvent({
        ts: new Date(now - 4000).toISOString(),
        kind: 'approval.decision',
        data: { approval_id: 'a1', decision: 'approved', tool: 'Bash' },
      }),
      makeEvent({
        ts: new Date(now - 3000).toISOString(),
        kind: 'approval.request',
        data: { approval_id: 'a2', action: 'run-bash', tool: 'Bash' },
      }),
      makeEvent({
        ts: new Date(now - 2000).toISOString(),
        session: OTHER_SESSION,
        kind: 'approval.request',
        data: { approval_id: 'a1', action: 'run-read', tool: 'Read' },
      }),
    ];

    expect(overviewStats(events, now).heldForApproval).toBe(2);
  });
});

describe('inspectNode over the mock scenario', () => {
  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('inspects every node from a full mock loop without throwing', () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE_TIME));

    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(300 + SCENARIO_DURATION_MS);
    hub.close();

    const store = new EventStore();
    for (const raw of raws) {
      store.add(raw);
    }

    const events = store.getSnapshot();
    expect(events).toHaveLength(raws.length);
    const stats = store.stats();
    const nodes = selectNodes(events);

    expect(nodes.length).toBeGreaterThan(0);
    for (const node of nodes) {
      expect(() => inspectNode(events, node, stats)).not.toThrow();
    }
  });
});
