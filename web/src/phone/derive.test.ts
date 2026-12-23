import { beforeEach, describe, expect, it } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import { OFFLINE_AFTER_MS } from '../hardware/derive';
import { SessionAggregateStore } from '../state/sessionAggregates';
import {
  deriveAgents,
  deriveAgentsFromAggregates,
  deriveContext,
  deriveMachineSummary,
  deriveModelCards,
  deriveOfflineAgents,
  derivePendingApprovals,
  derivePhoneMachines,
  deriveSessionRows,
  deriveTranscript,
  firstPrompt,
  formatToolOutput,
  lastAssistantMessage,
  lastEventTime,
  modelTotals,
  PHONE_WARM_C,
  sessionHeader,
  toolArgument,
  type AgentCard,
  type SessionRow,
} from './derive';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const CHILD = 'cc_00000000-0000-4000-8000-000000000001';
const OTHER = 'cs_bbbbbbbbbbbbbbbb';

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

function ts(offsetMs: number): string {
  return new Date(BASE + offsetMs).toISOString();
}

function makeEvent(overrides: Readonly<Record<string, unknown>>): CrucibleEvent {
  const index = nextIndex;
  nextIndex += 1;
  const result = parseEvent({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: ts(index * 1000),
    machine: 'laptop',
    session: ROOT,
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

function sessionStart(
  session: string,
  options: {
    readonly machine?: string;
    readonly model?: string;
    readonly parent?: string | null;
    readonly ts?: string;
    readonly harness?: string;
  } = {},
): CrucibleEvent {
  const data: Record<string, unknown> = {
    claude_session_id: session,
    cwd: '/work/example-project',
  };
  if (options.model !== undefined) {
    data.model = options.model;
  }
  return makeEvent({
    kind: 'session.start',
    session,
    parent_session: options.parent ?? null,
    machine: options.machine ?? 'laptop',
    harness: options.harness ?? 'claude-code',
    data,
    ...(options.ts === undefined ? {} : { ts: options.ts }),
  });
}

function sessionEnd(session: string, offsetMs: number, parent?: string): CrucibleEvent {
  return makeEvent({
    kind: 'session.end',
    session,
    parent_session: parent ?? null,
    ts: ts(offsetMs),
    data: { claude_session_id: session },
  });
}

function prompt(session: string, text: string, offsetMs: number, origin = 'user'): CrucibleEvent {
  return makeEvent({
    kind: 'prompt',
    session,
    ts: ts(offsetMs),
    data: { prompt: text, origin, prompt_id: 'p1' },
  });
}

function turnEnd(session: string, message: string | undefined, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'turn.end',
    session,
    ts: ts(offsetMs),
    data: {
      prompt_id: 'p1',
      ...(message === undefined ? {} : { last_assistant_message: message }),
    },
  });
}

function toolStart(
  session: string,
  tool: string,
  input: unknown,
  toolUseId: string,
  offsetMs: number,
): CrucibleEvent {
  return makeEvent({
    kind: 'tool.start',
    session,
    target: tool,
    ts: ts(offsetMs),
    data: { tool, input, tool_use_id: toolUseId, prompt_id: 'p1' },
  });
}

function toolEnd(
  session: string,
  tool: string,
  toolUseId: string,
  offsetMs: number,
  extra: Readonly<Record<string, unknown>> = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'tool.end',
    session,
    target: tool,
    ts: ts(offsetMs),
    data: { tool, tool_use_id: toolUseId, prompt_id: 'p1', ...extra },
  });
}

function modelResponse(
  session: string,
  options: {
    readonly provider?: 'anthropic' | 'deepseek';
    readonly model?: string;
    readonly modelClass?: string | null;
    readonly tokensIn?: number;
    readonly tokensOut?: number;
    readonly tokensPerS?: number;
    readonly contextTokens?: number;
    readonly contextWindow?: number;
    readonly offsetMs?: number;
  } = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'model.response',
    session,
    ts: ts(options.offsetMs ?? 2000),
    data: {
      model: options.model ?? 'claude-opus-5-5',
      provider: options.provider ?? 'anthropic',
      ...(options.modelClass === null ? {} : { class: options.modelClass ?? 'turn' }),
      tokens_in: options.tokensIn ?? 0,
      tokens_out: options.tokensOut ?? 0,
      cache_write: 0,
      cache_read: 0,
      thinking: 0,
      context_tokens: options.contextTokens ?? 0,
      context_window: options.contextWindow ?? 0,
      ttft_ms: 100,
      tokens_per_s: options.tokensPerS ?? 0,
      stop_reason: 'end_turn',
    },
  });
}

function modelRequest(session: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'model.request',
    session,
    ts: ts(offsetMs),
    data: {
      model: 'claude-opus-5-5',
      provider: 'anthropic',
      class: 'turn',
      tokens_in: 100,
      tokens_out: 0,
      context_tokens: 0,
      context_window: 0,
      tokens_per_s: 0,
    },
  });
}

function contextEvent(
  session: string,
  tokensUsed: number,
  window: number,
  offsetMs: number,
): CrucibleEvent {
  return makeEvent({
    kind: 'context',
    session,
    ts: ts(offsetMs),
    data: { tokens_used: tokensUsed, window },
  });
}

function approvalRequest(
  session: string,
  approvalId: string,
  action: string,
  offsetMs: number,
): CrucibleEvent {
  return makeEvent({
    kind: 'approval.request',
    session,
    ts: ts(offsetMs),
    target: 'Bash',
    data: { approval_id: approvalId, action, rule: 'bash', tool: 'Bash' },
  });
}

function approvalDecision(session: string, approvalId: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'approval.decision',
    session,
    ts: ts(offsetMs),
    target: 'Bash',
    data: { approval_id: approvalId, decision: 'approved', tool: 'Bash' },
  });
}

function metric(
  host: string,
  name: string,
  value: number,
  unit: string,
  offsetMs = 0,
): CrucibleEvent {
  return makeEvent({
    kind: 'metric',
    machine: host,
    session: ROOT,
    ts: ts(offsetMs),
    data: { host, name, value, unit },
  });
}

function agentFor(agents: readonly AgentCard[], session: string): AgentCard {
  const agent = agents.find((entry) => entry.session === session);
  if (agent === undefined) {
    throw new Error(`missing agent ${session}`);
  }
  return agent;
}

function rowFor(rows: readonly SessionRow[], id: string): SessionRow {
  const row = rows.find((entry) => entry.id === id);
  if (row === undefined) {
    throw new Error(`missing row ${id}`);
  }
  return row;
}

beforeEach(() => {
  nextIndex = 0;
});

describe('derivePendingApprovals', () => {
  it('counts requests that have no matching decision', () => {
    const events = [
      approvalRequest(ROOT, 'a1', 'push-to-github', 0),
      approvalRequest(OTHER, 'a2', 'run-bash', 1000),
      approvalDecision(ROOT, 'a1', 2000),
    ];

    const summary = derivePendingApprovals(events);
    expect(summary.count).toBe(1);
    expect(summary.first?.session).toBe(OTHER);
    expect(summary.first?.summary).toBe('Claude Code · bbbb wants to run-bash');
  });

  it('returns an empty summary when there are no approvals', () => {
    expect(derivePendingApprovals([])).toEqual({ count: 0, first: null });
  });

  it('keeps a request whose decision has no id', () => {
    const events = [
      approvalRequest(ROOT, 'a3', 'push', 0),
      makeEvent({
        kind: 'approval.decision',
        session: ROOT,
        data: { decision: 'approved', tool: 'Bash' },
      }),
    ];
    expect(derivePendingApprovals(events).count).toBe(1);
  });
});

describe('deriveContext', () => {
  it('uses the latest context or model reading', () => {
    const events = [
      contextEvent(ROOT, 50, 100, 0),
      contextEvent(ROOT, 62, 100, 1000),
      modelResponse(ROOT, { contextTokens: 70, contextWindow: 100, offsetMs: 2000 }),
    ];

    expect(deriveContext(events, ROOT)).toEqual({
      percent: 70,
      tokensUsed: 70,
      window: 100,
    });
  });

  it('returns nulls when there is no usable reading', () => {
    expect(deriveContext([contextEvent(ROOT, 10, 0, 0)], ROOT)).toEqual({
      percent: null,
      tokensUsed: null,
      window: null,
    });
  });

  it('uses context only from context events and turn model responses', () => {
    const events = [
      modelResponse(ROOT, {
        contextTokens: 860000,
        contextWindow: 1000000,
        offsetMs: 1000,
      }),
      modelResponse(ROOT, {
        model: 'claude-haiku-5-5',
        modelClass: 'title',
        contextTokens: 40000,
        contextWindow: 200000,
        offsetMs: 2000,
      }),
      modelResponse(ROOT, {
        model: 'claude-haiku-5-5',
        modelClass: 'other',
        contextTokens: 1500,
        contextWindow: 200000,
        offsetMs: 3000,
      }),
      makeEvent({
        kind: 'model.request',
        session: ROOT,
        ts: ts(4000),
        data: {
          model: 'claude-haiku-5-5',
          provider: 'anthropic',
          class: 'turn',
          context_tokens: 100,
          context_window: 100,
        },
      }),
    ];

    expect(deriveContext(events, ROOT)).toEqual({
      percent: 86,
      tokensUsed: 860000,
      window: 1000000,
    });
  });

  it('treats a model response without a class field as turn', () => {
    const events = [
      modelResponse(ROOT, {
        modelClass: 'other',
        model: 'claude-haiku-5-5',
        contextTokens: 1500,
        contextWindow: 200000,
        offsetMs: 1000,
      }),
      modelResponse(ROOT, {
        modelClass: null,
        model: 'claude-opus-5-5',
        contextTokens: 860000,
        contextWindow: 1000000,
        offsetMs: 2000,
      }),
      modelResponse(ROOT, {
        modelClass: 'title',
        model: 'claude-haiku-5-5',
        contextTokens: 40000,
        contextWindow: 200000,
        offsetMs: 3000,
      }),
    ];

    expect(deriveContext(events, ROOT)).toEqual({
      percent: 86,
      tokensUsed: 860000,
      window: 1000000,
    });
  });
});

describe('deriveAgents', () => {
  it('derives one agent with gateway context for a hosted hook session', () => {
    const hook = 'cs_0579c7c71a0beef0';
    const gateway = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const claudeId = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const hookStart = makeEvent({
      kind: 'session.start',
      session: hook,
      ts: ts(0),
      data: {
        claude_session_id: claudeId,
        cwd: '/work/crucible',
        model: 'claude-opus-5-5',
      },
    });
    const gatewayResponse = makeEvent({
      kind: 'model.response',
      session: gateway,
      source: 'gateway',
      ts: ts(1000),
      data: {
        claude_session_id: claudeId,
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        class: 'turn',
        tokens_in: 100,
        tokens_out: 50,
        context_tokens: 780076,
        context_window: 1000000,
        tokens_per_s: 50,
      },
    });

    for (const events of [
      [hookStart, gatewayResponse],
      [gatewayResponse, hookStart],
    ]) {
      const agents = deriveAgents(events, BASE + 2000);
      expect(agents).toHaveLength(1);
      expect(agents[0]?.session).toBe(hook);
      expect(agents[0]?.name).toBe('crucible · 0579');
      expect(agents[0]?.percent).toBe(78);

      const rows = deriveSessionRows(events, BASE + 2000);
      expect(rows.running).toHaveLength(1);
      expect(rows.running[0]?.id).toBe(hook);
      expect(deriveContext(events, hook).percent).toBe(78);
      expect(deriveTranscript(events, hook, BASE + 2000, true).items).toHaveLength(0);
    }
  });

  it('derives root and child cards with model kind, context, work and tok/s', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      contextEvent(ROOT, 62, 100, 1000),
      modelResponse(ROOT, {
        provider: 'anthropic',
        tokensPerS: 84,
        contextTokens: 62,
        contextWindow: 100,
        offsetMs: 2000,
      }),
      toolStart(ROOT, 'Bash', { command: 'go test ./...' }, 't1', 3000),
      sessionStart(CHILD, {
        parent: ROOT,
        model: 'deepseek-v3',
        ts: ts(4000),
      }),
      contextEvent(CHILD, 18, 100, 5000),
    ];

    const agents = deriveAgents(events, BASE + 6000);
    expect(agents).toHaveLength(2);

    const root = agentFor(agents, ROOT);
    expect(root).toMatchObject({
      name: 'example-project · aaaa',
      harnessName: 'Claude Code',
      percent: 62,
      dot: 'var(--kind-cloud)',
      doing: 'Running go test ./...',
      meta: 'claude-opus-5-5 · laptop · 84 tok/s',
      child: false,
      parentSession: null,
      parentName: null,
      machine: 'laptop',
      model: 'claude-opus-5-5',
      provider: 'anthropic',
      tps: 84,
    });

    const child = agentFor(agents, CHILD);
    expect(child).toMatchObject({
      name: 'example-project · 0000',
      percent: 18,
      dot: 'var(--kind-spark)',
      doing: '↳ Idle',
      meta: 'deepseek-v3 · from example-project · aaaa · 0 tok/s',
      child: true,
      parentSession: ROOT,
      parentName: 'example-project · aaaa',
      machine: 'laptop',
      model: 'deepseek-v3',
      provider: 'deepseek',
      tps: 0,
    });
  });

  it('marks a waiting agent and pauses its tok/s', () => {
    const events = [
      sessionStart(ROOT, { model: 'deepseek-v3' }),
      modelResponse(ROOT, { provider: 'deepseek', tokensPerS: 40, offsetMs: 1000 }),
      approvalRequest(ROOT, 'a1', 'push-to-github', 2000),
    ];

    const agent = agentFor(deriveAgents(events, BASE + 3000), ROOT);
    expect(agent.doing).toBe('Waiting for your approval');
    expect(agent.meta).toBe('deepseek-v3 · laptop · paused');
    expect(agent.tps).toBe(0);
  });

  it('labels repeated sessions with their folder and short id', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      sessionStart(OTHER, { model: 'claude-opus-5-5', ts: ts(1000) }),
    ];

    const agents = deriveAgents(events, BASE + 2000);
    expect(agents.map((agent) => agent.name)).toEqual([
      'example-project · aaaa',
      'example-project · bbbb',
    ]);
  });

  it('ignores sessions that have ended', () => {
    const events = [sessionStart(ROOT), sessionEnd(ROOT, 1000)];
    expect(deriveAgents(events, BASE + 2000)).toHaveLength(0);
  });

  it('falls back to the model name for the provider', () => {
    const events = [sessionStart(ROOT, { model: 'claude-sonnet-5' })];
    const agent = agentFor(deriveAgents(events, BASE), ROOT);
    expect(agent.provider).toBe('anthropic');
    expect(agent.dot).toBe('var(--kind-cloud)');
  });

  it('leaves the context percentage unknown without a context window', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      modelResponse(ROOT, {
        provider: 'anthropic',
        tokensPerS: 42,
        contextTokens: 1200,
        contextWindow: 0,
        offsetMs: 1000,
      }),
    ];
    const agent = agentFor(deriveAgents(events, BASE + 2000), ROOT);
    expect(agent.percent).toBeNull();
  });

  it('derives agents from an existing session aggregate snapshot', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      contextEvent(ROOT, 25, 100, 1000),
    ];
    const store = new SessionAggregateStore();
    for (const event of events) {
      store.add(event);
    }
    const snapshot = store.snapshot(BASE + 2000);
    const agent = agentFor(deriveAgentsFromAggregates(snapshot, events, BASE + 2000), ROOT);
    expect(agent.percent).toBe(25);
  });

  it('shows main-turn context and model for an agent when side calls follow', () => {
    const events = [
      sessionStart(ROOT),
      modelResponse(ROOT, {
        model: 'claude-opus-5-5',
        contextTokens: 860000,
        contextWindow: 1000000,
        tokensIn: 100,
        tokensOut: 50,
        offsetMs: 1000,
      }),
      modelResponse(ROOT, {
        model: 'claude-haiku-5-5',
        modelClass: 'title',
        contextTokens: 40000,
        contextWindow: 200000,
        tokensIn: 20,
        tokensOut: 0,
        offsetMs: 2000,
      }),
      modelResponse(ROOT, {
        model: 'claude-haiku-5-5',
        modelClass: 'other',
        contextTokens: 1500,
        contextWindow: 200000,
        tokensIn: 10,
        tokensOut: 5,
        offsetMs: 3000,
      }),
    ];

    const agent = agentFor(deriveAgents(events, BASE + 4000), ROOT);
    expect(agent.percent).toBe(86);
    expect(agent.model).toBe('claude-opus-5-5');

    const row = rowFor(deriveSessionRows(events, BASE + 4000).running, ROOT);
    expect(row.model).toBe('claude-opus-5-5');
    expect(row.stats).toBe('1 turn · 185 tokens · 86% context');
  });
});

describe('modelTotals', () => {
  it('sums tok/s by provider', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      modelResponse(ROOT, { provider: 'anthropic', tokensPerS: 84, offsetMs: 1000 }),
      toolStart(ROOT, 'Bash', { command: 'go test ./...' }, 't1', 1500),
      sessionStart(CHILD, { parent: ROOT, model: 'deepseek-v3', ts: ts(2000) }),
      modelResponse(CHILD, { provider: 'deepseek', tokensPerS: 41, offsetMs: 3000 }),
      toolStart(CHILD, 'Bash', { command: 'write docs' }, 'c1', 3500),
    ];
    const totals = modelTotals(deriveAgents(events, BASE + 4000));
    expect(totals).toEqual({ anthropic: 84, deepseek: 41 });
  });
});

describe('deriveModelCards', () => {
  function snapshotFor(events: readonly CrucibleEvent[]) {
    const store = new SessionAggregateStore();
    for (const event of events) {
      store.add(event);
    }
    return store.snapshot(BASE + 5000);
  }

  it('lists only providers seen, with Anthropic first and the rest alphabetical', () => {
    const events = [
      sessionStart(ROOT, { model: 'deepseek-v3' }),
      modelResponse(ROOT, {
        provider: 'deepseek',
        model: 'deepseek-v3',
        tokensPerS: 41,
        offsetMs: 1000,
      }),
      modelResponse(ROOT, {
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        tokensPerS: 84,
        offsetMs: 2000,
      }),
    ];
    const cards = deriveModelCards(snapshotFor(events), BASE + 5000);
    expect(cards.map((card) => card.provider)).toEqual(['anthropic', 'deepseek']);
    expect(cards.map((card) => card.label)).toEqual(['Anthropic', 'DeepSeek · Sparks']);
    expect(cards.map((card) => card.tps)).toEqual([84, 41]);
  });

  it('returns no cards when there has been no model traffic', () => {
    const events = [sessionStart(ROOT, { model: 'claude-opus-5-5' })];
    expect(deriveModelCards(snapshotFor(events), BASE + 5000)).toEqual([]);
  });

  it('leaves tok/s unknown when a provider reports no rate', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(1000),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 20,
        },
      }),
    ];
    const cards = deriveModelCards(snapshotFor(events), BASE + 5000);
    expect(cards).toHaveLength(1);
    expect(cards[0]?.tps).toBeNull();
  });
});

describe('deriveMachineSummary', () => {
  it('colours dots by state and reports the hottest warm machine', () => {
    const events = [
      metric('laptop', 'temperature_c', 61, '°C'),
      metric('spark-01', 'temperature_c', 76, '°C'),
      metric('spark-02', 'temperature_c', 82, '°C'),
      metric('hub', 'cpu_percent', 12, '%'),
      makeEvent({ machine: 'desktop', kind: 'prompt' }),
    ];

    const summary = deriveMachineSummary(events, BASE + 1000);
    expect(summary.dots.map((dot) => dot.host)).toEqual([
      'desktop',
      'hub',
      'laptop',
      'spark-01',
      'spark-02',
    ]);
    expect(summary.dots.find((dot) => dot.host === 'desktop')?.color).toBe('var(--text-muted)');
    expect(summary.dots.find((dot) => dot.host === 'laptop')?.color).toBe('var(--ok)');
    expect(summary.dots.find((dot) => dot.host === 'spark-01')?.color).toBe('var(--warn)');
    expect(summary.dots.find((dot) => dot.host === 'spark-02')?.color).toBe('var(--danger)');
    expect(summary.warning).toBe('spark-02 hot');
  });

  it('ignores offline machines for the warning', () => {
    const events = [metric('spark-01', 'temperature_c', 76, '°C')];
    const summary = deriveMachineSummary(events, BASE + OFFLINE_AFTER_MS + 1);
    expect(summary.dots[0]?.color).toBe('var(--text-muted)');
    expect(summary.warning).toBeNull();
  });
});

describe('derivePhoneMachines', () => {
  it('applies the phone temperature thresholds and derives the client note', () => {
    const events = [
      metric('laptop', 'cpu_percent', 30, '%'),
      metric('laptop', 'memory_gb', 12, 'GB'),
      metric('laptop', 'gpu_percent', 4, '%'),
      metric('laptop', 'temperature_c', PHONE_WARM_C, '°C'),
      metric('laptop', 'power_w', 38, 'W'),
      metric('spark-01', 'cpu_percent', 20, '%'),
      metric('spark-01', 'memory_gb', 40, 'GB'),
      metric('spark-01', 'gpu_percent', 60, '%'),
      metric('spark-01', 'temperature_c', 82, '°C'),
      metric('spark-01', 'power_w', 90, 'W'),
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      sessionStart(CHILD, { parent: ROOT, ts: ts(1000) }),
    ];

    const { machines, hottest } = derivePhoneMachines(events, BASE + 2000);
    const laptop = machines.find((machine) => machine.host === 'laptop');
    const spark = machines.find((machine) => machine.host === 'spark-01');
    expect(laptop).toBeDefined();
    expect(spark).toBeDefined();
    if (laptop === undefined || spark === undefined) {
      return;
    }

    expect(laptop.temperatureTone).toBe('warm');
    expect(laptop.temperatureText).toBe('74°C');
    expect(laptop.note).toBe('2 sessions · 1 delegated job');
    expect(laptop.bars.map((bar) => bar.label)).toEqual(['CPU', 'RAM', 'GPU']);

    expect(spark.temperatureTone).toBe('hot');
    expect(spark.temperatureText).toBe('82°C');
    expect(spark.note).toBeNull();
    expect(hottest?.host).toBe('spark-01');
  });
});

describe('deriveSessionRows', () => {
  it('derives a running row with title, summary, stats and state', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      prompt(ROOT, 'Fix the build', 1000),
      modelResponse(ROOT, {
        tokensIn: 100,
        tokensOut: 50,
        contextTokens: 62,
        contextWindow: 100,
        offsetMs: 2000,
      }),
      turnEnd(ROOT, 'The build is clean.', 3000),
    ];

    const rows = deriveSessionRows(events, BASE + 4000);
    expect(rows.past).toHaveLength(0);
    expect(rows.running).toHaveLength(1);
    const row = rowFor(rows.running, ROOT);
    expect(row).toMatchObject({
      badge: 'CC',
      badgeTone: 'claude',
      title: 'Fix the build',
      where: 'laptop · /work/example-project',
      state: 'running',
      stateTone: 'ok',
      summary: 'The build is clean.',
      active: true,
      machine: 'laptop',
      cwd: '/work/example-project',
      model: 'claude-opus-5-5',
      harness: 'claude-code',
      label: 'example-project · aaaa',
    });
    expect(row.stats).toBe('1 turn · 150 tokens · 62% context');
  });

  it('derives a waiting row for a pending approval', () => {
    const events = [sessionStart(ROOT), approvalRequest(ROOT, 'a1', 'push', 1000)];
    const row = rowFor(deriveSessionRows(events, BASE + 2000).running, ROOT);
    expect(row.state).toBe('waiting');
    expect(row.stateTone).toBe('danger');
  });

  it('derives past rows with an ended time, badge and state', () => {
    const events = [
      sessionStart(OTHER, { harness: 'hermes', model: 'deepseek-v3' }),
      prompt(OTHER, 'Bump vLLM', 1000),
      turnEnd(OTHER, 'Done.', 2000),
      sessionEnd(OTHER, 60_000),
    ];
    const rows = deriveSessionRows(events, BASE + 61_000);
    expect(rows.running).toHaveLength(0);
    const row = rowFor(rows.past, OTHER);
    expect(row.badge).toBe('HE');
    expect(row.badgeTone).toBe('hermes');
    expect(row.title).toBe('Bump vLLM');
    expect(row.state).toBe('14:01');
    expect(row.stateTone).toBe('muted');
    expect(row.active).toBe(false);
  });

  it('marks a past session offline when its machine stopped reporting', () => {
    const events = [
      metric('laptop', 'cpu_percent', 10, '%', 0),
      sessionStart(ROOT, { ts: ts(1000) }),
      sessionEnd(ROOT, 2000),
    ];
    const rows = deriveSessionRows(events, BASE + OFFLINE_AFTER_MS + 1);
    const row = rowFor(rows.past, ROOT);
    expect(row.state).toBe('offline');
    expect(row.stateTone).toBe('warn');
  });
});

describe('deriveTranscript', () => {
  it('builds prompts, assistant text, paired tools and the running line', () => {
    const events = [
      prompt(ROOT, 'Add a collector endpoint', 0),
      toolStart(ROOT, 'Bash', { command: 'pytest tests/test_events.py -q' }, 't1', 1000),
      modelResponse(ROOT, { tokensPerS: 84, offsetMs: 1500 }),
      toolEnd(ROOT, 'Bash', 't1', 2000, { output: { stdout: '14 passed' } }),
      turnEnd(ROOT, 'The collector accepts spans.', 3000),
      toolStart(ROOT, 'Read', { file_path: 'src/collector/api.py' }, 't2', 4000),
    ];

    const transcript = deriveTranscript(events, ROOT, BASE + 5000, true);
    expect(transcript.items.map((item) => item.kind)).toEqual([
      'prompt',
      'tool',
      'assistant',
      'tool',
    ]);

    const firstTool = transcript.items[1];
    expect(firstTool).toBeDefined();
    if (firstTool?.kind !== 'tool') {
      return;
    }
    expect(firstTool.tool).toBe('Bash');
    expect(firstTool.arg).toBe('pytest tests/test_events.py -q');
    expect(firstTool.status).toBe('ok');
    expect(firstTool.output).toContain('14 passed');

    expect(transcript.running).toEqual({
      text: 'Running Read src/collector/api.py · 84 tok/s',
      tone: 'warn',
    });
  });

  it('marks a failed tool and falls back to the error text', () => {
    const events = [
      toolStart(ROOT, 'Bash', { command: 'go vet ./...' }, 't3', 0),
      toolEnd(ROOT, 'Bash', 't3', 1000, { error: 'exit status 1' }),
    ];

    const transcript = deriveTranscript(events, ROOT, BASE + 2000, true);
    const item = transcript.items[0];
    expect(item).toBeDefined();
    if (item?.kind !== 'tool') {
      return;
    }
    expect(item.status).toBe('error');
    expect(item.output).toBe('exit status 1');
    expect(transcript.running).toBeNull();
  });

  it('adds a delegated card for a child session', () => {
    const conversation = 'cc_11111111-1111-4111-8111-111111111111';
    const events = [
      sessionStart(ROOT),
      sessionStart(conversation, { parent: ROOT, ts: ts(500) }),
      prompt(conversation, 'Start the check.', 600),
      turnEnd(conversation, 'Started.', 700),
      sessionStart(CHILD, { parent: conversation, ts: ts(1000) }),
      prompt(CHILD, 'Run the child check.', 2000),
      turnEnd(CHILD, 'Child check passed.', 3000),
    ];

    const transcript = deriveTranscript(events, ROOT, BASE + 4000, true);
    const delegated = transcript.items.find((item) => item.kind === 'delegated');
    expect(delegated).toBeDefined();
    if (delegated?.kind !== 'delegated') {
      return;
    }
    expect(delegated.session).toBe(CHILD);
    expect(delegated.label).toBe('example-project · 0000');
    expect(delegated.detail).toBe('Run the child check.');
    expect(delegated.output).toBe('Child check passed.');
  });

  it('shows a running model line when only a model call is pending', () => {
    const events = [
      modelRequest(ROOT, 0),
      modelResponse(ROOT, { tokensPerS: 54, offsetMs: 1000 }),
      modelRequest(ROOT, 2000),
    ];
    const transcript = deriveTranscript(events, ROOT, BASE + 3000, true);
    expect(transcript.running).toEqual({
      text: 'Running model · 54 tok/s',
      tone: 'warn',
    });
  });

  it('shows — tok/s in the running line when no model rate is reported', () => {
    const events = [toolStart(ROOT, 'Bash', { command: 'pytest' }, 't1', 1000)];
    const transcript = deriveTranscript(events, ROOT, BASE + 2000, true);
    expect(transcript.running).toEqual({
      text: 'Running pytest · — tok/s',
      tone: 'warn',
    });
  });

  it('ignores agent-origin prompts', () => {
    const events = [prompt(ROOT, 'Child report.', 0, 'agent')];
    expect(deriveTranscript(events, ROOT, BASE + 1000, true).items).toHaveLength(0);
  });
});

describe('deriveOfflineAgents', () => {
  it('prefixes the last-known work with "was"', () => {
    const events = [sessionStart(ROOT), toolStart(ROOT, 'Bash', { command: 'pytest' }, 't1', 1000)];
    const agents = deriveOfflineAgents(events, BASE + 2000);
    expect(agents).toEqual([
      { session: ROOT, name: 'example-project · aaaa', doing: 'was running pytest' },
    ]);
  });
});

describe('session helpers', () => {
  it('builds the session header from the stored session fields', () => {
    const events = [sessionStart(ROOT, { model: 'claude-opus-5-5' })];
    const sessions = deriveSessionRows(events, BASE + 1000);
    expect(sessions.running).toHaveLength(1);
    const row = sessions.running[0];
    expect(row).toBeDefined();
    if (row === undefined) {
      return;
    }
    expect(
      sessionHeader({
        id: row.id,
        machine: row.machine,
        harness: row.harness,
        parentSession: null,
        lastEventAt: ts(0),
        active: true,
        cwd: '/work/example-project',
        model: 'claude-opus-5-5',
        startedAt: ts(0),
      }),
    ).toEqual({
      title: 'example-project · aaaa',
      subtitle: 'Claude Code · /work/example-project · laptop · claude-opus-5-5',
    });
  });

  it('labels a session without a cwd with its harness name and short id', () => {
    expect(
      sessionHeader({
        id: ROOT,
        machine: 'laptop',
        harness: 'claude-code',
        parentSession: null,
        lastEventAt: ts(0),
        active: true,
        startedAt: ts(0),
      }),
    ).toEqual({
      title: 'Claude Code · aaaa',
      subtitle: 'Claude Code · — · laptop · —',
    });
  });

  it('finds the first user prompt and the last assistant message', () => {
    const events = [
      prompt(ROOT, 'First', 0),
      prompt(ROOT, 'Second', 1000),
      turnEnd(ROOT, 'Done one', 2000),
      turnEnd(ROOT, 'Done two', 3000),
    ];
    expect(firstPrompt(events, ROOT)).toBe('First');
    expect(lastAssistantMessage(events, ROOT)).toBe('Done two');
  });

  it('formats the latest event time for the offline banner', () => {
    const events = [prompt(ROOT, 'First', 0), prompt(ROOT, 'Second', 3_600_000)];
    expect(lastEventTime(events)).toBe('15:00');
    expect(lastEventTime([])).toBeNull();
  });

  it('formats tool arguments and outputs as plain text', () => {
    expect(toolArgument('Bash', { command: 'go test ./...' })).toBe('go test ./...');
    expect(toolArgument('Read', { file_path: 'src/main.go' })).toBe('src/main.go');
    expect(toolArgument('Task', { description: 'Explore', subagent_type: 'Explore' })).toBe(
      'Explore (Explore)',
    );
    expect(formatToolOutput({ stdout: 'ok' })).toBe('{\n  "stdout": "ok"\n}');
    expect(formatToolOutput('')).toBeNull();
    expect(formatToolOutput(undefined)).toBeNull();
  });
});
