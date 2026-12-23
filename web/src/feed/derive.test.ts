import { afterEach, describe, expect, it, vi } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { MockHub } from '../api/mock/mockHub';
import { SCENARIO_DURATION_MS } from '../api/mock/scenario';
import { parseEvent } from '../api/validate';
import { deriveFeed, filterFailures, filterFeed, type FeedRowItem } from './derive';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const BASE_TIME = Date.parse('2026-11-24T14:00:00.000Z');
const SESSION = 'cs_0123456789abcdef';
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

function firstRow(events: readonly CrucibleEvent[]): FeedRowItem {
  const feed = deriveFeed(events);
  expect(feed).toHaveLength(1);
  const item = feed[0];
  expect(item).toBeDefined();
  if (item?.kind !== 'row') {
    throw new Error('expected a row');
  }
  return item;
}

describe('deriveFeed', () => {
  it('pairs a tool.start with its tool.end', () => {
    const start = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Bash',
        input: { command: 'go test ./...' },
        tool_use_id: 't1',
        prompt_id: 'p1',
      },
    });
    const end = makeEvent({
      kind: 'tool.end',
      data: { tool: 'Bash', tool_use_id: 't1', duration_ms: 1400, prompt_id: 'p1' },
    });

    const row = firstRow([start, end]);
    expect(row.key).toBe(start.id);
    expect(row.at).toBe(start.ts);
    expect(row.session).toBe(SESSION);
    expect(row.agent).toBe('Claude Code · 0123');
    expect(row.type).toEqual({ label: 'bash', tone: 'bash' });
    expect(row.command).toBe('go test ./...');
    expect(row.route).toBe('laptop');
    expect(row.result).toEqual({ text: 'ok · 1.4s', color: 'ok' });
    expect(row.turnId).toBe('p1');
  });

  it('puts gateway model events on the hosted hook session label and nodes', () => {
    const hook = 'cs_0579c7c71a0beef0';
    const gateway = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const claudeId = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const start = makeEvent({
      kind: 'session.start',
      session: hook,
      data: {
        claude_session_id: claudeId,
        cwd: '/home/avi/repos/forge/crucible',
        model: 'claude-opus-5-5',
      },
    });
    const response = makeEvent({
      kind: 'model.response',
      session: gateway,
      source: 'gateway',
      data: {
        claude_session_id: claudeId,
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        class: 'turn',
        tokens_in: 100,
        tokens_out: 50,
        tokens_per_s: 42,
      },
    });

    const feed = deriveFeed([response, start]);
    expect(feed).toHaveLength(1);
    const row = feed[0];
    expect(row?.kind).toBe('row');
    if (row?.kind !== 'row') {
      return;
    }
    expect(row.session).toBe(hook);
    expect(row.agent).toBe('crucible · 0579');
    expect(row.nodes).toContain(`agent:${hook}`);
  });

  it('makes a row for an end with no matching start', () => {
    const end = makeEvent({
      kind: 'tool.end',
      data: {
        tool: 'Read',
        input: { file_path: '/work/example-project/main.go' },
        tool_use_id: 't2',
        duration_ms: 240,
        prompt_id: 'p1',
      },
    });

    const row = firstRow([end]);
    expect(row.key).toBe(end.id);
    expect(row.command).toBe('Read /work/example-project/main.go');
    expect(row.result).toEqual({ text: 'ok · 0.2s', color: 'ok' });
  });

  it('ignores a second start with the same tool_use_id', () => {
    const start1 = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Bash',
        input: { command: 'first' },
        tool_use_id: 't3',
        prompt_id: 'p1',
      },
    });
    const start2 = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Bash',
        input: { command: 'second' },
        tool_use_id: 't3',
        prompt_id: 'p1',
      },
    });
    const end = makeEvent({
      kind: 'tool.end',
      data: { tool: 'Bash', tool_use_id: 't3', duration_ms: 1000, prompt_id: 'p1' },
    });

    const feed = deriveFeed([start1, start2, end]);
    expect(feed).toHaveLength(1);
    const row = feed[0];
    expect(row).toBeDefined();
    if (row?.kind !== 'row') {
      return;
    }
    expect(row.key).toBe(start1.id);
    expect(row.command).toBe('first');
    expect(row.result).toEqual({ text: 'ok · 1.0s', color: 'ok' });
  });

  it('opens a new row when a completed tool is started again', () => {
    const start1 = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Bash',
        input: { command: 'first' },
        tool_use_id: 't8',
        prompt_id: 'p1',
      },
    });
    const end1 = makeEvent({
      kind: 'tool.end',
      data: { tool: 'Bash', tool_use_id: 't8', duration_ms: 500, prompt_id: 'p1' },
    });
    const start2 = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Bash',
        input: { command: 'second' },
        tool_use_id: 't8',
        prompt_id: 'p2',
      },
    });

    const feed = deriveFeed([start1, end1, start2]);
    expect(feed).toHaveLength(2);

    const newest = feed[0];
    const oldest = feed[1];
    expect(newest).toBeDefined();
    expect(oldest).toBeDefined();
    if (newest?.kind !== 'row' || oldest?.kind !== 'row') {
      return;
    }

    expect(newest.key).toBe(start2.id);
    expect(newest.command).toBe('second');
    expect(newest.result).toEqual({ text: 'running', color: 'ok' });
    expect(oldest.key).toBe(start1.id);
    expect(oldest.command).toBe('first');
    expect(oldest.result).toEqual({ text: 'ok · 0.5s', color: 'ok' });
  });

  it('marks a failed tool with the danger color and duration', () => {
    const end = makeEvent({
      kind: 'tool.end',
      data: {
        tool: 'Bash',
        error: 'exit status 1',
        duration_ms: 780,
        prompt_id: 'p1',
      },
    });

    const row = firstRow([end]);
    expect(row.result).toEqual({ text: 'failed · 0.8s', color: 'danger' });
  });

  it('marks an interrupted tool with the muted color', () => {
    const end = makeEvent({
      kind: 'tool.end',
      data: {
        tool: 'Bash',
        error: 'interrupted',
        is_interrupt: true,
        duration_ms: 780,
        prompt_id: 'p1',
      },
    });

    const row = firstRow([end]);
    expect(row.result).toEqual({ text: 'interrupted', color: 'muted' });
  });

  it('turns a running tool into interrupted when its turn is interrupted', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        data: { prompt: 'Go', origin: 'user', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'tool.start',
        data: {
          tool: 'Bash',
          input: { command: 'go build ./...' },
          tool_use_id: 't4',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'prompt',
        data: { prompt: 'Next', origin: 'user', prompt_id: 'p2' },
      }),
    ];

    const row = firstRow(events);
    expect(row.result).toEqual({ text: 'interrupted', color: 'muted' });
  });

  it('shows no result for a running tool after its session ends', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        data: { prompt: 'Go', origin: 'user', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'tool.start',
        data: {
          tool: 'Bash',
          input: { command: 'go build ./...' },
          tool_use_id: 't5',
          prompt_id: 'p1',
        },
      }),
      makeEvent({ kind: 'session.end', data: { prompt_id: 'p1' } }),
    ];

    const row = firstRow(events);
    expect(row.result).toEqual({ text: 'no result', color: 'muted' });
  });

  it('uses the implicit turn for a running tool without prompt_id', () => {
    const events = [
      makeEvent({ kind: 'prompt', data: { prompt: 'Go', origin: 'user' } }),
      makeEvent({
        kind: 'tool.start',
        data: { tool: 'Bash', input: { command: 'go build ./...' }, tool_use_id: 't9' },
      }),
      makeEvent({ kind: 'prompt', data: { prompt: 'Next', origin: 'user' } }),
    ];

    const row = firstRow(events);
    expect(row.result).toEqual({ text: 'interrupted', color: 'muted' });
    expect(row.turnId).toBeTypeOf('string');
    expect(row.turnId?.startsWith('implicit:')).toBe(true);
  });

  it('shows no result for a tool without prompt_id after its session ends', () => {
    const events = [
      makeEvent({
        kind: 'tool.start',
        data: { tool: 'Bash', input: { command: 'go build ./...' }, tool_use_id: 't10' },
      }),
      makeEvent({ kind: 'session.end', data: {} }),
    ];

    const row = firstRow(events);
    expect(row.result).toEqual({ text: 'no result', color: 'muted' });
    expect(row.turnId?.startsWith('implicit:')).toBe(true);
  });

  it('adds the subagent type to the agent text', () => {
    const start = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Grep',
        input: { pattern: 'TODO' },
        tool_use_id: 't6',
        agent_id: 'agent_demo_01',
        agent_type: 'Explore',
        prompt_id: 'p1',
      },
    });

    const row = firstRow([start]);
    expect(row.agent).toBe('Claude Code · 0123 › Explore');
    expect(row.type).toEqual({ label: 'read', tone: 'bash' });
    expect(row.command).toBe('Grep TODO');

    const noType = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Grep',
        tool_use_id: 't7',
        agent_id: 'agent_demo_02',
        prompt_id: 'p1',
      },
    });
    expect(firstRow([noType]).agent).toBe('Claude Code · 0123 › subagent');
  });

  it('renders a truncated tool event without a tool name', () => {
    const start = makeEvent({
      kind: 'tool.start',
      target: '',
      data: {
        truncated: true,
        claude_session_id: SESSION,
        hook_event_name: 'PreToolUse',
        prompt_id: 'p1',
      },
    });

    const row = firstRow([start]);
    expect(row.type).toEqual({ label: 'tool', tone: 'bash' });
    expect(row.command).toBe('(details dropped: payload too large)');
    expect(row.route).toBe('laptop');
  });

  it('pairs LLM requests and responses FIFO and formats the text', () => {
    const request1 = makeEvent({
      kind: 'model.request',
      data: {
        model: 'model-demo',
        provider: 'anthropic',
        tokens_in: 1420,
        cache_read: 1024,
        cache_write: 0,
        prompt_id: 'p1',
      },
    });
    const request2 = makeEvent({
      kind: 'model.request',
      data: { model: 'model-demo', provider: 'anthropic', tokens_in: 2000, prompt_id: 'p2' },
    });
    const response1 = makeEvent({
      kind: 'model.response',
      data: { model: 'model-demo', provider: 'anthropic', tokens_per_s: 54.2, prompt_id: 'p1' },
    });
    const response2 = makeEvent({
      kind: 'model.response',
      data: { model: 'model-demo', provider: 'anthropic', prompt_id: 'p2' },
    });

    const feed = deriveFeed([request1, request2, response1, response2]);
    expect(feed).toHaveLength(2);

    const newest = feed[0];
    const oldest = feed[1];
    expect(oldest).toBeDefined();
    expect(newest).toBeDefined();
    if (oldest === undefined || newest === undefined) {
      return;
    }
    if (oldest.kind !== 'row' || newest.kind !== 'row') {
      return;
    }

    expect(oldest.key).toBe(request1.id);
    expect(oldest.type).toEqual({ label: 'llm', tone: 'llm' });
    expect(oldest.command).toBe('messages.create model-demo (2.4k in)');
    expect(oldest.route).toBe('hub → anthropic');
    expect(oldest.result).toEqual({ text: '54 tok/s', color: 'text' });

    expect(newest.key).toBe(request2.id);
    expect(newest.command).toBe('messages.create model-demo (2.0k in)');
    expect(newest.result).toEqual({ text: 'done', color: 'text' });
  });

  it('makes an LLM row for a response with no pending request', () => {
    const response = makeEvent({
      kind: 'model.response',
      data: {
        model: 'model-demo',
        provider: 'deepseek',
        tokens_per_s: 30.6,
        prompt_id: 'p1',
      },
    });

    const row = firstRow([response]);
    expect(row.command).toBe('chat.completions model-demo');
    expect(row.route).toBe('hub → deepseek');
    expect(row.result).toEqual({ text: '31 tok/s', color: 'text' });
  });

  it('uses hub as the route when the provider is missing', () => {
    const request = makeEvent({
      kind: 'model.request',
      data: { model: 'model-demo', prompt_id: 'p1' },
    });

    const row = firstRow([request]);
    expect(row.command).toBe('chat.completions model-demo');
    expect(row.route).toBe('hub');
    expect(row.result).toEqual({ text: 'running', color: 'ok' });
  });

  it('shows an approval request and updates it with the decision', () => {
    const request = makeEvent({
      kind: 'approval.request',
      data: {
        approval_id: 'a1',
        action: 'run-bash',
        rule: 'bash-allowlist',
        tool: 'Bash',
        prompt_id: 'p1',
      },
    });
    const decision = makeEvent({
      kind: 'approval.decision',
      data: {
        approval_id: 'a1',
        decision: 'approved',
        tool: 'Bash',
        prompt_id: 'p1',
      },
    });

    const feed = deriveFeed([request, decision]);
    expect(feed).toHaveLength(1);
    const row = feed[0];
    expect(row).toBeDefined();
    if (row?.kind !== 'row') {
      return;
    }

    expect(row.key).toBe(request.id);
    expect(row.type).toEqual({ label: 'bash', tone: 'bash' });
    expect(row.command).toBe('run-bash');
    expect(row.route).toBe('laptop');
    expect(row.result).toEqual({ text: 'approved', color: 'ok' });
    expect(row.approvalKey).toBe(`${SESSION}\u0000a1`);
  });

  it('marks a denied approval', () => {
    const request = makeEvent({
      kind: 'approval.request',
      data: { approval_id: 'a2', action: 'run-bash', tool: 'Bash', prompt_id: 'p1' },
    });
    const decision = makeEvent({
      kind: 'approval.decision',
      data: { approval_id: 'a2', decision: 'denied', tool: 'Bash', prompt_id: 'p1' },
    });

    expect(firstRow([request, decision]).result).toEqual({ text: 'denied', color: 'danger' });
  });

  it('keeps approvals with the same approval_id independent per session', () => {
    const otherSession = 'cs_1111111111111111';
    const requestA = makeEvent({
      kind: 'approval.request',
      data: { approval_id: 'a4', action: 'run-bash', tool: 'Bash', prompt_id: 'p1' },
    });
    const decisionA = makeEvent({
      kind: 'approval.decision',
      data: { approval_id: 'a4', decision: 'approved', tool: 'Bash', prompt_id: 'p1' },
    });
    const requestB = makeEvent({
      kind: 'approval.request',
      session: otherSession,
      data: { approval_id: 'a4', action: 'run-bash', tool: 'Bash', prompt_id: 'p2' },
    });

    const feed = deriveFeed([requestA, decisionA, requestB]);
    expect(feed).toHaveLength(2);

    const newest = feed[0];
    const oldest = feed[1];
    expect(newest).toBeDefined();
    expect(oldest).toBeDefined();
    if (newest?.kind !== 'row' || oldest?.kind !== 'row') {
      return;
    }

    expect(oldest.key).toBe(requestA.id);
    expect(oldest.session).toBe(SESSION);
    expect(oldest.result).toEqual({ text: 'approved', color: 'ok' });
    expect(newest.key).toBe(requestB.id);
    expect(newest.session).toBe(otherSession);
    expect(newest.result).toEqual({ text: 'held · needs approval', color: 'danger' });
    expect(newest.approvalKey).toBe(`${otherSession}\u0000a4`);
  });

  it('makes a row for an approval decision with no request', () => {
    const decision = makeEvent({
      kind: 'approval.decision',
      data: {
        approval_id: 'a3',
        action: 'run-read',
        tool: 'Read',
        decision: 'denied',
        prompt_id: 'p1',
      },
    });

    const row = firstRow([decision]);
    expect(row.key).toBe(decision.id);
    expect(row.type).toEqual({ label: 'read', tone: 'bash' });
    expect(row.command).toBe('run-read');
    expect(row.result).toEqual({ text: 'denied', color: 'danger' });
    expect(row.approvalKey).toBeNull();
  });

  it('renders gap rows for minutes, seconds and dropped-only gaps', () => {
    const minutes = makeEvent({
      kind: 'gap',
      session: null,
      data: {
        dropped: 12,
        from: '2026-11-24T14:00:00.000Z',
        to: '2026-11-24T14:03:00.000Z',
        reason: 'queue',
      },
    });
    const seconds = makeEvent({
      kind: 'gap',
      session: null,
      data: { from: '2026-11-24T14:00:00.000Z', to: '2026-11-24T14:00:30.000Z' },
    });
    const dropped = makeEvent({ kind: 'gap', session: null, data: { dropped: 5 } });
    const empty = makeEvent({ kind: 'gap', session: null, data: {} });

    const feed = deriveFeed([minutes, seconds, dropped, empty]);
    expect(feed).toHaveLength(4);

    const texts = feed.map((item) => (item.kind === 'gap' ? item.text : ''));
    expect(texts).toEqual([
      'events lost',
      '5 events lost',
      '~30 s of events lost',
      '~3 min of events lost',
    ]);

    const minutesItem = feed[3];
    expect(minutesItem).toBeDefined();
    if (minutesItem?.kind === 'gap') {
      expect(minutesItem.detail).toBe('12 events · queue');
    }

    const emptyItem = feed[0];
    expect(emptyItem).toBeDefined();
    if (emptyItem?.kind === 'gap') {
      expect(emptyItem.detail).toBe('');
    }
  });

  it('renders unrecorded gap warning text for every cause', () => {
    const cases = [
      [
        'missing_token',
        'model call not recorded · crucible service on laptop needs a restart or update · ×50',
      ],
      ['invalid_token', 'model call not recorded · machine token not accepted · ×50'],
      ['revoked', 'model call not recorded · machine was revoked · ×50'],
      ['internal_token', "model call not recorded · sent with the hub's own token · ×50"],
      ['lookup_error', 'model call not recorded · hub could not check the token · ×50'],
    ] as const;

    for (const [cause, expected] of cases) {
      const warning = makeEvent({
        kind: 'gap',
        session: null,
        source: 'gateway',
        machine: 'laptop|unknown',
        data: {
          reason: 'unrecorded',
          cause,
          model: 'claude-opus-5-5',
          class: 'turn',
          request_bytes: 12345,
          count: 50,
        },
      });
      const feed = deriveFeed([warning]);
      expect(feed).toHaveLength(1);
      const item = feed[0];
      expect(item?.kind).toBe('gap');
      if (item?.kind === 'gap') {
        expect(item.text).toBe(expected);
        expect(item.warning).toBe(true);
        expect(item.detail).toBe('claude-opus-5-5 · turn · 12345 bytes');
      }
    }
  });

  it('joins an unrecorded gap onto the hook session via claude_session_id', () => {
    const hook = 'cs_0579c7c71a0beef0';
    const claudeId = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const start = makeEvent({
      kind: 'session.start',
      session: hook,
      data: { claude_session_id: claudeId, cwd: '/work/example-project' },
    });
    const warning = makeEvent({
      kind: 'gap',
      session: null,
      source: 'gateway',
      machine: 'laptop|unknown',
      data: {
        reason: 'unrecorded',
        cause: 'missing_token',
        claude_session_id: claudeId,
        count: 3,
      },
    });

    const feed = deriveFeed([start, warning]);
    expect(feed).toHaveLength(1);
    const item = feed[0];
    expect(item?.kind).toBe('gap');
    if (item?.kind !== 'gap') {
      return;
    }
    expect(item.session).toBe(hook);
    expect(item.nodes).toEqual(expect.arrayContaining([`agent:${hook}`, 'hub']));
    expect(item.agent).toBe('example-project · 0579');
    expect(filterFeed(feed, `agent:${hook}`)).toHaveLength(1);
    expect(filterFeed(feed, 'agent:cs_1111111111111111')).toHaveLength(0);
  });

  it('includes unrecorded gaps in the Failures filter', () => {
    const hook = 'cs_0579c7c71a0beef0';
    const claudeId = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const start = makeEvent({
      kind: 'session.start',
      session: hook,
      data: { claude_session_id: claudeId },
    });
    const warning = makeEvent({
      kind: 'gap',
      session: null,
      source: 'gateway',
      machine: 'laptop|unknown',
      data: {
        reason: 'unrecorded',
        cause: 'invalid_token',
        claude_session_id: claudeId,
        count: 4,
      },
    });
    const failedTool = makeEvent({
      kind: 'tool.end',
      session: hook,
      data: { tool: 'Bash', tool_use_id: 'f1', error: 'exit status 1' },
    });

    const feed = deriveFeed([start, warning, failedTool]);
    const all = filterFailures(feed, null, {}, false);
    expect(all.totalFailures).toBe(2);
    expect(all.items.map((item) => item.key)).toEqual(
      expect.arrayContaining([warning.id, failedTool.id]),
    );

    const scoped = filterFailures(feed, `agent:${hook}`, {}, false);
    expect(scoped.totalFailures).toBe(2);
  });

  it('still renders older and incomplete gap events without the new fields', () => {
    const older = makeEvent({
      kind: 'gap',
      session: null,
      data: { dropped: 5, reason: 'queue' },
    });
    const unrecorded = makeEvent({
      kind: 'gap',
      session: null,
      source: 'gateway',
      machine: 'laptop|unknown',
      data: { reason: 'unrecorded' },
    });

    const feed = deriveFeed([older, unrecorded]);
    expect(feed).toHaveLength(2);
    const olderItem = feed[1];
    const unrecordedItem = feed[0];
    expect(olderItem?.kind).toBe('gap');
    expect(unrecordedItem?.kind).toBe('gap');
    if (olderItem?.kind === 'gap') {
      expect(olderItem.text).toBe('5 events lost');
      expect(olderItem.warning).toBeUndefined();
    }
    if (unrecordedItem?.kind === 'gap') {
      expect(unrecordedItem.text).toBe('model call not recorded · cause unknown');
      expect(unrecordedItem.detail).toBe('');
    }
  });

  it('orders items newest first', () => {
    const start1 = makeEvent({
      kind: 'tool.start',
      data: { tool: 'Bash', input: { command: 'one' }, tool_use_id: 'o1', prompt_id: 'p1' },
    });
    const end1 = makeEvent({
      kind: 'tool.end',
      data: { tool: 'Bash', tool_use_id: 'o1', prompt_id: 'p1' },
    });
    const start2 = makeEvent({
      kind: 'tool.start',
      data: { tool: 'Bash', input: { command: 'two' }, tool_use_id: 'o2', prompt_id: 'p1' },
    });
    const end2 = makeEvent({
      kind: 'tool.end',
      data: { tool: 'Bash', tool_use_id: 'o2', prompt_id: 'p1' },
    });
    const gap = makeEvent({ kind: 'gap', session: null, data: { dropped: 1 } });

    const feed = deriveFeed([start1, end1, start2, end2, gap]);
    expect(feed.map((item) => item.key)).toEqual([gap.id, start2.id, start1.id]);
  });

  it('ignores internal subagent.end without changing a row', () => {
    const start = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Bash',
        input: { command: 'go test ./...' },
        tool_use_id: 'i1',
        prompt_id: 'p1',
      },
    });
    const internal = makeEvent({
      kind: 'subagent.end',
      data: { internal: true, agent_id: 'agent_internal_01', prompt_id: 'p1' },
    });
    const end = makeEvent({
      kind: 'tool.end',
      data: { tool: 'Bash', tool_use_id: 'i1', duration_ms: 500, prompt_id: 'p1' },
    });

    const feed = deriveFeed([start, internal, end]);
    expect(feed).toHaveLength(1);
    const row = feed[0];
    expect(row).toBeDefined();
    if (row?.kind !== 'row') {
      return;
    }
    expect(row.result).toEqual({ text: 'ok · 0.5s', color: 'ok' });

    const stillRunning = firstRow([start, internal]);
    expect(stillRunning.result).toEqual({ text: 'running', color: 'ok' });
  });

  it('makes no rows for prompts, session events, subagents and other kinds', () => {
    const events = [
      makeEvent({ kind: 'prompt', data: { prompt_id: 'p1', origin: 'user', prompt: 'Hi' } }),
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({ kind: 'session.end', data: { prompt_id: 'p1' } }),
      makeEvent({ kind: 'turn.end', data: { prompt_id: 'p1' } }),
      makeEvent({ kind: 'context', data: { prompt_id: 'p1' } }),
      makeEvent({ kind: 'metric', data: { host: 'laptop', name: 'cpu', value: 1, unit: '%' } }),
      makeEvent({ kind: 'tool.intent', data: { prompt_id: 'p1', tool: 'Bash' } }),
      makeEvent({ kind: 'subagent.start', data: { prompt_id: 'p1' } }),
      makeEvent({ kind: 'subagent.end', data: { prompt_id: 'p1' } }),
    ];

    expect(deriveFeed(events)).toHaveLength(0);
  });

  it('derives a full mock loop with the expected row types', () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));

    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(300 + SCENARIO_DURATION_MS);
    hub.close();

    const events: CrucibleEvent[] = [];
    for (const raw of raws) {
      const result = parseEvent(raw);
      if (result.ok) {
        events.push(result.event);
      }
    }
    expect(events).toHaveLength(raws.length);

    const feed = deriveFeed(events);
    const labels = feed
      .filter((item): item is FeedRowItem => item.kind === 'row')
      .map((item) => item.type.label);

    expect(labels).toEqual(expect.arrayContaining(['bash', 'edit', 'read', 'task', 'mcp', 'llm']));
    expect(feed.some((item) => item.kind === 'gap')).toBe(true);
    expect(feed.some((item) => item.kind === 'row' && item.result.text.startsWith('failed'))).toBe(
      true,
    );
    expect(feed.some((item) => item.kind === 'row' && item.result.text === 'interrupted')).toBe(
      true,
    );
  });

  it('derives two full mock loops without collapsing repeated ids', () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));

    const hub = new MockHub({ loop: true });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(300 + 2 * SCENARIO_DURATION_MS + 1500);
    hub.close();

    const events: CrucibleEvent[] = [];
    for (const raw of raws) {
      const result = parseEvent(raw);
      if (result.ok) {
        events.push(result.event);
      }
    }
    expect(events).toHaveLength(raws.length);

    const feed = deriveFeed(events);
    const rows = feed.filter((item): item is FeedRowItem => item.kind === 'row');

    const childRows = rows.filter((row) => row.command === 'go run ./cmd/check');
    expect(childRows).toHaveLength(2);
    for (const row of childRows) {
      expect(row.result.color).toBe('ok');
      expect(row.result.text.startsWith('ok')).toBe(true);
    }

    const approvalRows = rows.filter((row) => row.command === 'run-bash');
    expect(approvalRows).toHaveLength(2);
    for (const row of approvalRows) {
      expect(row.result).toEqual({ text: 'approved', color: 'ok' });
    }
  });

  it('derives 5000 events without error', () => {
    const events: CrucibleEvent[] = [];
    for (let index = 0; index < 5000; index += 1) {
      const pair = Math.floor(index / 2);
      events.push(
        makeEvent({
          kind: index % 2 === 0 ? 'tool.start' : 'tool.end',
          data: {
            tool: 'Bash',
            input: { command: 'go test ./...' },
            tool_use_id: `t${pair}`,
            prompt_id: `p${pair}`,
          },
        }),
      );
    }

    expect(() => deriveFeed(events)).not.toThrow();
  });

  it('puts the node keys of a paired start and end on the row', () => {
    const start = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Bash',
        input: { command: 'go test ./...' },
        tool_use_id: 'n1',
        prompt_id: 'p1',
      },
    });
    const end = makeEvent({
      kind: 'tool.end',
      data: { tool: 'Bash', tool_use_id: 'n1', duration_ms: 1400, prompt_id: 'p1' },
    });

    const row = firstRow([start, end]);
    expect(row.nodes).toContain(`agent:${SESSION}`);
    expect(row.nodes).toContain(`station:${SESSION}:shell`);
  });

  it('adds the nodes of both events to a paired LLM row', () => {
    const request = makeEvent({
      kind: 'model.request',
      data: { provider: 'anthropic', model: 'model-demo', tokens_in: 10, prompt_id: 'p1' },
    });
    const response = makeEvent({
      kind: 'model.response',
      data: { provider: 'anthropic', model: 'model-demo', tokens_per_s: 10, prompt_id: 'p1' },
    });

    const row = firstRow([request, response]);
    expect(row.nodes).toEqual(
      expect.arrayContaining([`agent:${SESSION}`, 'model:anthropic', 'hub']),
    );
  });

  it('filters by agent, station, MCP, model and hub while keeping gaps', () => {
    const events = [
      makeEvent({ kind: 'session.start', data: {} }),
      makeEvent({
        kind: 'tool.start',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 'f1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'tool.end',
        data: { tool: 'Bash', tool_use_id: 'f1', duration_ms: 100, prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'tool.start',
        data: {
          tool: 'mcp__search__query',
          input: { query: 'release notes' },
          tool_use_id: 'f2',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'tool.end',
        data: { tool: 'mcp__search__query', tool_use_id: 'f2', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'model.request',
        data: { provider: 'anthropic', model: 'model-demo', tokens_in: 10, prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'model.response',
        data: { provider: 'anthropic', model: 'model-demo', tokens_per_s: 10, prompt_id: 'p1' },
      }),
      makeEvent({ kind: 'gap', session: null, data: { dropped: 3 } }),
    ];

    const feed = deriveFeed(events);
    const commands = (key: string): readonly string[] =>
      filterFeed(feed, key).map((item) => (item.kind === 'gap' ? 'gap' : item.command));

    expect(commands(`agent:${SESSION}`)).toEqual([
      'gap',
      'messages.create model-demo (10 in)',
      'search.query release notes',
      'go test ./...',
    ]);
    expect(commands(`station:${SESSION}:shell`)).toEqual(['gap', 'go test ./...']);
    expect(commands('mcp:search')).toEqual(['gap', 'search.query release notes']);
    expect(commands('model:anthropic')).toEqual(['gap', 'messages.create model-demo (10 in)']);
    expect(commands('hub')).toEqual([
      'gap',
      'messages.create model-demo (10 in)',
      'search.query release notes',
    ]);
    expect(commands('mcp:missing')).toEqual(['gap']);
  });

  it('returns the same items when the filter key is null', () => {
    const start = makeEvent({
      kind: 'tool.start',
      data: {
        tool: 'Bash',
        input: { command: 'go test ./...' },
        tool_use_id: 'n2',
        prompt_id: 'p1',
      },
    });

    const feed = deriveFeed([start]);
    expect(filterFeed(feed, null)).toBe(feed);
  });
});

afterEach(() => {
  vi.clearAllTimers();
  vi.useRealTimers();
});
