import { afterEach, describe, expect, it, vi } from 'vitest';
import type { CrucibleEvent, EventKind } from '../api/event';
import { deriveMapFromAggregates } from '../map/derive';
import { deriveFeed, type FeedRowItem } from '../feed/derive';
import { deriveAgents } from '../phone/derive';
import { deriveSessionRows as derivePhoneSessionRows } from '../phone/derive';
import { deriveSessionRows } from '../sessions/derive';
import { EventStore } from './eventStore';
import { selectSessions } from './selectors';
import { deriveHeaderStats, SessionAggregateStore } from './sessionAggregates';

const HOSTED = 'cs_7cac6b7019238c66';
const CLAUDE_OLD = 'dad6ce7a-1111-4111-8111-111111111111';
const CLAUDE_CURRENT = '65d5925a-2222-4222-8222-222222222222';
const CONVERSATION_OLD = `cc_${CLAUDE_OLD}`;
const CONVERSATION_CURRENT = `cc_${CLAUDE_CURRENT}`;
const TINY = 'cc_d0ac0000-3333-4333-8333-333333333333';

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const BASE = Date.parse('2026-12-17T10:00:00.000Z');
const OLD_END = Date.parse('2026-12-20T19:06:00.000Z');
const CURRENT_START = Date.parse('2026-12-20T20:58:00.000Z');
const NOW = Date.parse('2026-12-21T19:06:00.000Z');

let sequence = 0;

function at(ms: number): string {
  return new Date(ms).toISOString();
}

function event(
  kind: EventKind,
  ts: number,
  overrides: {
    readonly session?: string;
    readonly parent_session?: string | null;
    readonly source?: string;
    readonly target?: string;
    readonly data?: Readonly<Record<string, unknown>>;
  } = {},
): CrucibleEvent {
  sequence += 1;
  return {
    v: 1,
    id: `evt_relaunch_${sequence}`,
    ts: at(ts),
    machine: 'laptop',
    session: overrides.session ?? HOSTED,
    parent_session: overrides.parent_session ?? null,
    harness: 'claude-code',
    kind,
    source: overrides.source ?? 'claude',
    target: overrides.target ?? '',
    data: overrides.data ?? {},
  };
}

function realExampleEvents(): readonly CrucibleEvent[] {
  const events: CrucibleEvent[] = [
    event('session.start', BASE, {
      data: { cwd: '/work/magus2', model: 'claude-sonnet-4-5' },
    }),
    event('prompt', BASE + 5 * MINUTE, { data: { prompt: 'first', origin: 'user' } }),
    event('turn.end', OLD_END, { data: { last_assistant_message: 'old done' } }),

    event('session.start', OLD_END, {
      session: CONVERSATION_OLD,
      parent_session: HOSTED,
      data: { claude_session_id: CLAUDE_OLD, cwd: '/work/magus2', model: 'claude-sonnet-4-5' },
    }),
    event('prompt', OLD_END + 1000, {
      session: CONVERSATION_OLD,
      data: { claude_session_id: CLAUDE_OLD, prompt: 'second', origin: 'user' },
    }),
    event('tool.start', OLD_END + 2000, {
      session: CONVERSATION_OLD,
      target: 'Bash',
      data: { claude_session_id: CLAUDE_OLD, tool: 'Bash', tool_use_id: 'old-tool' },
    }),
    event('tool.end', OLD_END + 3000, {
      session: CONVERSATION_OLD,
      target: 'Bash',
      data: { claude_session_id: CLAUDE_OLD, tool: 'Bash', tool_use_id: 'old-tool' },
    }),
    event('turn.end', OLD_END + 4000, {
      session: CONVERSATION_OLD,
      data: { claude_session_id: CLAUDE_OLD, last_assistant_message: 'old conversation' },
    }),

    event('session.start', CURRENT_START, {
      session: CONVERSATION_CURRENT,
      parent_session: HOSTED,
      data: {
        claude_session_id: CLAUDE_CURRENT,
        cwd: '/work/magus2',
        model: 'claude-opus-5-5',
      },
    }),
    event('prompt', CURRENT_START + 1000, {
      session: CONVERSATION_CURRENT,
      data: { claude_session_id: CLAUDE_CURRENT, prompt: 'current', origin: 'user' },
    }),
    event('model.request', CURRENT_START + 2000, {
      session: CONVERSATION_CURRENT,
      source: 'gateway',
      data: {
        claude_session_id: CLAUDE_CURRENT,
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        class: 'turn',
        prompt_id: 'p-current',
      },
    }),
    event('model.response', CURRENT_START + 3000, {
      session: CONVERSATION_CURRENT,
      source: 'gateway',
      data: {
        claude_session_id: CLAUDE_CURRENT,
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        class: 'turn',
        tokens_in: 100,
        tokens_out: 50,
        context_tokens: 780_000,
        context_window: 1_000_000,
        tokens_per_s: 55,
        prompt_id: 'p-current',
      },
    }),
    event('tool.start', NOW - 2000, {
      session: CONVERSATION_CURRENT,
      target: 'Bash',
      data: {
        claude_session_id: CLAUDE_CURRENT,
        tool: 'Bash',
        tool_use_id: 'current-tool',
        input: { command: 'go test ./...' },
      },
    }),
    event('turn.end', NOW - 1000, {
      session: CONVERSATION_CURRENT,
      data: { claude_session_id: CLAUDE_CURRENT, last_assistant_message: 'still working' },
    }),
  ];
  return events;
}

function storeAt(events: readonly CrucibleEvent[], now: number): SessionAggregateStore {
  const store = new SessionAggregateStore();
  for (const item of events) {
    store.add(item);
  }
  store.snapshot(now);
  return store;
}

describe('relaunched conversations of a hosted session', () => {
  it('keeps the hosted session on the map with the current conversation context and model', () => {
    const events = realExampleEvents();
    const store = storeAt(events, NOW);
    const snapshot = store.snapshot(NOW);

    expect(snapshot.sessions.has(HOSTED)).toBe(true);
    expect(snapshot.sessions.has(CONVERSATION_OLD)).toBe(false);
    expect(snapshot.sessions.has(CONVERSATION_CURRENT)).toBe(false);
    expect(deriveHeaderStats(snapshot, NOW).activeAgents).toBe(1);

    const model = deriveMapFromAggregates(snapshot, NOW);
    expect(model.agents).toHaveLength(1);
    const agent = model.agents[0];
    expect(agent?.id).toBe(HOSTED);
    expect(agent?.label).toBe('magus2 · 7cac');
    expect(agent?.model).toBe('claude-opus-5-5');
    expect(agent?.contextPercent).toBe(78);
    expect(agent?.lastActivity).toBe(NOW - 1000);
    expect(agent?.children).toHaveLength(0);
  });

  it('fades the hosted session thirty minutes after its conversation goes idle', () => {
    const events = realExampleEvents();
    const idleAt = NOW - 1000;
    const aliveStore = storeAt(events, idleAt + 30 * MINUTE);
    const alive = deriveMapFromAggregates(
      aliveStore.snapshot(idleAt + 30 * MINUTE),
      idleAt + 30 * MINUTE,
    );
    expect(alive.agents).toHaveLength(1);
    expect(alive.agents[0]?.opacity).toBe(1);

    const fadingAt = idleAt + 31 * MINUTE;
    const fadingStore = storeAt(events, fadingAt);
    const fading = deriveMapFromAggregates(fadingStore.snapshot(fadingAt), fadingAt);
    expect(fading.agents).toHaveLength(1);
    expect(fading.agents[0]?.opacity).toBeLessThan(1);

    const goneAt = idleAt + 32 * MINUTE + 1000;
    const goneStore = storeAt(events, goneAt);
    const gone = deriveMapFromAggregates(goneStore.snapshot(goneAt), goneAt);
    expect(gone.agents).toHaveLength(0);
  });

  it('leaves the root unchanged for a session.end-only child', () => {
    const events = [
      event('session.start', BASE, { data: { cwd: '/work/magus2', model: 'claude-opus-5-5' } }),
      event('prompt', BASE + 1000, { data: { prompt: 'hello', origin: 'user' } }),
      event('session.end', BASE + 2000, {
        session: TINY,
        parent_session: HOSTED,
        data: {},
      }),
    ];
    const now = BASE + 60_000;
    const store = storeAt(events, now);
    const snapshot = store.snapshot(now);
    const model = deriveMapFromAggregates(snapshot, now);

    expect(model.agents).toHaveLength(1);
    expect(model.agents[0]?.id).toBe(HOSTED);
    expect(model.agents[0]?.lastActivity).toBe(BASE + 1000);
    expect(model.agents[0]?.model).toBe('claude-opus-5-5');
    expect(snapshot.sessions.get(HOSTED)?.lastActivity).toBe(BASE + 1000);
  });

  it('lists one active hosted session on the Sessions page, phone home and terminal fallback', () => {
    const events = realExampleEvents();
    const sessions = selectSessions(events);
    expect(sessions.map((session) => session.id)).toEqual([HOSTED]);
    expect(sessions[0]?.active).toBe(true);
    expect(sessions[0]?.model).toBe('claude-opus-5-5');

    const rows = deriveSessionRows(events, NOW);
    expect(rows.filter((row) => row.id === HOSTED)).toHaveLength(1);
    expect(rows.some((row) => row.id === CONVERSATION_CURRENT)).toBe(false);
    expect(rows.find((row) => row.id === HOSTED)?.active).toBe(true);

    const phoneRows = derivePhoneSessionRows(events, NOW);
    expect(phoneRows.running.map((row) => row.id)).toEqual([HOSTED]);
    expect(phoneRows.past).toHaveLength(0);

    const agents = deriveAgents(events, NOW);
    expect(agents.map((agent) => agent.session)).toEqual([HOSTED]);
    expect(agents[0]?.percent).toBe(78);
    expect(agents[0]?.model).toBe('claude-opus-5-5');
    expect(agents[0]?.doing).toBe('Running go test ./...');
  });
});

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
let rawSequence = 0;

function encodeBase32(value: number, length: number): string {
  let out = '';
  let current = value;
  for (let index = 0; index < length; index += 1) {
    out = `${ID_CHARS[current % ID_CHARS.length] ?? '0'}${out}`;
    current = Math.floor(current / ID_CHARS.length);
  }
  return out;
}

function rawEvent(
  kind: EventKind,
  ts: number,
  overrides: {
    readonly session?: string;
    readonly parent_session?: string | null;
    readonly source?: string;
    readonly target?: string;
    readonly data?: Readonly<Record<string, unknown>>;
  } = {},
): Readonly<Record<string, unknown>> {
  rawSequence += 1;
  return {
    v: 1,
    id: `evt_0${encodeBase32(rawSequence, 25)}`,
    ts: at(ts),
    machine: 'laptop',
    session: overrides.session ?? HOSTED,
    parent_session: overrides.parent_session ?? null,
    harness: 'claude-code',
    kind,
    source: overrides.source ?? 'claude',
    target: overrides.target ?? '',
    data: overrides.data ?? {},
  };
}

function freshLoadEvents(now: number): readonly Readonly<Record<string, unknown>>[] {
  const day = 24 * HOUR;
  const currentStart = now - day;
  return [
    rawEvent('session.start', now - 3 * day, {
      data: { cwd: '/work/old-host', model: 'claude-sonnet-4-5' },
    }),
    rawEvent('prompt', now - 3 * day + 1000, {
      data: { prompt: 'old host work', origin: 'user' },
    }),
    rawEvent('turn.end', now - 3 * day + 2000, { data: { last_assistant_message: 'old' } }),

    rawEvent('session.start', now - 2 * day, {
      session: CONVERSATION_OLD,
      parent_session: HOSTED,
      data: {
        claude_session_id: CLAUDE_OLD,
        cwd: '/work/old-host',
        model: 'claude-sonnet-4-5',
      },
    }),
    rawEvent('prompt', now - 2 * day + 1000, {
      session: CONVERSATION_OLD,
      parent_session: HOSTED,
      data: { claude_session_id: CLAUDE_OLD, prompt: 'first relaunch', origin: 'user' },
    }),
    rawEvent('turn.end', now - 2 * day + 2000, {
      session: CONVERSATION_OLD,
      parent_session: HOSTED,
      data: { claude_session_id: CLAUDE_OLD, last_assistant_message: 'done first' },
    }),
    rawEvent('session.end', now - 2 * day + 3000, {
      session: CONVERSATION_OLD,
      parent_session: HOSTED,
      data: { claude_session_id: CLAUDE_OLD },
    }),

    rawEvent('session.start', currentStart, {
      session: CONVERSATION_CURRENT,
      parent_session: HOSTED,
      data: {
        claude_session_id: CLAUDE_CURRENT,
        cwd: '/work/current-project',
        model: 'claude-opus-5-5',
      },
    }),
    rawEvent('prompt', currentStart + 1000, {
      session: CONVERSATION_CURRENT,
      parent_session: HOSTED,
      data: { claude_session_id: CLAUDE_CURRENT, prompt: 'current work', origin: 'user' },
    }),
    rawEvent('model.response', now - 11_000, {
      session: CONVERSATION_CURRENT,
      parent_session: null,
      source: 'gateway',
      data: {
        claude_session_id: CLAUDE_CURRENT,
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        class: 'turn',
        tokens_in: 100,
        tokens_out: 50,
        context_tokens: 780_000,
        context_window: 1_000_000,
        tokens_per_s: 55,
      },
    }),
    rawEvent('tool.start', now - 10_000, {
      session: CONVERSATION_CURRENT,
      parent_session: HOSTED,
      target: 'Bash',
      data: {
        claude_session_id: CLAUDE_CURRENT,
        tool: 'Bash',
        tool_use_id: 'current-tool',
        input: { command: 'go test ./...' },
      },
    }),
    rawEvent('turn.end', now - 10_000, {
      session: CONVERSATION_CURRENT,
      parent_session: HOSTED,
      data: { claude_session_id: CLAUDE_CURRENT, last_assistant_message: 'working' },
    }),
  ];
}

describe('fresh page load replay with wall clock now', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('keeps the relaunched hosted session on the map and folds its conversation', () => {
    vi.useFakeTimers();
    vi.setSystemTime(NOW);
    const store = new EventStore();
    for (const raw of freshLoadEvents(NOW)) {
      store.add(raw);
      // Simulate the UI taking a snapshot while replay is still in progress.
      store.getAggregateSnapshot(NOW);
    }

    const snapshot = store.getAggregateSnapshot(NOW);
    expect(snapshot.sessions.has(HOSTED)).toBe(true);
    expect(snapshot.sessions.has(CONVERSATION_CURRENT)).toBe(false);
    expect(snapshot.sessions.has(CONVERSATION_OLD)).toBe(false);

    const model = deriveMapFromAggregates(snapshot, NOW);
    expect(model.agents).toHaveLength(1);
    expect(model.agents[0]?.id).toBe(HOSTED);
    expect(model.agents[0]?.label).toBe('current-project · 7cac');
    expect(model.agents[0]?.model).toBe('claude-opus-5-5');
    expect(model.agents[0]?.contextPercent).toBe(78);
    expect(deriveHeaderStats(snapshot, NOW).activeAgents).toBe(1);

    const feed = deriveFeed(store.getSnapshot());
    const rows = feed.filter((item): item is FeedRowItem => item.kind === 'row');
    expect(rows.length).toBeGreaterThan(0);
    for (const row of rows) {
      expect(row.session).toBe(HOSTED);
      expect(row.agent).toBe('current-project · 7cac');
    }
  });

  it('folds conversation feed rows when session.start fell out of the raw window', () => {
    const events = [
      rawEvent('prompt', NOW - 5000, {
        session: CONVERSATION_CURRENT,
        parent_session: HOSTED,
        data: { claude_session_id: CLAUDE_CURRENT, prompt: 'current work', origin: 'user' },
      }),
      rawEvent('tool.start', NOW - 4000, {
        session: CONVERSATION_CURRENT,
        parent_session: HOSTED,
        target: 'Bash',
        data: {
          claude_session_id: CLAUDE_CURRENT,
          tool: 'Bash',
          tool_use_id: 'raw-tool',
          input: { command: 'go test ./...' },
        },
      }),
      rawEvent('tool.end', NOW - 3000, {
        session: CONVERSATION_CURRENT,
        parent_session: HOSTED,
        target: 'Bash',
        data: { claude_session_id: CLAUDE_CURRENT, tool: 'Bash', tool_use_id: 'raw-tool' },
      }),
    ];
    const store = new EventStore();
    for (const raw of events) {
      store.add(raw);
    }
    const rows = deriveFeed(store.getSnapshot()).filter(
      (item): item is FeedRowItem => item.kind === 'row',
    );
    expect(rows).toHaveLength(1);
    expect(rows[0]?.session).toBe(HOSTED);
  });

  it('brings back an idle-evicted host when a new conversation arrives live', () => {
    vi.useFakeTimers();
    vi.setSystemTime(NOW);
    const store = new EventStore();
    store.add(
      rawEvent('session.start', NOW - 40 * MINUTE, {
        data: { cwd: '/work/old-host', model: 'claude-sonnet-4-5' },
      }),
    );
    expect(store.getAggregateSnapshot(NOW).sessions.has(HOSTED)).toBe(false);

    store.add(
      rawEvent('session.start', NOW - 10_000, {
        session: CONVERSATION_CURRENT,
        parent_session: HOSTED,
        data: {
          claude_session_id: CLAUDE_CURRENT,
          cwd: '/work/current-project',
          model: 'claude-opus-5-5',
        },
      }),
    );
    store.add(
      rawEvent('prompt', NOW - 9_000, {
        session: CONVERSATION_CURRENT,
        parent_session: HOSTED,
        data: { claude_session_id: CLAUDE_CURRENT, prompt: 'relaunched', origin: 'user' },
      }),
    );

    const snapshot = store.getAggregateSnapshot(NOW);
    const model = deriveMapFromAggregates(snapshot, NOW);
    expect(snapshot.sessions.has(HOSTED)).toBe(true);
    expect(model.agents).toHaveLength(1);
    expect(model.agents[0]?.id).toBe(HOSTED);
    expect(model.agents[0]?.label).toBe('current-project · 7cac');
    expect(deriveHeaderStats(snapshot, NOW).activeAgents).toBe(1);
  });
});
