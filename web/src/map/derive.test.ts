import { afterEach, describe, expect, it, vi } from 'vitest';
import type { CrucibleEvent, EventKind } from '../api/event';
import { MockHub } from '../api/mock/mockHub';
import { SCENARIO_DURATION_MS } from '../api/mock/scenario';
import { parseEvent } from '../api/validate';
import { nodeKey } from '../state/nodes';
import {
  deriveMap,
  focusState,
  harnessDisplayName,
  modelDisplayName,
  providerTitle,
  SESSION_END_FADE_MS,
  type MapModel,
} from './derive';
import { layoutMap } from './layout';

const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const ROOT_TWO = 'cs_bbbbbbbbbbbbbbbb';
const ROOT_THREE = 'cs_cccccccccccccccc';
const ROOT_FOUR = 'cs_dddddddddddddddd';
const CHILD = 'cc_child-1';

let sequence = 0;

interface EventOptions {
  readonly ts?: string;
  readonly session?: string | null;
  readonly parent_session?: string | null;
  readonly harness?: string;
  readonly machine?: string;
  readonly target?: string;
  readonly data?: Readonly<Record<string, unknown>>;
}

function at(offsetMs: number): string {
  return new Date(BASE + offsetMs).toISOString();
}

function makeEvent(kind: EventKind, options: EventOptions = {}): CrucibleEvent {
  sequence += 1;
  return {
    v: 1,
    id: `evt_test_${sequence}`,
    ts: options.ts ?? at(0),
    machine: options.machine ?? 'laptop',
    session: options.session === undefined ? ROOT : options.session,
    parent_session: options.parent_session ?? null,
    harness: options.harness ?? 'claude-code',
    kind,
    source: 'claude',
    target: options.target ?? '',
    data: options.data ?? {},
  };
}

function start(session: string = ROOT, offsetMs = 0, model?: string): CrucibleEvent {
  return makeEvent('session.start', {
    session,
    ts: at(offsetMs),
    data: model === undefined ? {} : { model },
  });
}

function toolStart(
  tool: string,
  toolUseId: string,
  offsetMs: number,
  session = ROOT,
): CrucibleEvent {
  return makeEvent('tool.start', {
    session,
    ts: at(offsetMs),
    target: tool,
    data: { tool, tool_use_id: toolUseId },
  });
}

function toolEnd(
  tool: string,
  toolUseId: string,
  offsetMs: number,
  error?: string,
  session = ROOT,
): CrucibleEvent {
  return makeEvent('tool.end', {
    session,
    ts: at(offsetMs),
    target: tool,
    data: {
      tool,
      tool_use_id: toolUseId,
      ...(error === undefined ? {} : { error }),
    },
  });
}

function modelEvent(
  kind: 'model.request' | 'model.response',
  offsetMs: number,
  fields: Readonly<Record<string, unknown>>,
  session = ROOT,
): CrucibleEvent {
  return makeEvent(kind, { session, ts: at(offsetMs), data: fields });
}

function firstAgent(model: MapModel): MapModel['agents'][number] | undefined {
  return model.agents[0];
}

describe('deriveMap', () => {
  it('derives an agent core, context, model label and local station', () => {
    const events = [
      start(ROOT, 0, 'claude-opus-5-5'),
      modelEvent('model.response', 1000, {
        model: 'claude-opus-5-5',
        provider: 'anthropic',
        class: 'turn',
        tokens_in: 100,
        tokens_out: 50,
        cache_write: 0,
        cache_read: 20,
        context_tokens: 120000,
        context_window: 200000,
        tokens_per_s: 55,
      }),
      makeEvent('context', { ts: at(1100), data: { tokens_used: 130000, window: 200000 } }),
      toolStart('Bash', 't1', 1200),
      toolEnd('Bash', 't1', 1300),
    ];

    const model = deriveMap(events, BASE + 2000);
    const agent = firstAgent(model);
    expect(agent).toBeDefined();
    if (agent === undefined) {
      return;
    }

    expect(agent.displayName).toBe('Claude Code');
    expect(agent.coreName).toBe('Claude Code · aaaa');
    expect(agent.label).toBe('Claude Code · aaaa');
    expect(agent.model).toBe('claude-opus-5-5');
    expect(agent.contextPercent).toBe(65);
    expect(agent.stationKinds).toEqual(['shell']);
    expect(model.stations.map((station) => station.key)).toContain(`station:${ROOT}:shell`);
    expect(
      model.stations.find((station) => station.key === `station:${ROOT}:shell`)?.subLabel,
    ).toBe('1 cmd');
    expect(model.spokes).toHaveLength(1);
  });

  it('reads a realistic gateway model.response for context % and the anthropic provider', () => {
    const events = [
      start(ROOT, 0, 'claude-opus-5-5'),
      modelEvent('model.response', 1000, {
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        model_family: 'opus',
        class: 'turn',
        context_tokens: 50000,
        context_window: 200000,
        tokens_in: 1200,
        tokens_out: 150,
        cache_write: 200,
        cache_read: 1024,
        thinking: 40,
        ttft_ms: 640,
        tokens_per_s: 55.2,
      }),
    ];

    const model = deriveMap(events, BASE + 2000);
    const agent = firstAgent(model);
    expect(agent?.contextPercent).toBe(25);
    expect(model.models).toEqual(['anthropic']);
    expect(model.stations.find((station) => station.key === 'model:anthropic')).toMatchObject({
      name: 'Anthropic',
      provider: 'anthropic',
    });
    expect(model.stations.some((station) => station.key === 'model:other')).toBe(false);
  });

  it('leaves the context percentage unknown when context_window is absent', () => {
    const events = [
      start(ROOT),
      modelEvent('model.response', 1000, {
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        model_family: 'opus',
        class: 'turn',
        context_tokens: 50000,
        tokens_in: 1200,
        tokens_out: 150,
        cache_write: 200,
        cache_read: 1024,
        thinking: 40,
        ttft_ms: 640,
        tokens_per_s: 55.2,
      }),
    ];

    const agent = firstAgent(deriveMap(events, BASE + 2000));
    expect(agent?.contextPercent).toBeNull();
  });

  it('maps tool names to stations and keeps MCP stations shared', () => {
    const events = [
      start(ROOT),
      start(ROOT_TWO, 100),
      toolStart('Bash', 's1', 200),
      toolEnd('Bash', 's1', 300),
      toolStart('Bash', 's2', 400),
      toolEnd('Bash', 's2', 500),
      toolStart('Read', 'f1', 600),
      toolEnd('Read', 'f1', 700),
      toolStart('Task', 'a1', 800),
      toolEnd('Task', 'a1', 900),
      toolStart('WebFetch', 'w1', 1000),
      toolEnd('WebFetch', 'w1', 1100),
      toolStart('mcp__github__issue', 'g1', 1200, ROOT_TWO),
      toolEnd('mcp__github__issue', 'g1', 1300, undefined, ROOT_TWO),
      toolStart('mcp__search__query', 'q1', 1400, ROOT_TWO),
      toolEnd('mcp__search__query', 'q1', 1500, undefined, ROOT_TWO),
    ];

    const model = deriveMap(events, BASE + 2000);
    const keys = model.stations.map((station) => station.key);
    expect(keys).toEqual(
      expect.arrayContaining([
        `station:${ROOT}:shell`,
        `station:${ROOT}:files`,
        `station:${ROOT}:subagents`,
        `station:${ROOT}:web`,
        'mcp:github',
        'mcp:search',
      ]),
    );

    const shell = model.stations.find((station) => station.key === `station:${ROOT}:shell`);
    expect(shell?.uses).toBe(2);
    expect(shell?.subLabel).toBe('2 cmds');

    const github = model.stations.find((station) => station.key === 'mcp:github');
    expect(github?.uses).toBe(1);
    expect(github?.subLabel).toBe('1 call');

    expect(model.mcpServers).toEqual(['github', 'search']);
  });

  it('counts failures, marks the spoke red for ten seconds and keeps the badge', () => {
    const events = [
      start(ROOT),
      toolStart('Bash', 'f1', 1000),
      toolEnd('Bash', 'f1', 1100, 'exit status 1'),
    ];

    const recent = deriveMap(events, BASE + 2000);
    const station = recent.stations.find((entry) => entry.key === `station:${ROOT}:shell`);
    expect(station?.failures).toBe(1);
    expect(station?.errorBadge).toBe(1);
    expect(recent.spokes[0]?.failedRecently).toBe(true);

    const later = deriveMap(events, BASE + 12000);
    const laterStation = later.stations.find((entry) => entry.key === `station:${ROOT}:shell`);
    expect(laterStation?.errorBadge).toBe(1);
    expect(later.spokes[0]?.failedRecently).toBe(false);
  });

  it('marks a completed spoke live for three seconds and a pending tool until it ends', () => {
    const completed = [start(ROOT), toolStart('Bash', 'c1', 1000), toolEnd('Bash', 'c1', 1100)];

    expect(deriveMap(completed, BASE + 2000).spokes[0]?.live).toBe(true);
    expect(deriveMap(completed, BASE + 4500).spokes[0]?.live).toBe(false);

    const pending = [start(ROOT), toolStart('Bash', 'p1', 1000)];
    expect(deriveMap(pending, BASE + 60000).spokes[0]?.live).toBe(true);
  });

  it('shows a spinner only once a model request has been running for five seconds', () => {
    const request = modelEvent('model.request', 1000, {
      model: 'claude-opus-5-5',
      provider: 'anthropic',
      class: 'turn',
      tokens_per_s: 0,
    });

    const events = [start(ROOT), request];
    expect(deriveMap(events, BASE + 6000).longGenerations).toHaveLength(0);

    const running = deriveMap(events, BASE + 6001);
    expect(running.longGenerations).toHaveLength(1);
    expect(running.longGenerations[0]?.stationKey).toBe('model:anthropic');

    const closed = deriveMap(
      [
        ...events,
        modelEvent('model.response', 8000, {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_per_s: 60,
        }),
      ],
      BASE + 9000,
    );
    expect(closed.longGenerations).toHaveLength(0);
  });

  it('counts title and quota model calls in provider stations without changing context or model', () => {
    const events = [
      start(ROOT, 0, 'claude-opus-5-5'),
      modelEvent('model.response', 900, {
        model: 'claude-opus-5-5',
        provider: 'anthropic',
        class: 'turn',
        context_tokens: 860000,
        context_window: 1000000,
        tokens_in: 10,
        tokens_out: 5,
      }),
      modelEvent('model.request', 1000, {
        model: 'claude-haiku-5-5',
        provider: 'anthropic',
        class: 'title',
        context_tokens: 40000,
        context_window: 200000,
      }),
      modelEvent('model.response', 1100, {
        model: 'claude-haiku-5-5',
        provider: 'anthropic',
        class: 'quota',
        context_tokens: 1500,
        context_window: 200000,
        tokens_per_s: 200,
      }),
    ];

    const model = deriveMap(events, BASE + 2000);
    const agent = firstAgent(model);
    expect(agent?.contextPercent).toBe(86);
    expect(agent?.model).toBe('claude-opus-5-5');
    expect(model.models).toEqual(['anthropic']);
    expect(model.stations.find((station) => station.key === 'model:anthropic')?.rate).toBe(200);
    expect(model.spokes.some((spoke) => spoke.stationKey === 'model:anthropic')).toBe(true);
  });

  it('keeps main-turn context and model when side calls follow', () => {
    const events = [
      start(ROOT),
      modelEvent('model.response', 1000, {
        model: 'claude-opus-5-5',
        provider: 'anthropic',
        class: 'turn',
        context_tokens: 860000,
        context_window: 1000000,
      }),
      modelEvent('model.response', 2000, {
        model: 'claude-haiku-5-5',
        provider: 'anthropic',
        class: 'title',
        context_tokens: 40000,
        context_window: 200000,
      }),
      modelEvent('model.response', 3000, {
        model: 'claude-haiku-5-5',
        provider: 'anthropic',
        class: 'other',
        context_tokens: 1500,
        context_window: 200000,
      }),
    ];

    const agent = firstAgent(deriveMap(events, BASE + 4000));
    expect(agent?.contextPercent).toBe(86);
    expect(agent?.model).toBe('claude-opus-5-5');
  });

  it('turns turn.end into a wave for 3.6 seconds', () => {
    const events = [start(ROOT), makeEvent('turn.end', { ts: at(1000), data: {} })];

    expect(deriveMap(events, BASE + 2000).waves).toHaveLength(1);
    expect(deriveMap(events, BASE + 4600).waves).toHaveLength(1);
    expect(deriveMap(events, BASE + 4601).waves).toHaveLength(0);
  });

  it('derives child cores, their context and their tether', () => {
    const events = [
      start(ROOT),
      start(CHILD, 100),
      makeEvent('session.start', {
        session: CHILD,
        parent_session: ROOT,
        ts: at(100),
        data: {},
      }),
      makeEvent('context', {
        session: CHILD,
        ts: at(200),
        data: { tokens_used: 32000, window: 100000 },
      }),
      toolStart('Bash', 'child-tool', 300, CHILD),
    ];

    const model = deriveMap(events, BASE + 1000);
    const agent = firstAgent(model);
    expect(agent?.children).toHaveLength(1);
    expect(agent?.children[0]?.id).toBe(CHILD);
    expect(agent?.children[0]?.contextPercent).toBe(32);
    expect(agent?.children[0]?.live).toBe(true);
    expect(model.childSpokes).toHaveLength(1);
    expect(model.childSpokes[0]?.live).toBe(true);

    const ended = deriveMap(
      [
        ...events,
        makeEvent('session.end', {
          session: CHILD,
          parent_session: ROOT,
          ts: at(400),
          data: {},
        }),
      ],
      BASE + 1000,
    );
    expect(ended.agents[0]?.children).toHaveLength(1);
    expect(ended.agents[0]?.children[0]?.opacity).toBeLessThan(1);
    expect(ended.childSpokes).toHaveLength(1);

    const gone = deriveMap(
      [
        ...events,
        makeEvent('session.end', {
          session: CHILD,
          parent_session: ROOT,
          ts: at(400),
          data: {},
        }),
      ],
      BASE + 400 + 2 * 60_000,
    );
    expect(gone.agents[0]?.children).toHaveLength(0);
    expect(gone.childSpokes).toHaveLength(0);
  });

  it('shows at most three roots and reports the rest as hidden', () => {
    const events = [
      start(ROOT, 0),
      start(ROOT_TWO, 100),
      start(ROOT_THREE, 200),
      start(ROOT_FOUR, 300),
    ];

    const model = deriveMap(events, BASE + 1000);
    expect(model.agents.map((agent) => agent.id)).toEqual([ROOT_TWO, ROOT_THREE, ROOT_FOUR]);
    expect(model.hiddenAgents).toBe(1);
  });

  it('orders hub stations models first, then MCP servers by name', () => {
    const events = [
      start(ROOT),
      modelEvent('model.request', 100, { provider: 'deepseek', class: 'turn' }),
      modelEvent('model.request', 200, { provider: 'anthropic', class: 'turn' }),
      toolStart('mcp__search__query', 'q1', 300),
      toolStart('mcp__github__issue', 'g1', 400),
    ];

    const model = deriveMap(events, BASE + 1000);
    expect(model.models).toEqual(['anthropic', 'deepseek']);
    expect(model.mcpServers).toEqual(['github', 'search']);
    expect(model.stations.filter((station) => station.kind !== 'local').map((s) => s.key)).toEqual([
      'model:anthropic',
      'model:deepseek',
      'mcp:github',
      'mcp:search',
    ]);
  });

  it('uses a metric host named hub as the hub identity', () => {
    const model = deriveMap(
      [
        makeEvent('metric', {
          ts: at(0),
          data: { host: 'hub', location: 'rack-a', name: 'cpu', value: 1, unit: '%' },
        }),
      ],
      BASE + 1000,
    );

    expect(model.hub).toEqual({ name: 'hub', location: 'rack-a' });
  });

  it('fades error badges from ten to thirty minutes and hides cleared failures', () => {
    const events = [
      start(ROOT),
      toolStart('Bash', 'f1', 1000),
      toolEnd('Bash', 'f1', 1100, 'exit status 1'),
    ];

    const full = deriveMap(events, BASE + 10 * 60_000);
    const fullStation = full.stations.find((entry) => entry.key === `station:${ROOT}:shell`);
    expect(fullStation?.errorBadge).toBe(1);
    expect(fullStation?.errorBadgeOpacity).toBe(1);

    const half = deriveMap(events, BASE + 20 * 60_000);
    const halfStation = half.stations.find((entry) => entry.key === `station:${ROOT}:shell`);
    expect(halfStation?.errorBadge).toBe(1);
    expect(halfStation?.errorBadgeOpacity).toBeCloseTo(0.5);

    const gone = deriveMap(events, BASE + 1100 + 30 * 60_000);
    expect(gone.stations.some((entry) => entry.key === `station:${ROOT}:shell`)).toBe(false);

    const cleared = deriveMap(events, BASE + 2000, {
      clearedFailures: { [`station:${ROOT}:shell`]: { ts: BASE + 1100 } },
    });
    expect(
      cleared.stations.find((entry) => entry.key === `station:${ROOT}:shell`)?.errorBadge,
    ).toBe(0);

    const newer = deriveMap(
      [...events, toolStart('Bash', 'f2', 5000), toolEnd('Bash', 'f2', 5100, 'exit 2')],
      BASE + 6000,
      { clearedFailures: { [`station:${ROOT}:shell`]: { ts: BASE + 1100 } } },
    );
    expect(newer.stations.find((entry) => entry.key === `station:${ROOT}:shell`)?.errorBadge).toBe(
      1,
    );
  });

  it('dims idle nodes after five minutes, removes them after thirty and brings them back', () => {
    const events = [start(ROOT), toolStart('Bash', 'b1', 1000), toolEnd('Bash', 'b1', 1100)];

    const dimmed = deriveMap(events, BASE + 6 * 60_000);
    const dimStation = dimmed.stations.find((entry) => entry.key === `station:${ROOT}:shell`);
    expect(dimStation?.opacity).toBeLessThan(1);
    expect(dimmed.spokes[0]?.opacity).toBeLessThan(1);

    const removed = deriveMap(events, BASE + 1100 + 30 * 60_000);
    expect(removed.stations.some((entry) => entry.key === `station:${ROOT}:shell`)).toBe(false);
    expect(removed.spokes).toHaveLength(0);

    const returned = deriveMap(
      [...events, toolStart('Bash', 'b2', 31 * 60_000), toolEnd('Bash', 'b2', 31 * 60_000 + 100)],
      BASE + 31 * 60_000 + 200,
    );
    const returnedStation = returned.stations.find(
      (entry) => entry.key === `station:${ROOT}:shell`,
    );
    expect(returnedStation?.uses).toBe(2);
    expect(returnedStation?.opacity).toBe(1);
  });

  it('fades ended sessions over two minutes and idle sessions after thirty', () => {
    const endedEvents = [start(ROOT), makeEvent('session.end', { ts: at(1000), data: {} })];
    const fading = deriveMap(endedEvents, BASE + 1000 + 60_000);
    expect(firstAgent(fading)?.opacity).toBeCloseTo(0.5);
    expect(firstAgent(deriveMap(endedEvents, BASE + 1000 + 2 * 60_000))).toBeUndefined();

    const idleEvents = [start(ROOT)];
    expect(firstAgent(deriveMap(idleEvents, BASE + 30 * 60_000))?.opacity).toBe(1);
    const idleFading = deriveMap(idleEvents, BASE + 31 * 60_000);
    expect(firstAgent(idleFading)?.opacity).toBeCloseTo(0.5);
    expect(firstAgent(deriveMap(idleEvents, BASE + 32 * 60_000))).toBeUndefined();
  });

  it('selects roots by recent activity, pins hidden sessions, and slots by start time', () => {
    const events = [
      start(ROOT, 0),
      start(ROOT_TWO, 1000),
      start(ROOT_THREE, 2000),
      start(ROOT_FOUR, 3000),
      makeEvent('prompt', { session: ROOT, ts: at(4000), data: { prompt: 'latest' } }),
    ];

    const model = deriveMap(events, BASE + 5000);
    expect(model.agents.map((agent) => agent.id)).toEqual([ROOT, ROOT_THREE, ROOT_FOUR]);
    expect(model.slots).toEqual({ [ROOT]: 0, [ROOT_THREE]: 1, [ROOT_FOUR]: 2 });
    expect(model.hiddenAgents).toBe(1);
    expect(model.hiddenSessions).toEqual([
      {
        id: ROOT_TWO,
        label: 'Claude Code · bbbb',
        machine: 'laptop',
        lastActivity: BASE + 1000,
      },
    ]);

    const pinned = deriveMap(events, BASE + 5000, { pinnedAgents: [ROOT_TWO] });
    expect(pinned.agents.map((agent) => agent.id)).toEqual([ROOT, ROOT_TWO, ROOT_FOUR]);
    expect(pinned.slots).toEqual({ [ROOT]: 0, [ROOT_TWO]: 1, [ROOT_FOUR]: 2 });
    expect(pinned.hiddenSessions.map((session) => session.id)).toEqual([ROOT_THREE]);
    expect(pinned.pinnedSessions.map((session) => session.id)).toEqual([ROOT_TWO]);
  });

  it('keeps two agents and their tool nodes in the same positions while activity alternates', () => {
    const events = [
      start(ROOT, 0),
      toolStart('Bash', 'a1', 100, ROOT),
      start(ROOT_TWO, 1000),
      toolStart('Bash', 'b1', 1100, ROOT_TWO),
    ];

    let model = deriveMap(events, BASE + 2000);
    const positions = (
      current: MapModel,
    ): Readonly<Record<string, { readonly x: number; readonly y: number }>> => {
      const layout = layoutMap({
        agents: current.agents.map((agent) => ({
          id: agent.id,
          stationKinds: agent.stationKinds,
          childIds: agent.children.map((child) => child.id),
        })),
        models: current.models,
        mcpServers: current.mcpServers,
      });
      const result: Record<string, { readonly x: number; readonly y: number }> = {};
      for (const agent of current.agents) {
        const core = layout.cores.get(agent.id);
        const shell = layout.stations.get(`station:${agent.id}:shell`);
        if (core !== undefined) {
          result[`core:${agent.id}`] = core;
        }
        if (shell !== undefined) {
          result[`shell:${agent.id}`] = shell;
        }
      }
      return result;
    };
    const before = positions(model);
    expect(model.agents.map((agent) => agent.id)).toEqual([ROOT, ROOT_TWO]);

    for (let index = 0; index < 10; index += 1) {
      const session = index % 2 === 0 ? ROOT : ROOT_TWO;
      const offset = 3000 + index * 1000;
      events.push(toolStart('Bash', `alt-${index}`, offset, session));
      events.push(toolEnd('Bash', `alt-${index}`, offset + 10, undefined, session));
      model = deriveMap(events, BASE + offset + 500, { slots: model.slots });
      expect(model.agents.map((agent) => agent.id)).toEqual([ROOT, ROOT_TWO]);
      expect(positions(model)).toEqual(before);
    }
  });

  it('gives a newly visible fourth session the slot of the one that drops out', () => {
    const events = [start(ROOT, 0), start(ROOT_TWO, 1000), start(ROOT_THREE, 2000)];
    const before = deriveMap(events, BASE + 3000);
    expect(before.slots).toEqual({ [ROOT]: 0, [ROOT_TWO]: 1, [ROOT_THREE]: 2 });

    events.push(start(ROOT_FOUR, 4000));
    const after = deriveMap(events, BASE + 5000, { slots: before.slots });

    expect(after.hiddenSessions.map((session) => session.id)).toEqual([ROOT]);
    expect(after.agents.map((agent) => agent.id)).toEqual([ROOT_FOUR, ROOT_TWO, ROOT_THREE]);
    expect(after.slots).toEqual({ [ROOT_FOUR]: 0, [ROOT_TWO]: 1, [ROOT_THREE]: 2 });

    const layoutOf = (model: MapModel): ReturnType<typeof layoutMap> =>
      layoutMap({
        agents: model.agents.map((agent) => ({
          id: agent.id,
          stationKinds: agent.stationKinds,
          childIds: agent.children.map((child) => child.id),
        })),
        models: model.models,
        mcpServers: model.mcpServers,
      });
    const previousLayout = layoutOf(before);
    const nextLayout = layoutOf(after);
    expect(nextLayout.cores.get(ROOT_FOUR)).toEqual(previousLayout.cores.get(ROOT));
    expect(nextLayout.cores.get(ROOT_TWO)).toEqual(previousLayout.cores.get(ROOT_TWO));
    expect(nextLayout.cores.get(ROOT_THREE)).toEqual(previousLayout.cores.get(ROOT_THREE));
  });

  it('frees the slot of a session that ended and faded without moving the others', () => {
    const events = [start(ROOT, 0), start(ROOT_TWO, 1000), start(ROOT_THREE, 2000)];
    const before = deriveMap(events, BASE + 3000);
    events.push(makeEvent('session.end', { session: ROOT, ts: at(4000), data: {} }));

    const fading = deriveMap(events, BASE + 4000 + 1000, { slots: before.slots });
    expect(fading.agents.map((agent) => agent.id)).toEqual([ROOT, ROOT_TWO, ROOT_THREE]);
    expect(fading.slots).toEqual({ [ROOT]: 0, [ROOT_TWO]: 1, [ROOT_THREE]: 2 });

    const gone = deriveMap(events, BASE + 4000 + SESSION_END_FADE_MS + 1, {
      slots: fading.slots,
    });
    expect(gone.agents.map((agent) => agent.id)).toEqual([ROOT_TWO, ROOT_THREE]);
    expect(gone.slots).toEqual({ [ROOT_TWO]: 1, [ROOT_THREE]: 2 });

    events.push(start(ROOT_FOUR, 4000 + SESSION_END_FADE_MS + 1000));
    const reused = deriveMap(events, BASE + 4000 + SESSION_END_FADE_MS + 2000, {
      slots: gone.slots,
    });
    expect(reused.slots).toEqual({ [ROOT_FOUR]: 0, [ROOT_TWO]: 1, [ROOT_THREE]: 2 });
  });

  it('keeps a pinned session in its slot when another session replaces an unpinned one', () => {
    const events = [start(ROOT, 0), start(ROOT_TWO, 1000), start(ROOT_THREE, 2000)];
    const before = deriveMap(events, BASE + 3000);
    expect(before.slots).toEqual({ [ROOT]: 0, [ROOT_TWO]: 1, [ROOT_THREE]: 2 });

    events.push(start(ROOT_FOUR, 4000));
    const after = deriveMap(events, BASE + 5000, {
      slots: before.slots,
      pinnedAgents: [ROOT_TWO],
    });

    expect(after.hiddenSessions.map((session) => session.id)).toEqual([ROOT]);
    expect(after.slots).toEqual({ [ROOT_FOUR]: 0, [ROOT_TWO]: 1, [ROOT_THREE]: 2 });
    expect(after.agents.map((agent) => agent.id)).toEqual([ROOT_FOUR, ROOT_TWO, ROOT_THREE]);
  });

  it('assigns slots deterministically on a fresh load by start time, then id', () => {
    const first = deriveMap(
      [start(ROOT_TWO, 0), start(ROOT, 0), start(ROOT_THREE, 100)],
      BASE + 1000,
    );
    const second = deriveMap(
      [start(ROOT, 0), start(ROOT_TWO, 0), start(ROOT_THREE, 100)],
      BASE + 1000,
    );

    expect(first.agents.map((agent) => agent.id)).toEqual([ROOT, ROOT_TWO, ROOT_THREE]);
    expect(first.slots).toEqual({ [ROOT]: 0, [ROOT_TWO]: 1, [ROOT_THREE]: 2 });
    expect(second.slots).toEqual(first.slots);
  });

  it('exposes display helpers', () => {
    expect(harnessDisplayName('claude-code')).toBe('Claude Code');
    expect(harnessDisplayName('hermes')).toBe('Hermes');
    expect(modelDisplayName('claude-opus-5-5')).toBe('opus-5-5');
    expect(modelDisplayName(null)).toBe('—');
    expect(providerTitle('deepseek')).toBe('DeepSeek');
  });
});

describe('focusState', () => {
  function sampleModel(): MapModel {
    return deriveMap(
      [
        start(ROOT, 0),
        start(ROOT_TWO, 100),
        start(CHILD, 200),
        makeEvent('session.start', {
          session: CHILD,
          parent_session: ROOT,
          ts: at(200),
          data: {},
        }),
        toolStart('Bash', 'b1', 300),
        toolEnd('Bash', 'b1', 400),
        modelEvent('model.request', 450, {
          provider: 'anthropic',
          class: 'turn',
        }),
        modelEvent('model.response', 500, {
          provider: 'anthropic',
          class: 'turn',
          tokens_per_s: 50,
        }),
        toolStart('mcp__search__query', 'q1', 600),
      ],
      BASE + 1000,
    );
  }

  it('does nothing when nothing is selected', () => {
    const focus = focusState(sampleModel(), null);
    expect(focus.active).toBe(false);
    expect(focus.nodes.size).toBe(0);
    expect(focus.spokes.size).toBe(0);
  });

  it('links an agent to its children, stations and spokes', () => {
    const model = sampleModel();
    const focus = focusState(model, { kind: 'agent', session: ROOT });

    expect(focus.nodes.has(`agent:${ROOT}`)).toBe(true);
    expect(focus.nodes.has(`agent:${CHILD}`)).toBe(true);
    expect(focus.nodes.has(`station:${ROOT}:shell`)).toBe(true);
    expect(focus.nodes.has('model:anthropic')).toBe(true);
    expect(focus.nodes.has('mcp:search')).toBe(true);
    expect(focus.nodes.has(`agent:${ROOT_TWO}`)).toBe(false);
    expect(focus.nodes.has('hub')).toBe(false);
    expect(focus.spokes.size).toBeGreaterThan(0);
  });

  it('links a station to its agent and the child to its parent', () => {
    const model = sampleModel();
    const station = focusState(model, {
      kind: 'station',
      session: ROOT,
      station: 'shell',
    });
    expect(station.nodes.has(`station:${ROOT}:shell`)).toBe(true);
    expect(station.nodes.has(`agent:${ROOT}`)).toBe(true);

    const child = focusState(model, { kind: 'agent', session: CHILD });
    expect(child.nodes.has(`agent:${CHILD}`)).toBe(true);
    expect(child.nodes.has(`agent:${ROOT}`)).toBe(true);
    expect(child.spokes.has(`child:${CHILD}`)).toBe(true);
  });

  it('links the hub band to every model and MCP station and its spokes', () => {
    const model = sampleModel();
    const focus = focusState(model, { kind: 'hub' });

    expect(focus.nodes.has('hub')).toBe(true);
    expect(focus.nodes.has('model:anthropic')).toBe(true);
    expect(focus.nodes.has('mcp:search')).toBe(true);
    expect(focus.nodes.has(`agent:${ROOT}`)).toBe(true);
    expect(focus.nodes.has(`station:${ROOT}:shell`)).toBe(false);

    const hubSpokes = model.spokes.filter(
      (spoke) => spoke.stationKey.startsWith('model:') || spoke.stationKey.startsWith('mcp:'),
    );
    for (const spoke of hubSpokes) {
      expect(focus.spokes.has(spoke.key)).toBe(true);
    }
  });

  it('uses nodeKey for the selected node', () => {
    const model = sampleModel();
    const focus = focusState(model, { kind: 'model', provider: 'anthropic' });
    expect(focus.nodes.has(nodeKey({ kind: 'model', provider: 'anthropic' }))).toBe(true);
    expect(focus.nodes.has('hub')).toBe(true);
  });
});

describe('mock scenario coverage', () => {
  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('shows every map element at some point in one loop', () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));

    const hub = new MockHub({ loop: false });
    const events: CrucibleEvent[] = [];
    hub.subscribe((raw) => {
      const parsed = parseEvent(raw);
      if (parsed.ok) {
        events.push(parsed.event);
      }
    });

    const seen = {
      child: false,
      subagents: false,
      mcp: false,
      failure: false,
      longGeneration: false,
    };

    vi.advanceTimersByTime(300);
    for (let elapsed = 0; elapsed <= SCENARIO_DURATION_MS; elapsed += 100) {
      vi.advanceTimersByTime(100);
      const model = deriveMap(events, Date.now());
      if (model.agents.some((agent) => agent.children.length > 0)) {
        seen.child = true;
      }
      if (model.agents.some((agent) => agent.runningSubagents > 0)) {
        seen.subagents = true;
      }
      if (model.stations.some((station) => station.kind === 'mcp')) {
        seen.mcp = true;
      }
      if (model.stations.some((station) => station.errorBadge > 0)) {
        seen.failure = true;
      }
      if (model.longGenerations.length > 0) {
        seen.longGeneration = true;
      }
    }

    expect(seen).toEqual({
      child: true,
      subagents: true,
      mcp: true,
      failure: true,
      longGeneration: true,
    });

    hub.close();
  });
});
