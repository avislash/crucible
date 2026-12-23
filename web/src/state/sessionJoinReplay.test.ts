import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StreamHub, type HubSocket, type StreamHubOptions } from '../api/hub/streamHub';
import type { EventKind } from '../api/event';
import { deriveFeed, type FeedRowItem } from '../feed/derive';
import { deriveMapFromAggregates } from '../map/derive';
import { EventStore } from './eventStore';
import { deriveHeaderStats, localDayKey, type AggregateSnapshot } from './sessionAggregates';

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
    // No-op for the replay test.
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

interface RawEventInput {
  readonly ts: number;
  readonly kind: EventKind;
  readonly session: string;
  readonly source: string;
  readonly target: string;
  readonly data: Readonly<Record<string, unknown>>;
}

interface ReplayOptions {
  /** How gateway events carry the Claude session id. */
  readonly gatewayClaudeId?: 'match' | 'omit' | 'prefix';
}

function buildReplay(
  now: number,
  options: ReplayOptions = {},
): readonly Readonly<Record<string, unknown>>[] {
  const inputs: RawEventInput[] = [];
  const twoDays = 2 * 24 * 60 * 60_000;
  const gatewayClaudeId = options.gatewayClaudeId ?? 'match';
  const gatewayId = (claudeId: string): Readonly<Record<string, string>> => {
    if (gatewayClaudeId === 'omit') {
      return {};
    }
    if (gatewayClaudeId === 'prefix') {
      return { claude_session_id: `cc_${claudeId}` };
    }
    return { claude_session_id: claudeId };
  };

  const addHookSession = (
    hookSession: string,
    claudeId: string,
    gatewaySession: string | null,
    hookCount: number,
    startOffsetMs: number,
    endOffsetMs: number,
  ): void => {
    const base = {
      claude_session_id: claudeId,
      cwd: '/home/u/repos/magus2',
    };
    const startAt = now - twoDays + startOffsetMs;
    inputs.push({
      ts: startAt,
      kind: 'session.start',
      session: hookSession,
      source: 'claude',
      target: '',
      data: { ...base, hook_event_name: 'SessionStart', model: 'claude-opus-5-5' },
    });
    for (let index = 0; index < hookCount; index += 1) {
      const ts =
        startAt + Math.floor(((index + 1) / (hookCount + 1)) * (endOffsetMs - startOffsetMs));
      const mod = index % 5;
      if (mod === 0) {
        inputs.push({
          ts,
          kind: 'prompt',
          session: hookSession,
          source: 'claude',
          target: '',
          data: {
            ...base,
            hook_event_name: 'UserPromptSubmit',
            prompt: `step ${index}`,
            prompt_id: `p_${hookSession}_${Math.floor(index / 5)}`,
          },
        });
      } else if (mod === 1) {
        inputs.push({
          ts,
          kind: 'tool.start',
          session: hookSession,
          source: 'claude',
          target: 'Bash',
          data: {
            ...base,
            hook_event_name: 'PreToolUse',
            tool: 'Bash',
            tool_use_id: `t_${hookSession}_${Math.floor(index / 5)}`,
            input: { command: 'go test ./...' },
          },
        });
      } else if (mod === 2) {
        inputs.push({
          ts,
          kind: 'tool.end',
          session: hookSession,
          source: 'claude',
          target: 'Bash',
          data: {
            ...base,
            hook_event_name: 'PostToolUse',
            tool: 'Bash',
            tool_use_id: `t_${hookSession}_${Math.floor(index / 5)}`,
            duration_ms: 200,
          },
        });
      } else if (mod === 3) {
        inputs.push({
          ts,
          kind: 'subagent.start',
          session: hookSession,
          source: 'claude',
          target: '',
          data: {
            ...base,
            hook_event_name: 'SubagentStart',
            agent_id: `a_${hookSession}_${Math.floor(index / 5)}`,
            agent_type: 'Explore',
          },
        });
      } else {
        inputs.push({
          ts,
          kind: 'turn.end',
          session: hookSession,
          source: 'claude',
          target: '',
          data: {
            ...base,
            hook_event_name: 'Stop',
            last_assistant_message: 'done',
            prompt_id: `p_${hookSession}_${Math.floor(index / 5)}`,
          },
        });
      }
    }
    if (gatewaySession !== null) {
      const gatewayCount = Math.max(8, Math.floor(hookCount / 5));
      for (let index = 0; index < gatewayCount; index += 1) {
        const ts =
          startAt + Math.floor(((index + 1) / gatewayCount) * (endOffsetMs - startOffsetMs));
        const promptId = `p_${hookSession}_${index}`;
        const baseGateway = {
          cwd: base.cwd,
          ...gatewayId(claudeId),
        };
        inputs.push({
          ts,
          kind: 'model.request',
          session: gatewaySession,
          source: 'gateway',
          target: '',
          data: {
            ...baseGateway,
            class: 'turn',
            context_window: 200_000,
            model: 'claude-opus-5-5',
            model_family: 'opus',
            provider: 'anthropic',
            request_id: `req_${hookSession}_${index}`,
            stream: true,
            prompt_id: promptId,
          },
        });
        inputs.push({
          ts: ts + 500,
          kind: 'model.response',
          session: gatewaySession,
          source: 'gateway',
          target: '',
          data: {
            ...baseGateway,
            class: 'turn',
            context_tokens: index === gatewayCount - 1 ? 780_076 : 150_000 + (index % 10) * 1000,
            context_window: 200_000,
            input_tokens: 3,
            output_tokens: 512,
            cache_read_input_tokens: 129_000,
            cache_creation_input_tokens: 1073,
            model: 'claude-opus-5-5',
            model_family: 'opus',
            provider: 'anthropic',
            tokens_per_s: 110,
            prompt_id: promptId,
          },
        });
      }
    }
  };

  const addGatewayUnhosted = (
    gatewaySession: string,
    claudeId: string,
    count: number,
    startOffsetMs: number,
    endOffsetMs: number,
  ): void => {
    const startAt = now - twoDays + startOffsetMs;
    const base = {
      cwd: '/home/u/repos/other',
      ...gatewayId(claudeId),
    };
    inputs.push({
      ts: startAt,
      kind: 'session.start',
      session: gatewaySession,
      source: 'gateway',
      target: '',
      data: { ...base, model: 'claude-opus-5-5' },
    });
    for (let index = 0; index < count; index += 1) {
      const ts = startAt + Math.floor(((index + 1) / count) * (endOffsetMs - startOffsetMs));
      inputs.push({
        ts,
        kind: index % 2 === 0 ? 'model.request' : 'model.response',
        session: gatewaySession,
        source: 'gateway',
        target: '',
        data: {
          ...base,
          class: 'turn',
          context_window: 200_000,
          ...(index % 2 === 0 ? {} : { context_tokens: 50_000 + (index % 1000) }),
          input_tokens: 100,
          output_tokens: 20,
          model: 'claude-opus-5-5',
          model_family: 'opus',
          provider: 'anthropic',
          tokens_per_s: 55,
          prompt_id: `u_${gatewaySession}_${Math.floor(index / 2)}`,
        },
      });
    }
  };

  // The lead's real session: a hook session started two days ago with 1,200+
  // hook events, joined to its gateway cc_ session.
  addHookSession(
    'cs_e61c6a90e607c95e',
    '642d045d-9afc-4bbe-8816-354bd3fe1948',
    'cc_642d045d-9afc-4bbe-8816-354bd3fe1948',
    1_250,
    0,
    twoDays - 5_000,
  );
  addHookSession(
    'cs_1111111111111111',
    '11111111-1111-4111-8111-111111111111',
    'cc_11111111-1111-4111-8111-111111111111',
    8_000,
    30_000,
    twoDays - 10_000,
  );
  addGatewayUnhosted(
    'cc_22222222-2222-4222-8222-222222222222',
    '22222222-2222-4222-8222-222222222222',
    8_000,
    60_000,
    twoDays - 20_000,
  );
  addGatewayUnhosted(
    'cc_33333333-3333-4333-8333-333333333333',
    '33333333-3333-4333-8333-333333333333',
    8_000,
    90_000,
    twoDays - 30_000,
  );

  inputs.sort((left, right) => left.ts - right.ts);

  return inputs.map((input, index) => ({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(input.ts).toISOString(),
    machine: 'laptop',
    session: input.session,
    parent_session: null,
    harness: 'claude-code',
    kind: input.kind,
    source: input.source,
    target: input.target,
    data: input.data,
  }));
}

const RESUMED_CLAUDE_ID = 'b3a4084e-1c2d-4e5f-8a9b-0c1d2e3f4a5b';
const RESUMED_GATEWAY = `cc_${RESUMED_CLAUDE_ID}`;
const RESUMED_OLD = 'cs_621631d000000001';
const RESUMED_MID = 'cs_85acdbc000000002';
const RESUMED_LONG = 'cs_4adb597000000003';
const RESUMED_LATER = 'cs_314e0fd000000004';
const RESUMED_LIVE = 'cs_8ec0000000000005';

function buildResumedReplay(now: number): readonly Readonly<Record<string, unknown>>[] {
  const inputs: RawEventInput[] = [];
  const claudeId = RESUMED_CLAUDE_ID;
  const gateway = RESUMED_GATEWAY;
  const hookBase = { claude_session_id: claudeId };
  const hook = (
    ts: number,
    kind: EventKind,
    session: string,
    target: string,
    data: Readonly<Record<string, unknown>> = {},
  ): void => {
    inputs.push({
      ts,
      kind,
      session,
      source: 'claude',
      target,
      data: { ...hookBase, ...data },
    });
  };
  const gatewayEvent = (
    ts: number,
    kind: EventKind,
    data: Readonly<Record<string, unknown>>,
  ): void => {
    inputs.push({
      ts,
      kind,
      session: gateway,
      source: 'gateway',
      target: '',
      data: { ...hookBase, ...data },
    });
  };
  const gatewayCall = (
    ts: number,
    promptId: string,
    fields: Readonly<Record<string, unknown>>,
  ): void => {
    gatewayEvent(ts, 'model.request', {
      class: 'turn',
      model: fields.model,
      model_family: 'opus',
      provider: 'anthropic',
      request_id: `req_${promptId}`,
      stream: true,
      prompt_id: promptId,
    });
    gatewayEvent(ts + 500, 'model.response', {
      class: 'turn',
      provider: 'anthropic',
      model_family: 'opus',
      input_tokens: 100,
      output_tokens: 50,
      cache_read_input_tokens: 1000,
      cache_creation_input_tokens: 100,
      prompt_id: promptId,
      ...fields,
    });
  };
  const hostedSession = (
    session: string,
    start: number,
    end: number | null,
    promptId: string,
  ): void => {
    hook(start, 'session.start', session, '', {
      cwd: '/home/avi/repos/forge/crucible',
      model: 'claude-opus-5-5',
      hook_event_name: 'SessionStart',
    });
    hook(start + 1000, 'prompt', session, '', {
      hook_event_name: 'UserPromptSubmit',
      prompt: `run ${promptId}`,
      prompt_id: promptId,
    });
    hook(start + 2000, 'tool.start', session, 'Bash', {
      hook_event_name: 'PreToolUse',
      tool: 'Bash',
      tool_use_id: `tool_${promptId}`,
      input: { command: 'go test ./...' },
    });
    hook(start + 3000, 'tool.end', session, 'Bash', {
      hook_event_name: 'PostToolUse',
      tool: 'Bash',
      tool_use_id: `tool_${promptId}`,
      duration_ms: 120,
    });
    hook(start + 4000, 'turn.end', session, '', {
      hook_event_name: 'Stop',
      last_assistant_message: 'done',
      prompt_id: promptId,
    });
    if (end !== null) {
      hook(end, 'session.end', session, '', { hook_event_name: 'SessionStop' });
    }
  };

  const unhostedStart = Date.parse('2026-12-15T14:08:00.000Z');
  const unhostedEnd = Date.parse('2026-12-16T19:58:00.000Z');
  const oldStart = Date.parse('2026-12-15T14:33:00.000Z');
  const oldEnd = Date.parse('2026-12-15T15:19:00.000Z');
  const midStart = Date.parse('2026-12-15T15:19:00.000Z');
  const midEnd = Date.parse('2026-12-15T15:27:00.000Z');
  const longStart = Date.parse('2026-12-15T15:32:00.000Z');
  const longEnd = Date.parse('2026-12-16T19:00:00.000Z');
  const laterStart = Date.parse('2026-12-16T20:02:00.000Z');
  const laterEnd = now - 60 * 60_000;
  const liveStart = now - 10 * 60_000;

  // Unhosted hooks on the same cc_ session, spanning the whole history.
  hook(unhostedStart, 'session.start', gateway, '', {
    cwd: '/home/avi/repos/forge/crucible',
    model: 'claude-opus-5-5',
    hook_event_name: 'SessionStart',
  });
  hook(unhostedStart + 2000, 'prompt', gateway, '', {
    hook_event_name: 'UserPromptSubmit',
    prompt: 'unhosted',
    prompt_id: 'p_unhosted',
  });
  hook(unhostedEnd - 60_000, 'turn.end', gateway, '', {
    hook_event_name: 'Stop',
    last_assistant_message: 'done',
    prompt_id: 'p_unhosted',
  });
  hook(unhostedEnd, 'session.end', gateway, '', { hook_event_name: 'SessionStop' });

  hostedSession(RESUMED_OLD, oldStart, oldEnd, 'p_old');
  hostedSession(RESUMED_MID, midStart, midEnd, 'p_mid');
  hostedSession(RESUMED_LONG, longStart, longEnd, 'p_long');
  hostedSession(RESUMED_LATER, laterStart, laterEnd, 'p_later');
  hostedSession(RESUMED_LIVE, liveStart, null, 'p_live_hook');
  hook(now - 15_000, 'prompt', RESUMED_LIVE, '', {
    hook_event_name: 'UserPromptSubmit',
    prompt: 'still running',
    prompt_id: 'p_live_hook',
  });
  hook(now - 10_000, 'turn.end', RESUMED_LIVE, '', {
    hook_event_name: 'Stop',
    last_assistant_message: 'done',
    prompt_id: 'p_live_hook',
  });

  // Gateway model calls from the same Claude id across every window.
  gatewayCall(oldStart + 30_000, 'p_old', {
    model: 'claude-sonnet-4-5',
    context_tokens: 100_000,
    context_window: 200_000,
    tokens_per_s: 33,
  });
  gatewayCall(midStart + 30_000, 'p_mid', {
    model: 'claude-sonnet-4-5',
    context_tokens: 120_000,
    context_window: 200_000,
    tokens_per_s: 35,
  });
  gatewayCall(longStart + 60_000, 'p_long', {
    model: 'claude-opus-4-5',
    context_tokens: 250_000,
    context_window: 500_000,
    tokens_per_s: 70,
  });
  // A gateway call while only the unhosted cc_ hooks are active.
  gatewayCall(longEnd + 60_000, 'p_unhosted_gateway', {
    model: 'claude-sonnet-4-5',
    context_tokens: 50_000,
    context_window: 200_000,
    tokens_per_s: 40,
  });
  gatewayCall(laterStart + 60_000, 'p_later', {
    model: 'claude-opus-4-5',
    context_tokens: 300_000,
    context_window: 1_000_000,
    tokens_per_s: 80,
  });
  gatewayCall(now - 60_000, 'p_live_old', {
    model: 'claude-opus-5-5',
    context_tokens: 800_000,
    context_window: 1_000_000,
    tokens_per_s: 99,
  });
  gatewayCall(now - 5_000, 'p_live_new', {
    model: 'claude-opus-5-5',
    context_tokens: 1_200_000,
    context_window: 1_000_000,
    tokens_per_s: 137,
  });

  inputs.sort((left, right) => left.ts - right.ts);
  return inputs.map((input, index) => ({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(input.ts).toISOString(),
    machine: 'laptop',
    session: input.session,
    parent_session: null,
    harness: 'claude-code',
    kind: input.kind,
    source: input.source,
    target: input.target,
    data: input.data,
  }));
}

function createHub(): StreamHub {
  FakeSocket.instances = [];
  const options: StreamHubOptions = {
    WebSocket: FakeSocket,
    location: { protocol: 'http:', host: '127.0.0.1:5173' },
    random: () => 0.5,
    fetch: () => Promise.reject(new Error('not used')),
  };
  return new StreamHub(options);
}

const NOW = Date.parse('2026-12-20T12:00:00.000Z');

describe('session join realistic replay', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(NOW);
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('joins hosted hook and gateway sessions through StreamHub, EventStore bursts and snaps', async () => {
    const raws = buildReplay(NOW);
    expect(raws.length).toBeGreaterThan(25_000);

    const hub = createHub();
    const store = new EventStore();
    const snapshots: AggregateSnapshot[] = [];
    let maxArchived = 0;
    store.subscribe(() => {
      const snapshot = store.getAggregateSnapshot(NOW);
      snapshots.push(snapshot);
      deriveMapFromAggregates(snapshot, NOW);
      deriveHeaderStats(snapshot, NOW);
      const internal = store as unknown as {
        aggregates: { archived: Map<string, unknown> };
      };
      maxArchived = Math.max(maxArchived, internal.aggregates.archived.size);
    });
    hub.subscribe((raw) => {
      store.add(raw);
    });

    const socket = FakeSocket.instances[0];
    expect(socket).toBeDefined();
    if (socket === undefined) {
      return;
    }
    socket.open();

    // Replay frames in burst-sized chunks, letting the EventStore notifications
    // and React's snapshot pass run between the chunks, as in the browser.
    const chunk = 200;
    let seq = 0;
    for (let index = 0; index < raws.length; index += chunk) {
      for (const raw of raws.slice(index, index + chunk)) {
        seq += 1;
        socket.message(JSON.stringify({ seq, event: raw }));
      }
      await vi.advanceTimersByTimeAsync(16);
    }
    await vi.advanceTimersByTimeAsync(100);

    const snapshot = store.getAggregateSnapshot(NOW);
    const model = deriveMapFromAggregates(snapshot, NOW);
    const stats = deriveHeaderStats(snapshot, NOW);

    expect(store.stats().invalid).toBe(0);
    expect(store.stats().duplicates).toBe(0);
    expect(snapshot.sessions.has('cs_e61c6a90e607c95e')).toBe(true);
    expect(snapshot.sessions.has('cc_642d045d-9afc-4bbe-8816-354bd3fe1948')).toBe(false);
    expect(snapshot.sessions.get('cs_e61c6a90e607c95e')?.contextTokens).toBe(780_076);
    expect(snapshot.sessions.get('cs_e61c6a90e607c95e')?.contextWindow).toBe(200_000);
    expect(snapshot.sessions.has('cc_11111111-1111-4111-8111-111111111111')).toBe(false);

    expect(model.agents.length).toBeGreaterThan(0);
    for (const agent of model.agents) {
      expect(agent.contextPercent).not.toBeNull();
    }
    expect(model.agents.find((agent) => agent.id === 'cs_e61c6a90e607c95e')?.contextPercent).toBe(
      100,
    );
    expect(stats.activeAgents).toBe(4);
    expect(snapshot.days.get(localDayKey(NOW))).toBeDefined();
    expect(snapshots.length).toBeGreaterThan(10);
    expect(maxArchived).toBeGreaterThan(0);
    expect(maxArchived).toBeLessThanOrEqual(4);
    const last = snapshots[snapshots.length - 1];
    expect(last?.sessions.get('cs_e61c6a90e607c95e')?.contextTokens).toBe(780_076);
    hub.close();
  });

  it('joins gateway events that omit claude_session_id using the cc_ session id', async () => {
    const raws = buildReplay(NOW, { gatewayClaudeId: 'omit' });

    const hub = createHub();
    const store = new EventStore();
    store.subscribe(() => {
      store.getAggregateSnapshot(NOW);
    });
    hub.subscribe((raw) => {
      store.add(raw);
    });

    const socket = FakeSocket.instances[0];
    expect(socket).toBeDefined();
    if (socket === undefined) {
      return;
    }
    socket.open();

    let seq = 0;
    for (const raw of raws) {
      seq += 1;
      socket.message(JSON.stringify({ seq, event: raw }));
    }
    await vi.advanceTimersByTimeAsync(100);

    const snapshot = store.getAggregateSnapshot(NOW);
    const model = deriveMapFromAggregates(snapshot, NOW);
    const stats = deriveHeaderStats(snapshot, NOW);

    expect(store.stats().invalid).toBe(0);
    expect(store.stats().duplicates).toBe(0);
    expect(snapshot.sessions.has('cs_e61c6a90e607c95e')).toBe(true);
    expect(snapshot.sessions.has('cc_642d045d-9afc-4bbe-8816-354bd3fe1948')).toBe(false);
    expect(snapshot.sessions.has('cc_11111111-1111-4111-8111-111111111111')).toBe(false);
    expect(snapshot.sessions.get('cs_e61c6a90e607c95e')?.contextTokens).toBe(780_076);
    expect(snapshot.sessions.get('cs_e61c6a90e607c95e')?.contextWindow).toBe(200_000);
    for (const agent of model.agents) {
      expect(agent.contextPercent).not.toBeNull();
    }
    expect(model.agents.find((agent) => agent.id === 'cs_e61c6a90e607c95e')?.contextPercent).toBe(
      100,
    );
    expect(stats.activeAgents).toBe(4);
    hub.close();
  });

  it('maps one Claude session id across resumed hosted sessions by time', async () => {
    const raws = buildResumedReplay(NOW);

    const hub = createHub();
    const store = new EventStore();
    hub.subscribe((raw) => {
      store.add(raw);
    });

    const socket = FakeSocket.instances[0];
    expect(socket).toBeDefined();
    if (socket === undefined) {
      return;
    }
    socket.open();

    let seq = 0;
    for (const raw of raws) {
      seq += 1;
      socket.message(JSON.stringify({ seq, event: raw }));
    }
    await vi.advanceTimersByTimeAsync(100);

    expect(store.stats().invalid).toBe(0);
    expect(store.stats().duplicates).toBe(0);

    const snapshot = store.getAggregateSnapshot(NOW);
    const model = deriveMapFromAggregates(snapshot, NOW);
    const stats = deriveHeaderStats(snapshot, NOW);
    const feed = deriveFeed(store.getSnapshot());

    const live = snapshot.sessions.get(RESUMED_LIVE);
    expect(live).toBeDefined();
    expect(live?.contextTokens).toBe(1_200_000);
    expect(live?.contextWindow).toBe(1_000_000);
    expect(live?.modelLabel).toBe('claude-opus-5-5');
    expect(live?.tokensPerSec).toBe(137);
    expect(snapshot.sessions.has(RESUMED_GATEWAY)).toBe(false);
    expect(stats.activeAgents).toBe(1);
    expect(stats.liveTps).toBe(137);

    expect(model.agents).toHaveLength(1);
    const agent = model.agents.find((entry) => entry.id === RESUMED_LIVE);
    expect(agent).toBeDefined();
    expect(agent?.contextPercent).toBe(100);
    expect(agent?.model).toBe('claude-opus-5-5');
    expect(agent?.label).toBe('crucible · 8ec0');

    const recentLlm = feed.filter(
      (item): item is FeedRowItem =>
        item.kind === 'row' &&
        item.type.label === 'llm' &&
        Date.parse(item.at) >= NOW - 15 * 60_000,
    );
    expect(recentLlm.length).toBeGreaterThan(0);
    for (const row of recentLlm) {
      expect(row.session).toBe(RESUMED_LIVE);
      expect(row.agent).toBe('crucible · 8ec0');
    }
    hub.close();
  });

  it('normalizes cc_ prefixes on claude_session_id when joining', async () => {
    const raws = buildReplay(NOW, { gatewayClaudeId: 'prefix' });

    const hub = createHub();
    const store = new EventStore();
    hub.subscribe((raw) => {
      store.add(raw);
    });
    const socket = FakeSocket.instances[0];
    expect(socket).toBeDefined();
    if (socket === undefined) {
      return;
    }
    socket.open();
    let seq = 0;
    for (const raw of raws) {
      seq += 1;
      socket.message(JSON.stringify({ seq, event: raw }));
    }
    await vi.advanceTimersByTimeAsync(100);

    const snapshot = store.getAggregateSnapshot(NOW);
    expect(snapshot.sessions.has('cs_e61c6a90e607c95e')).toBe(true);
    expect(snapshot.sessions.has('cc_642d045d-9afc-4bbe-8816-354bd3fe1948')).toBe(false);
    expect(snapshot.sessions.get('cs_e61c6a90e607c95e')?.contextTokens).toBe(780_076);
    expect(deriveHeaderStats(snapshot, NOW).activeAgents).toBe(4);
    hub.close();
  });
});
