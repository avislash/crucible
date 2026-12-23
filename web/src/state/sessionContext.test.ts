import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { EventStoreStats } from './eventStore';
import type { CrucibleEvent, EventKind } from '../api/event';
import { StreamHub, type HubSocket, type StreamHubOptions } from '../api/hub/streamHub';
import { parseEvent } from '../api/validate';
import { deriveApprovalBoard } from '../approvals/derive';
import { inspectNode } from '../inspector/inspect';
import { deriveMapFromAggregates } from '../map/derive';
import { deriveAgentsFromAggregates, deriveContext } from '../phone/derive';
import { EventStore } from './eventStore';
import { deriveHeaderStats, SessionAggregateStore } from './sessionAggregates';
import { isGatewayEvent } from './sessionIdentity';
import {
  accumulateSessionModel,
  assertDisplayableModelState,
  assertTurnModelCallForDisplay,
  effectiveModel,
  emptySessionModelState,
  modelDisplay,
  recordHookModel,
  recordTurnCall,
} from './sessionModel';
import { selectSessions } from './selectors';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

function encodeBase32(value: number, length: number): string {
  let out = '';
  let current = value;
  for (let index = 0; index < length; index += 1) {
    out = `${ID_CHARS[current % ID_CHARS.length] ?? '0'}${out}`;
    current = Math.floor(current / ID_CHARS.length);
  }
  return out;
}

type Listener = (event: Event) => void;

class FakeSocket implements HubSocket {
  static instances: FakeSocket[] = [];

  readonly url: string;
  private readonly listeners = new Map<string, Set<Listener>>();

  constructor(url: string) {
    this.url = url;
    FakeSocket.instances.push(this);
  }

  close(): void {
    // No-op for these tests.
  }

  addEventListener(type: string, listener: Listener): void {
    let listeners = this.listeners.get(type);
    if (listeners === undefined) {
      listeners = new Set<Listener>();
      this.listeners.set(type, listeners);
    }
    listeners.add(listener);
  }

  removeEventListener(type: string, listener: Listener): void {
    this.listeners.get(type)?.delete(listener);
  }

  open(): void {
    this.emit('open', new Event('open'));
  }

  message(data: string): void {
    this.emit('message', { data } as MessageEvent);
  }

  private emit(type: string, event: Event): void {
    for (const listener of [...(this.listeners.get(type) ?? [])]) {
      listener(event);
    }
  }
}

const NOW = Date.parse('2026-12-20T15:20:00.000Z');
const HOOK = 'cs_0123456789abcdef';
const CLAUDE_ID = '11111111-2222-4333-8444-555555555555';
const GATEWAY = `cc_${CLAUDE_ID}`;

interface RawInput {
  readonly ts: number;
  readonly kind: EventKind;
  readonly session: string;
  readonly source: string;
  readonly data: Readonly<Record<string, unknown>>;
}

function buildRawEvent(input: RawInput, index: number): Readonly<Record<string, unknown>> {
  return {
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(input.ts).toISOString(),
    machine: 'laptop',
    session: input.session,
    parent_session: null,
    harness: 'claude-code',
    kind: input.kind,
    source: input.source,
    target: '',
    data: input.data,
  };
}

function buildRawEvents(inputs: readonly RawInput[]): readonly Readonly<Record<string, unknown>>[] {
  return inputs.map((input, index) => buildRawEvent(input, index));
}

function toEvents(inputs: readonly RawInput[]): readonly CrucibleEvent[] {
  return buildRawEvents(inputs).map((raw) => {
    const parsed = parseEvent(raw);
    if (!parsed.ok) {
      throw new Error(parsed.error);
    }
    return parsed.event;
  });
}

interface LiveStream {
  readonly store: EventStore;
  send(inputs: readonly RawInput[]): void;
  close(): void;
}

function openLiveStream(): LiveStream {
  FakeSocket.instances = [];
  const options: StreamHubOptions = {
    WebSocket: FakeSocket,
    location: { protocol: 'http:', host: '127.0.0.1:5173' },
    random: () => 0.5,
    fetch: () => Promise.reject(new Error('not used')),
  };
  const hub = new StreamHub(options);
  const store = new EventStore();
  hub.subscribe((raw) => {
    store.add(raw);
  });
  const socket = FakeSocket.instances[0];
  expect(socket).toBeDefined();
  if (socket === undefined) {
    hub.close();
    throw new Error('no socket');
  }
  socket.open();
  let seq = 0;
  let index = 0;
  return {
    store,
    send(inputs: readonly RawInput[]): void {
      for (const input of inputs) {
        seq += 1;
        socket.message(JSON.stringify({ seq, event: buildRawEvent(input, index) }));
        index += 1;
      }
    },
    close(): void {
      hub.close();
    },
  };
}

async function feedThroughHub(
  inputs: readonly RawInput[],
  now: number,
): Promise<{
  readonly store: EventStore;
  readonly map: ReturnType<typeof deriveMapFromAggregates>;
}> {
  FakeSocket.instances = [];
  const options: StreamHubOptions = {
    WebSocket: FakeSocket,
    location: { protocol: 'http:', host: '127.0.0.1:5173' },
    random: () => 0.5,
    fetch: () => Promise.reject(new Error('not used')),
  };
  const hub = new StreamHub(options);
  const store = new EventStore();
  hub.subscribe((raw) => {
    store.add(raw);
  });
  const socket = FakeSocket.instances[0];
  expect(socket).toBeDefined();
  if (socket === undefined) {
    hub.close();
    throw new Error('no socket');
  }
  socket.open();
  let seq = 0;
  for (const raw of buildRawEvents(inputs)) {
    seq += 1;
    socket.message(JSON.stringify({ seq, event: raw }));
  }
  await vi.advanceTimersByTimeAsync(100);
  expect(store.stats().invalid).toBe(0);
  expect(store.stats().duplicates).toBe(0);
  const snapshot = store.getAggregateSnapshot(now);
  const map = deriveMapFromAggregates(snapshot, now);
  hub.close();
  return { store, map };
}

function hookStart(ts: number, model?: string): RawInput {
  return {
    ts,
    kind: 'session.start',
    session: HOOK,
    source: 'claude',
    data: {
      claude_session_id: CLAUDE_ID,
      cwd: '/work/example',
      hook_event_name: 'SessionStart',
      ...(model === undefined ? {} : { model }),
    },
  };
}

function gatewayResponse(
  ts: number,
  modelClass: string,
  model: string,
  contextTokens: number,
  contextWindow: number,
): RawInput {
  return {
    ts,
    kind: 'model.response',
    session: GATEWAY,
    source: 'gateway',
    data: {
      claude_session_id: CLAUDE_ID,
      class: modelClass,
      model,
      provider: 'anthropic',
      tokens_in: 10,
      tokens_out: 5,
      context_tokens: contextTokens,
      context_window: contextWindow,
    },
  };
}

function input(
  ts: number,
  modelClass: string,
  model: string,
  contextTokens: number,
  contextWindow: number,
) {
  return { ts, modelClass, model, contextTokens, contextWindow };
}

describe('session displayed context and model', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(NOW);
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('shows the main model context in the table sequence with gateway events before and after session.start', async () => {
    const minute = 60_000;
    const start = hookStart(NOW - 20 * minute, 'claude-opus-5-5');
    const tableInputs = [
      input(NOW - 12 * minute, 'turn', 'claude-opus-5-5', 737032, 1_000_000),
      input(NOW - 10 * minute, 'turn', 'claude-mythos-5-2', 167113, 1_000_000),
      input(NOW - 6 * minute, 'other', 'claude-mythos-5-2', 78849, 200_000),
      input(NOW - 5 * minute, 'other', 'claude-haiku-5-5', 1500, 200_000),
    ];

    const gatewayEvents = tableInputs.map((entry) =>
      gatewayResponse(
        entry.ts,
        entry.modelClass,
        entry.model,
        entry.contextTokens,
        entry.contextWindow,
      ),
    );

    // Later other and mythos turn calls may arrive in either order.
    const firstGateway = gatewayEvents[3];
    expect(firstGateway).toBeDefined();
    if (firstGateway === undefined) {
      return;
    }
    for (const order of [
      [0, 1, 2],
      [1, 2, 0],
      [2, 1, 0],
    ] as const) {
      // One gateway event arrives before the hook session.start, the rest after.
      const inputs: RawInput[] = [firstGateway, start];
      for (const index of order) {
        const gatewayEvent = gatewayEvents[index];
        expect(gatewayEvent).toBeDefined();
        if (gatewayEvent !== undefined) {
          inputs.push(gatewayEvent);
        }
      }

      const { map, store } = await feedThroughHub(inputs, NOW);
      const snapshot = store.getAggregateSnapshot(NOW);
      const session = snapshot.sessions.get(HOOK);
      expect(session?.contextTokens).toBe(737032);
      expect(session?.contextWindow).toBe(1_000_000);
      expect(session?.modelLabel).toBe('claude-opus-5-5');
      // Every turn and side call still counts toward today's tokens.
      expect(deriveHeaderStats(snapshot, NOW).tokensToday).toBe((10 + 5) * 4);

      const agent = map.agents.find((entry) => entry.id === HOOK);
      expect(agent).toBeDefined();
      expect(agent?.contextPercent).toBe(74);
      expect(agent?.model).toBe('claude-opus-5-5');
    }
  });

  it('follows a model switch started by a new session.start', async () => {
    const minute = 60_000;
    const inputs: RawInput[] = [
      hookStart(NOW - 20 * minute, 'claude-opus-5-5'),
      gatewayResponse(NOW - 19 * minute, 'turn', 'claude-opus-5-5', 737032, 1_000_000),
      hookStart(NOW - 15 * minute, 'claude-sonnet-5-5'),
      gatewayResponse(NOW - 14 * minute, 'turn', 'claude-sonnet-5-5', 500_000, 1_000_000),
      // A straggling call on the old model must not take the label or context back.
      gatewayResponse(NOW - 13 * minute, 'turn', 'claude-opus-5-5', 100_000, 1_000_000),
    ];

    const { map, store } = await feedThroughHub(inputs, NOW);
    const session = store.getAggregateSnapshot(NOW).sessions.get(HOOK);
    expect(session?.contextTokens).toBe(500_000);
    expect(session?.modelLabel).toBe('claude-sonnet-5-5');

    const agent = map.agents.find((entry) => entry.id === HOOK);
    expect(agent?.contextPercent).toBe(50);
    expect(agent?.model).toBe('claude-sonnet-5-5');
  });

  it('uses the largest-context turn model when session.start has no model', async () => {
    const minute = 60_000;
    const inputs: RawInput[] = [
      hookStart(NOW - 20 * minute),
      gatewayResponse(NOW - 15 * minute, 'turn', 'claude-opus-5-5', 737032, 1_000_000),
      gatewayResponse(NOW - 10 * minute, 'turn', 'claude-mythos-5-2', 167113, 1_000_000),
      gatewayResponse(NOW - 5 * minute, 'other', 'claude-haiku-5-5', 1500, 200_000),
    ];

    const { map, store } = await feedThroughHub(inputs, NOW);
    const session = store.getAggregateSnapshot(NOW).sessions.get(HOOK);
    expect(session?.contextTokens).toBe(737032);
    expect(session?.contextWindow).toBe(1_000_000);
    expect(session?.modelLabel).toBe('claude-opus-5-5');

    const agent = map.agents.find((entry) => entry.id === HOOK);
    expect(agent?.contextPercent).toBe(74);
    expect(agent?.model).toBe('claude-opus-5-5');
  });

  it('keeps magus2 at opus 73% through 40 minutes of helper-only calls', async () => {
    const minute = 60_000;
    const feed = openLiveStream();
    let clock = NOW;
    const advanceTo = async (target: number): Promise<void> => {
      const delta = target - clock;
      if (delta > 0) {
        await vi.advanceTimersByTimeAsync(delta);
        clock = target;
      }
    };
    const expectNeverHelper = (label: string): void => {
      const snapshot = feed.store.getAggregateSnapshot(clock);
      const map = deriveMapFromAggregates(snapshot, clock);
      const agent = map.agents.find((entry) => entry.id === HOOK);
      if (agent === undefined) {
        // Faded out or evicted: nothing on the map is acceptable.
        return;
      }
      expect(agent.model, label).toBe('claude-opus-5-5');
      expect(agent.model, label).not.toBe('claude-haiku-5-5');
      expect(agent.contextPercent, label).toBe(74);
      expect(agent.contextPercent, label).not.toBe(4);
    };

    feed.send([hookStart(clock, 'claude-opus-5-5')]);
    await advanceTo(clock + minute);
    feed.send([gatewayResponse(clock, 'turn', 'claude-opus-5-5', 737032, 1_000_000)]);
    await advanceTo(clock + minute);
    feed.send([gatewayResponse(clock, 'turn', 'claude-opus-5-5', 737032, 1_000_000)]);
    await vi.advanceTimersByTimeAsync(0);
    expectNeverHelper('after opus turns');

    // 40 minutes of only helper calls, sampled every minute.
    for (let minuteIndex = 1; minuteIndex <= 40; minuteIndex += 1) {
      await advanceTo(clock + minute);
      if (minuteIndex % 2 === 0) {
        feed.send([gatewayResponse(clock, 'other', 'claude-haiku-5-5', 1500, 200_000)]);
        if (minuteIndex % 8 === 0) {
          feed.send([gatewayResponse(clock, 'title', 'claude-haiku-5-5', 40000, 200_000)]);
          feed.send([gatewayResponse(clock, 'quota', 'claude-haiku-5-5', 2000, 200_000)]);
        }
      }
      await vi.advanceTimersByTimeAsync(0);
      expectNeverHelper(`minute ${minuteIndex}`);
    }

    await advanceTo(clock + minute);
    feed.send([gatewayResponse(clock, 'turn', 'claude-opus-5-5', 737032, 1_000_000)]);
    await vi.advanceTimersByTimeAsync(0);
    expectNeverHelper('after final opus turn');
    const agent = deriveMapFromAggregates(
      feed.store.getAggregateSnapshot(clock),
      clock,
    ).agents.find((entry) => entry.id === HOOK);
    expect(agent?.model).toBe('claude-opus-5-5');
    expect(agent?.contextPercent).toBe(74);
    feed.close();
  });

  it('keeps the main model and context after idle eviction and a helper-only restore', async () => {
    const minute = 60_000;
    const feed = openLiveStream();
    let clock = NOW;
    feed.send([hookStart(clock, 'claude-opus-5-5')]);
    clock += minute;
    await vi.advanceTimersByTimeAsync(minute);
    feed.send([gatewayResponse(clock, 'turn', 'claude-opus-5-5', 737032, 1_000_000)]);
    await vi.advanceTimersByTimeAsync(0);

    // Idle past the 30-minute fade start and the 32-minute eviction window.
    for (let step = 0; step < 34; step += 1) {
      clock += minute;
      await vi.advanceTimersByTimeAsync(minute);
      feed.store.getAggregateSnapshot(clock);
    }
    expect(feed.store.getAggregateSnapshot(clock).sessions.has(HOOK)).toBe(false);

    // A helper-only call restores the session from its retained identity.
    feed.send([gatewayResponse(clock, 'other', 'claude-haiku-5-5', 1500, 200_000)]);
    await vi.advanceTimersByTimeAsync(0);
    const snapshot = feed.store.getAggregateSnapshot(clock);
    const session = snapshot.sessions.get(HOOK);
    expect(session).toBeDefined();
    expect(session?.modelLabel).toBe('claude-opus-5-5');
    expect(session?.contextTokens).toBe(737032);
    expect(session?.contextWindow).toBe(1_000_000);
    const agent = deriveMapFromAggregates(snapshot, clock).agents.find(
      (entry) => entry.id === HOOK,
    );
    expect(agent?.model).toBe('claude-opus-5-5');
    expect(agent?.contextPercent).toBe(74);
    expect(agent?.model).not.toBe('claude-haiku-5-5');
    feed.close();
  });

  it('keeps forge at 89% opus when session.start is older than the 5,000-event window', async () => {
    const minute = 60_000;
    const feed = openLiveStream();
    let clock = NOW;
    feed.send([hookStart(clock, 'claude-opus-5-5')]);

    const otherInputs: RawInput[] = [];
    for (let index = 0; index < 5500; index += 1) {
      const session = `cs_${(0x1000 + (index % 4)).toString(16).padStart(16, '0')}`;
      otherInputs.push({
        ts: NOW + Math.floor(((index + 1) / 5500) * 30 * minute),
        kind: 'prompt',
        session,
        source: 'claude',
        data: { prompt: `other ${index}` },
      });
    }
    feed.send(otherInputs);
    await vi.advanceTimersByTimeAsync(0);

    const raw = feed.store.getSnapshot();
    expect(raw.some((event) => event.kind === 'session.start' && event.session === HOOK)).toBe(
      false,
    );
    expect(feed.store.stats().evicted).toBeGreaterThan(0);

    const expectOpus = (label: string): void => {
      const snapshot = feed.store.getAggregateSnapshot(clock);
      const map = deriveMapFromAggregates(snapshot, clock);
      const agent = map.agents.find((entry) => entry.id === HOOK);
      expect(agent, label).toBeDefined();
      expect(agent?.model, label).toBe('claude-opus-5-5');
      expect(agent?.contextPercent, label).toBe(89);
      expect(agent?.model, label).not.toBe('claude-haiku-5-5');
      expect(agent?.contextPercent, label).not.toBe(4);
    };

    // Advance past fade and idle eviction, evicting the aggregate.
    await vi.advanceTimersByTimeAsync(33 * minute);
    clock += 33 * minute;
    expect(feed.store.getAggregateSnapshot(clock).sessions.has(HOOK)).toBe(false);

    feed.send([gatewayResponse(clock, 'turn', 'claude-opus-5-5', 890000, 1_000_000)]);
    await vi.advanceTimersByTimeAsync(0);
    expectOpus('after opus turn');

    // Helper calls afterwards must not replace the main model or context.
    for (let step = 1; step <= 20; step += 1) {
      await vi.advanceTimersByTimeAsync(2 * minute);
      clock += 2 * minute;
      feed.send([gatewayResponse(clock, 'other', 'claude-haiku-5-5', 1500, 200_000)]);
      if (step % 5 === 0) {
        feed.send([gatewayResponse(clock, 'title', 'claude-haiku-5-5', 40000, 200_000)]);
      }
      await vi.advanceTimersByTimeAsync(0);
      expectOpus(`after helper ${step}`);
    }
    feed.close();
  });

  it('shows no model and no context when a session only ever had helper calls', async () => {
    const minute = 60_000;
    const feed = openLiveStream();
    let clock = NOW;
    feed.send([hookStart(clock)]);

    for (let minuteIndex = 1; minuteIndex <= 40; minuteIndex += 1) {
      await vi.advanceTimersByTimeAsync(minute);
      clock += minute;
      if (minuteIndex % 2 === 0) {
        feed.send([gatewayResponse(clock, 'other', 'claude-haiku-5-5', 1500, 200_000)]);
        if (minuteIndex % 10 === 0) {
          feed.send([gatewayResponse(clock, 'quota', 'claude-haiku-5-5', 2000, 200_000)]);
        }
      }
      await vi.advanceTimersByTimeAsync(0);
      const snapshot = feed.store.getAggregateSnapshot(clock);
      const session = snapshot.sessions.get(HOOK);
      if (session !== undefined) {
        expect(session.modelLabel).toBeNull();
        expect(session.startedModel).toBeNull();
        expect(session.contextTokens).toBeNull();
        expect(session.contextWindow).toBeNull();
      }
      const agent = deriveMapFromAggregates(snapshot, clock).agents.find(
        (entry) => entry.id === HOOK,
      );
      if (agent !== undefined) {
        expect(agent.model).toBeNull();
        expect(agent.contextPercent).toBeNull();
      }
    }

    feed.send([gatewayResponse(clock, 'other', 'claude-haiku-5-5', 1500, 200_000)]);
    await vi.advanceTimersByTimeAsync(0);
    const snapshot = feed.store.getAggregateSnapshot(clock);
    const agent = deriveMapFromAggregates(snapshot, clock).agents.find(
      (entry) => entry.id === HOOK,
    );
    expect(agent).toBeDefined();
    expect(agent?.model).toBeNull();
    expect(agent?.contextPercent).toBeNull();
    feed.close();
  });

  it('never lets a non-turn model call reach any display path', () => {
    const minute = 60_000;
    const inputs: RawInput[] = [
      hookStart(NOW, 'claude-opus-5-5'),
      gatewayResponse(NOW + minute, 'turn', 'claude-opus-5-5', 737032, 1_000_000),
      gatewayResponse(NOW + 2 * minute, 'other', 'claude-haiku-5-5', 1500, 200_000),
      gatewayResponse(NOW + 3 * minute, 'title', 'claude-haiku-5-5', 40000, 200_000),
      gatewayResponse(NOW + 4 * minute, 'quota', 'claude-haiku-5-5', 2000, 200_000),
      {
        ts: NOW + 4 * minute + 30_000,
        kind: 'approval.request',
        session: HOOK,
        source: 'claude',
        data: { approval_id: 'a1', action: 'push', rule: 'git', tool: 'Bash' },
      },
    ];
    const events = toEvents(inputs);
    const now = NOW + 5 * minute;

    const state = emptySessionModelState();
    for (const event of events) {
      accumulateSessionModel(state, event, Date.parse(event.ts), {
        gateway: isGatewayEvent(event),
      });
    }
    expect(modelDisplay(state).model).toBe('claude-opus-5-5');
    expect(modelDisplay(state).context?.tokens).toBe(737032);

    expect(selectSessions(events)[0]?.model).toBe('claude-opus-5-5');

    const store = new SessionAggregateStore();
    for (const event of events) {
      store.add(event);
    }
    const snapshot = store.snapshot(now);
    const map = deriveMapFromAggregates(snapshot, now);
    expect(map.agents[0]?.model).toBe('claude-opus-5-5');
    expect(map.agents[0]?.contextPercent).toBe(74);

    expect(deriveContext(events, HOOK).percent).toBe(74);

    const phoneAgents = deriveAgentsFromAggregates(snapshot, events, now);
    expect(phoneAgents[0]?.model).toBe('claude-opus-5-5');
    expect(phoneAgents[0]?.percent).toBe(74);

    const board = deriveApprovalBoard(events);
    expect(board.pending[0]?.model).toBe('claude-opus-5-5');

    const stats: EventStoreStats = { invalid: 0, duplicates: 0, evicted: 0 };
    const detail = inspectNode(events, { kind: 'agent', session: HOOK }, stats);
    expect(detail.rows.find((row) => row.label === 'Model')?.value).toBe('claude-opus-5-5');
    expect(detail.rows.find((row) => row.label === 'Context')?.value).toBe('74% of window');
  });

  it('asserts display reads reject non-turn calls and non-turn readings', () => {
    const turnEvent = toEvents([
      gatewayResponse(NOW, 'turn', 'claude-opus-5-5', 737032, 1_000_000),
    ])[0];
    const helperEvent = toEvents([
      gatewayResponse(NOW, 'other', 'claude-haiku-5-5', 1500, 200_000),
    ])[0];
    expect(turnEvent).toBeDefined();
    expect(helperEvent).toBeDefined();
    if (turnEvent === undefined || helperEvent === undefined) {
      return;
    }

    const state = emptySessionModelState();
    expect(recordTurnCall(state, helperEvent, NOW)).toBe(false);
    expect(recordHookModel(state, helperEvent, NOW)).toBe(false);
    accumulateSessionModel(state, helperEvent, NOW, { gateway: true });
    expect(state.models.size).toBe(0);
    expect(state.lastTurnModel).toBeNull();
    expect(modelDisplay(state)).toEqual({ model: null, modelLabelAt: 0, context: null });

    expect(recordTurnCall(state, turnEvent, NOW)).toBe(true);
    expect(modelDisplay(state).model).toBe('claude-opus-5-5');
    expect(modelDisplay(state).context?.tokens).toBe(737032);

    const nonTurnState = emptySessionModelState();
    const bogus = { tokens: 1500, window: 200_000, at: NOW, turn: false };
    nonTurnState.models.set('claude-haiku-5-5', { latest: bogus, largest: bogus });
    expect(() => {
      assertDisplayableModelState(nonTurnState);
    }).toThrow(/non-turn/);
    expect(() => modelDisplay(nonTurnState)).toThrow(/non-turn/);
    expect(() => effectiveModel(nonTurnState)).toThrow(/non-turn/);
    expect(() => {
      assertTurnModelCallForDisplay(helperEvent);
    }).toThrow(/non-turn/);
    expect(() => {
      assertTurnModelCallForDisplay(turnEvent);
    }).not.toThrow();
  });
});
