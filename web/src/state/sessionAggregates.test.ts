import { describe, expect, it } from 'vitest';
import type { CrucibleEvent, EventKind } from '../api/event';
import { deriveMapFromAggregates } from '../map/derive';
import { deriveHeaderStats, SessionAggregateStore, localDayKey } from './sessionAggregates';

const BASE = new Date(2026, 11, 15, 14, 0, 0).getTime();
const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const OTHER = 'cs_bbbbbbbbbbbbbbbb';

function at(offsetMs: number): string {
  return new Date(BASE + offsetMs).toISOString();
}

let sequence = 0;

function event(
  kind: EventKind,
  offsetMs: number,
  overrides: {
    readonly session?: string;
    readonly machine?: string;
    readonly harness?: string;
    readonly parent_session?: string | null;
    readonly target?: string;
    readonly source?: string;
    readonly data?: Readonly<Record<string, unknown>>;
  } = {},
): CrucibleEvent {
  sequence += 1;
  return {
    v: 1,
    id: `evt_${String(sequence).padStart(26, '0')}`,
    ts: at(offsetMs),
    machine: overrides.machine ?? 'laptop',
    session: overrides.session ?? ROOT,
    parent_session: overrides.parent_session ?? null,
    harness: overrides.harness ?? 'claude-code',
    kind,
    source: overrides.source ?? 'claude',
    target: overrides.target ?? '',
    data: overrides.data ?? {},
  };
}

function snapshotAt(store: SessionAggregateStore, offsetMs: number) {
  return store.snapshot(BASE + offsetMs);
}

describe('SessionAggregateStore', () => {
  it('aggregates session metadata, tool use, failures, context and tok/s', () => {
    const store = new SessionAggregateStore();
    store.add(
      event('session.start', 0, {
        data: { cwd: '/work/project', model: 'claude-opus-5-5' },
      }),
    );
    store.add(
      event('tool.start', 1000, {
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1' },
      }),
    );
    store.add(
      event('tool.end', 2000, {
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1', error: 'exit 1' },
      }),
    );
    store.add(
      event('tool.start', 3000, {
        target: 'Read',
        data: { tool: 'Read', tool_use_id: 't2' },
      }),
    );
    store.add(
      event('tool.end', 4000, {
        target: 'Read',
        data: { tool: 'Read', tool_use_id: 't2' },
      }),
    );
    store.add(
      event('model.response', 5000, {
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_per_s: 42.5,
          context_tokens: 50000,
          context_window: 200000,
        },
      }),
    );

    const snapshot = snapshotAt(store, 6000);
    const session = snapshot.sessions.get(ROOT);
    expect(session).toBeDefined();
    if (session === undefined) {
      return;
    }
    expect(session.cwd).toBe('/work/project');
    expect(session.label).toBe('project · aaaa');
    expect(session.harness).toBe('claude-code');
    expect(session.machine).toBe('laptop');
    expect(session.hasStarted).toBe(true);
    expect(session.startedAt).toBe(BASE);
    expect(session.lastActivity).toBe(BASE + 5000);
    expect(session.contextTokens).toBe(50000);
    expect(session.contextWindow).toBe(200000);
    expect(session.tokensPerSec).toBe(42.5);
    expect(session.modelLabel).toBe('claude-opus-5-5');
    expect(session.local.get('shell')).toMatchObject({ uses: 1, failureCount: 1, pending: 0 });
    expect(session.local.get('files')).toMatchObject({ uses: 1, failureCount: 0, pending: 0 });
    expect(session.local.get('shell')?.failures).toHaveLength(1);
    expect(session.local.get('shell')?.failures[0]?.nodeKey).toBe(`station:${ROOT}:shell`);
  });

  it('keeps a session aggregate when thousands of other events arrive', () => {
    const store = new SessionAggregateStore();
    store.add(event('session.start', 0, { session: ROOT }));
    store.add(
      event('tool.start', 100, {
        session: ROOT,
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'old' },
      }),
    );
    store.add(
      event('tool.end', 200, {
        session: ROOT,
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'old' },
      }),
    );

    for (let index = 0; index < 6000; index += 1) {
      store.add(
        event('prompt', 1000 + index, {
          session: index % 2 === 0 ? OTHER : 'cs_cccccccccccccccc',
          data: { prompt: `p${index}` },
        }),
      );
    }

    const snapshot = store.snapshot(BASE + 10_000);
    const session = snapshot.sessions.get(ROOT);
    expect(session?.local.get('shell')?.uses).toBe(1);
    expect(session?.local.get('shell')?.lastUse).toBe(BASE + 200);
  });

  it('evicts ended sessions after the fade and idle sessions after the idle fade', () => {
    const store = new SessionAggregateStore();
    store.add(event('session.start', 0, { session: ROOT }));
    store.add(event('session.end', 1000, { session: ROOT }));
    store.add(event('session.start', 0, { session: OTHER }));

    expect(snapshotAt(store, 2 * 60_000).sessions.has(ROOT)).toBe(true);
    expect(snapshotAt(store, 2 * 60_000 + 1000).sessions.has(ROOT)).toBe(false);

    expect(snapshotAt(store, 31 * 60_000).sessions.has(OTHER)).toBe(true);
    expect(snapshotAt(store, 32 * 60_000 + 1000).sessions.has(OTHER)).toBe(false);
  });

  it('derives header stats: active agents, live tok/s, tokens today and MCP calls', () => {
    const store = new SessionAggregateStore();
    const TURN = 'cs_aaaaaaaaaaaaaaaa';
    const ENDED = 'cs_bbbbbbbbbbbbbbbb';
    const STALE = 'cs_cccccccccccccccc';
    const OTHER = 'cs_dddddddddddddddd';

    store.add(
      event('session.start', -20 * 60_000, {
        session: TURN,
        data: { model: 'claude-opus-5-5' },
      }),
    );
    store.add(
      event('model.response', -5000, {
        session: TURN,
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 50,
          cache_write: 20,
          cache_read: 30,
          tokens_per_s: 40,
        },
      }),
    );
    store.add(
      event('tool.start', -4000, {
        session: TURN,
        target: 'mcp__github__issue',
        data: { tool: 'mcp__github__issue', tool_use_id: 'm1' },
      }),
    );
    store.add(
      event('tool.start', -3000, {
        session: TURN,
        target: 'mcp__search__query',
        data: { tool: 'mcp__search__query', tool_use_id: 'm2' },
      }),
    );
    store.add(event('session.start', -15 * 60_000, { session: ENDED }));
    store.add(event('session.end', -1000, { session: ENDED }));
    store.add(
      event('model.response', -2000, {
        session: ENDED,
        data: { provider: 'anthropic', tokens_per_s: 999, class: 'turn' },
      }),
    );
    store.add(event('session.start', -40 * 60_000, { session: STALE }));
    store.add(
      event('model.response', -20_000, {
        session: OTHER,
        data: {
          provider: 'anthropic',
          class: 'turn',
          tokens_per_s: 120,
          tokens_in: 10,
          tokens_out: 5,
          cache_write: 1,
          cache_read: 2,
        },
      }),
    );
    store.add(
      event('model.response', -24 * 60 * 60_000, {
        session: OTHER,
        data: { provider: 'anthropic', class: 'turn', tokens_in: 999, tokens_out: 1 },
      }),
    );

    const snapshot = snapshotAt(store, 0);
    const stats = deriveHeaderStats(snapshot, BASE);
    expect(stats.activeAgents).toBe(2);
    expect(stats.liveTps).toBe(40);
    expect(stats.tokensToday).toBe(218);
    expect(stats.workTokensToday).toBe(165);
    expect(stats.cachedTokensToday).toBe(53);
    expect(stats.tokenBreakdownToday).toEqual({
      input: 110,
      output: 55,
      cacheWrite: 21,
      cacheRead: 32,
    });
    expect(stats.mcpCallsToday).toBe(2);
    expect(snapshot.days.get(localDayKey(BASE))?.tokens).toBe(218);
  });

  it('sums the gateway model.response token fields for today and excludes yesterday', () => {
    const store = new SessionAggregateStore();
    const gatewayModelData = {
      provider: 'anthropic',
      model: 'claude-opus-5-5',
      model_family: 'opus',
      class: 'turn',
      context_tokens: 50_000,
      context_window: 200_000,
      input_tokens: 1_200,
      output_tokens: 150,
      cache_read_input_tokens: 3_000,
      cache_creation_input_tokens: 400,
      ttft_ms: 640,
      tokens_per_s: 55.2,
    };

    store.add(
      event('model.response', -60_000, {
        data: gatewayModelData,
      }),
    );
    store.add(
      event('model.response', -30_000, {
        data: {
          ...gatewayModelData,
          input_tokens: 100,
          output_tokens: 20,
          cache_read_input_tokens: 10,
          cache_creation_input_tokens: 5,
        },
      }),
    );
    store.add(
      event('model.response', -24 * 60 * 60_000, {
        data: {
          ...gatewayModelData,
          input_tokens: 9_999,
          output_tokens: 999,
          cache_read_input_tokens: 999,
          cache_creation_input_tokens: 999,
        },
      }),
    );

    const snapshot = snapshotAt(store, 0);
    const stats = deriveHeaderStats(snapshot, BASE);
    const today = 1_200 + 150 + 3_000 + 400 + (100 + 20 + 10 + 5);
    expect(stats.tokensToday).toBe(today);
    expect(stats.workTokensToday).toBe(1_200 + 150 + 100 + 20);
    expect(stats.cachedTokensToday).toBe(3_000 + 400 + 10 + 5);
    expect(stats.tokenBreakdownToday).toEqual({
      input: 1_300,
      output: 170,
      cacheWrite: 405,
      cacheRead: 3_010,
    });
    expect(snapshot.days.get(localDayKey(BASE))?.tokens).toBe(today);
  });

  it('keeps a long-running session replayed from hours ago as a root agent with its spokes', () => {
    const store = new SessionAggregateStore();
    const now = BASE;
    const replayed = [
      event('session.start', -3 * 60 * 60_000, {
        data: { cwd: '/work/project', model: 'claude-opus-5-5' },
      }),
      event('prompt', -2 * 60 * 60_000, { data: { prompt: 'keep going', prompt_id: 'p1' } }),
      event('tool.start', -90_000, { target: 'Bash', data: { tool: 'Bash', tool_use_id: 't1' } }),
      event('tool.end', -80_000, { target: 'Bash', data: { tool: 'Bash', tool_use_id: 't1' } }),
      event('tool.start', -70_000, { target: 'Read', data: { tool: 'Read', tool_use_id: 't2' } }),
      event('tool.end', -60_000, { target: 'Read', data: { tool: 'Read', tool_use_id: 't2' } }),
      event('model.response', -5_000, {
        data: {
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          model_family: 'opus',
          class: 'turn',
          context_tokens: 100_000,
          context_window: 200_000,
          input_tokens: 1_200,
          output_tokens: 150,
          cache_read_input_tokens: 3_000,
          cache_creation_input_tokens: 400,
          ttft_ms: 640,
          tokens_per_s: 55.2,
        },
      }),
    ];

    // The UI snapshots the aggregate store while replay is still in progress.
    for (const raw of replayed) {
      store.add(raw);
      store.snapshot(now);
    }

    const model = deriveMapFromAggregates(store.snapshot(now), now);
    expect(model.agents).toHaveLength(1);
    const agent = model.agents[0];
    expect(agent).toBeDefined();
    if (agent === undefined) {
      return;
    }
    expect(agent.label).toBe('project · aaaa');
    expect(agent.stationKinds).toEqual(['shell', 'files']);
    expect(model.spokes.map((spoke) => spoke.stationKey).sort()).toEqual([
      `station:${ROOT}:files`,
      `station:${ROOT}:shell`,
    ]);
  });

  it('uses only turn model calls for context and label but counts side calls in tokens and stations', () => {
    const store = new SessionAggregateStore();
    store.add(event('session.start', 0, { session: ROOT }));
    store.add(
      event('model.response', 1000, {
        session: ROOT,
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_in: 1000,
          tokens_out: 100,
          context_tokens: 860000,
          context_window: 1000000,
          tokens_per_s: 50,
        },
      }),
    );
    store.add(
      event('model.response', 2000, {
        session: ROOT,
        data: {
          model: 'claude-haiku-5-5',
          provider: 'anthropic',
          class: 'title',
          tokens_in: 40,
          tokens_out: 10,
          context_tokens: 40000,
          context_window: 200000,
          tokens_per_s: 100,
        },
      }),
    );
    store.add(
      event('model.response', 3000, {
        session: ROOT,
        data: {
          model: 'claude-haiku-5-5',
          provider: 'anthropic',
          class: 'other',
          tokens_in: 100,
          tokens_out: 50,
          context_tokens: 1500,
          context_window: 200000,
          tokens_per_s: 55,
        },
      }),
    );

    const snapshot = snapshotAt(store, 4000);
    const session = snapshot.sessions.get(ROOT);
    expect(session?.contextTokens).toBe(860000);
    expect(session?.contextWindow).toBe(1000000);
    expect(session?.modelLabel).toBe('claude-opus-5-5');
    expect(session?.tokensPerSec).toBe(55);
    const station = session?.model.get('anthropic');
    expect(station?.lastUse).toBe(BASE + 3000);
    expect(station?.rate).toBe(55);

    const stats = deriveHeaderStats(snapshot, BASE + 4000);
    expect(stats.tokensToday).toBe(1000 + 100 + 40 + 10 + 100 + 50);

    const model = deriveMapFromAggregates(snapshot, BASE + 4000);
    expect(model.agents).toHaveLength(1);
    expect(model.agents[0]?.contextPercent).toBe(86);
    expect(model.agents[0]?.model).toBe('claude-opus-5-5');
  });

  it('treats model calls without a class field as turn calls', () => {
    const store = new SessionAggregateStore();
    store.add(event('session.start', 0, { session: ROOT }));
    store.add(
      event('model.response', 1000, {
        session: ROOT,
        data: {
          model: 'claude-haiku-5-5',
          provider: 'anthropic',
          class: 'title',
          context_tokens: 40000,
          context_window: 200000,
        },
      }),
    );
    store.add(
      event('model.response', 2000, {
        session: ROOT,
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          context_tokens: 860000,
          context_window: 1000000,
        },
      }),
    );
    store.add(
      event('model.response', 3000, {
        session: ROOT,
        data: {
          model: 'claude-haiku-5-5',
          provider: 'anthropic',
          class: 'other',
          context_tokens: 1500,
          context_window: 200000,
        },
      }),
    );

    const snapshot = snapshotAt(store, 4000);
    const session = snapshot.sessions.get(ROOT);
    expect(session?.contextTokens).toBe(860000);
    expect(session?.contextWindow).toBe(1000000);
    expect(session?.modelLabel).toBe('claude-opus-5-5');
    const model = deriveMapFromAggregates(snapshot, BASE + 4000);
    expect(model.agents[0]?.contextPercent).toBe(86);
    expect(model.agents[0]?.model).toBe('claude-opus-5-5');
  });

  it('merges gateway events on a cc_ session into the hook cs_ session and counts one agent', () => {
    const HOOK = 'cs_0579c7c71a0beef0';
    const GATEWAY = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const CLAUDE_ID = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const store = new SessionAggregateStore();
    store.add(
      event('session.start', 0, {
        session: HOOK,
        data: {
          claude_session_id: CLAUDE_ID,
          cwd: '/home/avi/repos/forge/crucible',
          model: 'claude-opus-5-5',
        },
      }),
    );
    store.add(
      event('model.response', 1000, {
        session: GATEWAY,
        source: 'gateway',
        data: {
          claude_session_id: CLAUDE_ID,
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 50,
          context_tokens: 780076,
          context_window: 1000000,
          tokens_per_s: 55,
        },
      }),
    );

    const snapshot = snapshotAt(store, 2000);
    expect(snapshot.sessions.size).toBe(1);
    expect(snapshot.sessions.has(HOOK)).toBe(true);
    expect(snapshot.sessions.has(GATEWAY)).toBe(false);
    expect(snapshot.sessions.get(HOOK)?.contextTokens).toBe(780076);
    expect(snapshot.sessions.get(HOOK)?.contextWindow).toBe(1000000);
    expect(deriveHeaderStats(snapshot, BASE + 2000).activeAgents).toBe(1);

    const model = deriveMapFromAggregates(snapshot, BASE + 2000);
    expect(model.agents).toHaveLength(1);
    expect(model.agents[0]?.id).toBe(HOOK);
    expect(model.agents[0]?.label).toBe('crucible · 0579');
    expect(model.agents[0]?.contextPercent).toBe(78);
  });

  it('merges gateway and hook events regardless of arrival order', () => {
    const HOOK = 'cs_0579c7c71a0beef0';
    const GATEWAY = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const CLAUDE_ID = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const store = new SessionAggregateStore();
    store.add(
      event('model.response', 1000, {
        session: GATEWAY,
        source: 'gateway',
        data: {
          claude_session_id: CLAUDE_ID,
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 50,
          context_tokens: 780076,
          context_window: 1000000,
          tokens_per_s: 55,
        },
      }),
    );
    store.add(
      event('session.start', 0, {
        session: HOOK,
        data: {
          claude_session_id: CLAUDE_ID,
          cwd: '/home/avi/repos/forge/crucible',
          model: 'claude-opus-5-5',
        },
      }),
    );

    const snapshot = snapshotAt(store, 2000);
    expect(snapshot.sessions.size).toBe(1);
    expect(snapshot.sessions.has(HOOK)).toBe(true);
    expect(snapshot.sessions.has(GATEWAY)).toBe(false);
    expect(snapshot.sessions.get(HOOK)?.contextTokens).toBe(780076);
    expect(deriveHeaderStats(snapshot, BASE + 2000).activeAgents).toBe(1);

    const model = deriveMapFromAggregates(snapshot, BASE + 2000);
    expect(model.agents).toHaveLength(1);
    expect(model.agents[0]?.id).toBe(HOOK);
    expect(model.agents[0]?.contextPercent).toBe(78);
  });

  it('gives each resumed hosted session only the model data from its own time window', () => {
    const GATEWAY = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const CLAUDE_ID = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const OLD = 'cs_1111111111111111';
    const NEW = 'cs_2222222222222222';
    const store = new SessionAggregateStore();
    const gatewayCall = (
      requestOffset: number,
      responseOffset: number,
      promptId: string,
      model: string,
      contextTokens: number,
      contextWindow: number,
      tokensPerSecond: number,
    ) => {
      store.add(
        event('model.request', requestOffset, {
          session: GATEWAY,
          source: 'gateway',
          data: {
            claude_session_id: CLAUDE_ID,
            class: 'turn',
            provider: 'anthropic',
            model,
            prompt_id: promptId,
          },
        }),
      );
      store.add(
        event('model.response', responseOffset, {
          session: GATEWAY,
          source: 'gateway',
          data: {
            claude_session_id: CLAUDE_ID,
            class: 'turn',
            provider: 'anthropic',
            model,
            tokens_in: 10,
            tokens_out: 5,
            context_tokens: contextTokens,
            context_window: contextWindow,
            tokens_per_s: tokensPerSecond,
            prompt_id: promptId,
          },
        }),
      );
    };

    store.add(
      event('session.start', 0, {
        session: OLD,
        data: { claude_session_id: CLAUDE_ID, cwd: '/work/crucible' },
      }),
    );
    gatewayCall(1000, 2000, 'p_old', 'claude-sonnet-4-5', 100_000, 200_000, 33);
    store.add(event('session.end', 3000, { session: OLD }));

    store.add(
      event('session.start', 4000, {
        session: NEW,
        data: { claude_session_id: CLAUDE_ID, cwd: '/work/crucible' },
      }),
    );
    gatewayCall(5000, 6000, 'p_new', 'claude-opus-5-5', 500_000, 1_000_000, 80);

    const snapshot = snapshotAt(store, 7000);
    expect(snapshot.sessions.has(GATEWAY)).toBe(false);
    const old = snapshot.sessions.get(OLD);
    const next = snapshot.sessions.get(NEW);
    expect(old).toBeDefined();
    expect(next).toBeDefined();
    expect(old?.contextTokens).toBe(100_000);
    expect(old?.contextWindow).toBe(200_000);
    expect(old?.modelLabel).toBe('claude-sonnet-4-5');
    expect(old?.tokensPerSec).toBe(33);
    expect(next?.contextTokens).toBe(500_000);
    expect(next?.contextWindow).toBe(1_000_000);
    expect(next?.modelLabel).toBe('claude-opus-5-5');
    expect(next?.tokensPerSec).toBe(80);
  });

  it('keeps an unhosted session on its cc_ id', () => {
    const GATEWAY = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const CLAUDE_ID = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const store = new SessionAggregateStore();
    store.add(
      event('session.start', 0, {
        session: GATEWAY,
        data: { claude_session_id: CLAUDE_ID, cwd: '/work/app', model: 'claude-opus-5-5' },
      }),
    );
    store.add(
      event('model.response', 1000, {
        session: GATEWAY,
        source: 'gateway',
        data: {
          claude_session_id: CLAUDE_ID,
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          context_tokens: 50000,
          context_window: 200000,
        },
      }),
    );

    const snapshot = snapshotAt(store, 2000);
    expect(snapshot.sessions.size).toBe(1);
    expect(snapshot.sessions.has(GATEWAY)).toBe(true);
    expect(snapshot.sessions.get(GATEWAY)?.contextTokens).toBe(50000);
    expect(deriveHeaderStats(snapshot, BASE + 2000).activeAgents).toBe(1);
    const model = deriveMapFromAggregates(snapshot, BASE + 2000);
    expect(model.agents).toHaveLength(1);
    expect(model.agents[0]?.id).toBe(GATEWAY);
    expect(model.agents[0]?.label).toBe('app · c356');
  });

  it('keeps unhosted cc_ hook events and gateway events on one cc_ session', () => {
    const GATEWAY = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const CLAUDE_ID = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const store = new SessionAggregateStore();
    store.add(
      event('session.start', 0, {
        session: GATEWAY,
        data: { claude_session_id: CLAUDE_ID, cwd: '/work/app', model: 'claude-opus-5-5' },
      }),
    );
    store.add(
      event('prompt', 100, {
        session: GATEWAY,
        data: { claude_session_id: CLAUDE_ID, prompt: 'hi', prompt_id: 'p1' },
      }),
    );
    store.add(
      event('tool.start', 200, {
        session: GATEWAY,
        target: 'Bash',
        data: { claude_session_id: CLAUDE_ID, tool: 'Bash', tool_use_id: 't1' },
      }),
    );
    store.add(
      event('tool.end', 300, {
        session: GATEWAY,
        target: 'Bash',
        data: { claude_session_id: CLAUDE_ID, tool: 'Bash', tool_use_id: 't1' },
      }),
    );
    store.add(
      event('model.response', 400, {
        session: GATEWAY,
        source: 'gateway',
        data: {
          claude_session_id: CLAUDE_ID,
          class: 'turn',
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          context_tokens: 50_000,
          context_window: 200_000,
          tokens_per_s: 42,
        },
      }),
    );

    const snapshot = snapshotAt(store, 1000);
    expect(snapshot.sessions.size).toBe(1);
    expect(snapshot.sessions.has(GATEWAY)).toBe(true);
    const session = snapshot.sessions.get(GATEWAY);
    expect(session?.contextTokens).toBe(50_000);
    expect(session?.contextWindow).toBe(200_000);
    expect(session?.tokensPerSec).toBe(42);
    expect(session?.label).toBe('app · c356');
    expect(session?.local.get('shell')?.uses).toBe(1);
    expect(deriveHeaderStats(snapshot, BASE + 1000).activeAgents).toBe(1);
    const model = deriveMapFromAggregates(snapshot, BASE + 1000);
    expect(model.agents).toHaveLength(1);
    expect(model.agents[0]?.id).toBe(GATEWAY);
    expect(model.agents[0]?.label).toBe('app · c356');
  });

  it('never merges two different Claude sessions', () => {
    const HOOK_A = 'cs_0579c7c71a0beef0';
    const GATEWAY_A = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const CLAUDE_A = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const HOOK_B = 'cs_aaaaaaaaaaaaaaaa';
    const GATEWAY_B = 'cc_bbbbbbbb-bbbb-4bbb-9bbb-bbbbbbbbbbbb';
    const CLAUDE_B = 'bbbbbbbb-bbbb-4bbb-9bbb-bbbbbbbbbbbb';
    const store = new SessionAggregateStore();
    const gateway = (session: string, claudeId: string, offsetMs: number) =>
      event('model.response', offsetMs, {
        session,
        source: 'gateway',
        data: {
          claude_session_id: claudeId,
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          context_tokens: 250000,
          context_window: 1000000,
        },
      });
    store.add(
      event('session.start', 0, {
        session: HOOK_A,
        data: { claude_session_id: CLAUDE_A, cwd: '/work/a', model: 'claude-opus-5-5' },
      }),
    );
    store.add(gateway(GATEWAY_A, CLAUDE_A, 1000));
    store.add(
      event('session.start', 2000, {
        session: HOOK_B,
        data: { claude_session_id: CLAUDE_B, cwd: '/work/b', model: 'claude-opus-5-5' },
      }),
    );
    store.add(gateway(GATEWAY_B, CLAUDE_B, 3000));

    const snapshot = snapshotAt(store, 4000);
    expect(snapshot.sessions.size).toBe(2);
    expect(snapshot.sessions.has(HOOK_A)).toBe(true);
    expect(snapshot.sessions.has(HOOK_B)).toBe(true);
    expect(snapshot.sessions.get(HOOK_A)?.contextTokens).toBe(250000);
    expect(snapshot.sessions.get(HOOK_B)?.contextTokens).toBe(250000);
    expect(deriveMapFromAggregates(snapshot, BASE + 4000).agents).toHaveLength(2);
  });
});
