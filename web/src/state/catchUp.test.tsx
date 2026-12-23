import { act, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import { FeedPanel } from '../feed/FeedPanel';
import { LiveMap } from '../map/LiveMap';
import { deriveMapFromAggregates } from '../map/derive';
import { deepEqual } from './equality';
import { EventStore } from './eventStore';
import { HubProvider } from './hub';
import { SelectionProvider } from './SelectionProvider';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const SESSION = 'cs_0123456789abcdef';
const NOW = Date.parse('2026-12-16T12:00:00.000Z');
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

function makeEvent(
  kind: string,
  offsetMs: number,
  overrides: Readonly<Record<string, unknown>> = {},
): Readonly<Record<string, unknown>> {
  const index = nextIndex;
  nextIndex += 1;
  return {
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(NOW + offsetMs).toISOString(),
    machine: 'laptop',
    session: SESSION,
    parent_session: null,
    harness: 'claude-code',
    kind,
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  };
}

function replayEvents(): readonly unknown[] {
  return [
    makeEvent('session.start', -10_000, { data: { model: 'claude-opus-5-5' } }),
    makeEvent('model.request', -6_000, {
      data: { provider: 'anthropic', model: 'claude-opus-5-5', class: 'turn', prompt_id: 'p1' },
    }),
    makeEvent('model.request', -5_500, {
      data: { provider: 'anthropic', model: 'claude-opus-5-5', class: 'turn', prompt_id: 'p2' },
    }),
    makeEvent('model.response', -1_000, {
      data: {
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        class: 'turn',
        prompt_id: 'p1',
        tokens_in: 100,
        tokens_out: 20,
        tokens_per_s: 50,
        context_tokens: 50_000,
        context_window: 200_000,
      },
    }),
    makeEvent('tool.start', -500, {
      target: 'Bash',
      data: {
        tool: 'Bash',
        tool_use_id: 't1',
        input: { command: 'go test ./...' },
      },
    }),
    makeEvent('turn.end', -200, { data: { last_assistant_message: 'done' } }),
  ];
}

class CatchingClient implements HubClient {
  readonly name = 'test';
  private readonly statusValue: HubStatus = 'live';
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly statusListeners = new Set<(status: HubStatus) => void>();
  private readonly catchingListeners = new Set<(catching: boolean) => void>();
  private catchingValue: boolean;

  constructor(catching = false) {
    this.catchingValue = catching;
  }

  status(): HubStatus {
    return this.statusValue;
  }

  onStatus(listener: (status: HubStatus) => void): Unsubscribe {
    this.statusListeners.add(listener);
    return () => {
      this.statusListeners.delete(listener);
    };
  }

  recent(): Promise<readonly unknown[]> {
    return Promise.resolve([]);
  }

  subscribe(listener: (raw: unknown) => void): Unsubscribe {
    this.eventListeners.add(listener);
    return () => {
      this.eventListeners.delete(listener);
    };
  }

  terminal(session: string): TerminalChannel {
    throw new Error(`terminal ${session} is not used`);
  }

  setMachineTerminalAllowed(): Promise<void> {
    return Promise.resolve();
  }

  terminals(): Promise<never[]> {
    return Promise.resolve([]);
  }

  decide(): Promise<void> {
    return Promise.resolve();
  }

  reconnect(): void {
    // always live
  }

  catchingUp(): boolean {
    return this.catchingValue;
  }

  onCatchingUp(listener: (catching: boolean) => void): Unsubscribe {
    this.catchingListeners.add(listener);
    return () => {
      this.catchingListeners.delete(listener);
    };
  }

  authRequired(): boolean {
    return false;
  }

  onAuthRequired(): Unsubscribe {
    return () => {
      // always signed in
    };
  }

  me(): Promise<{ username: string }> {
    return Promise.resolve({ username: 'admin' });
  }

  login(): Promise<void> {
    return Promise.resolve();
  }

  logout(): Promise<void> {
    return Promise.resolve();
  }

  pairRequests(): Promise<never[]> {
    return Promise.resolve([]);
  }

  approvePair(): Promise<void> {
    return Promise.resolve();
  }

  denyPair(): Promise<void> {
    return Promise.resolve();
  }

  machines(): Promise<never[]> {
    return Promise.resolve([]);
  }

  revokeMachine(): Promise<void> {
    return Promise.resolve();
  }

  removeMachine(): Promise<void> {
    return Promise.resolve();
  }

  close(): void {
    this.eventListeners.clear();
    this.statusListeners.clear();
    this.catchingListeners.clear();
  }

  emit(raw: unknown): void {
    for (const listener of [...this.eventListeners]) {
      listener(raw);
    }
  }

  setCatchingUp(catching: boolean): void {
    if (this.catchingValue === catching) {
      return;
    }
    this.catchingValue = catching;
    for (const listener of [...this.catchingListeners]) {
      listener(catching);
    }
  }
}

function renderView(client: CatchingClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <SelectionProvider>
        <LiveMap />
        <FeedPanel />
      </SelectionProvider>
    </HubProvider>,
  );
}

async function emitAll(client: CatchingClient, raws: readonly unknown[]): Promise<void> {
  await act(async () => {
    for (const raw of raws) {
      client.emit(raw);
    }
    await Promise.resolve();
  });
}

afterEach(() => {
  vi.clearAllTimers();
  vi.useRealTimers();
});

describe('catch-up throttling', () => {
  it('suppresses normal notifications during replay and flushes once when catch-up ends', async () => {
    const store = new EventStore();
    store.setCatchingUp(true);
    await Promise.resolve();

    let notifications = 0;
    let progressNotifications = 0;
    store.subscribe(() => {
      notifications += 1;
    });
    store.subscribeCatchUp(() => {
      progressNotifications += 1;
    });

    for (let index = 0; index < 200; index += 1) {
      store.add(makeEvent('prompt', -1000 + index, { data: { prompt: `p${index}` } }));
    }
    await Promise.resolve();

    expect(store.stats().invalid).toBe(0);
    expect(store.getCatchUpCount()).toBe(200);
    expect(notifications).toBe(0);
    expect(progressNotifications).toBeGreaterThan(0);

    store.setCatchingUp(false);
    await Promise.resolve();

    expect(notifications).toBe(1);
    expect(store.getSnapshot()).toHaveLength(200);
  });

  it('produces no map animation state during catch-up and matches a normal replay afterwards', () => {
    const raws = replayEvents();
    const normal = new EventStore();
    for (const raw of raws) {
      normal.add(raw);
    }

    const throttled = new EventStore();
    throttled.setCatchingUp(true);
    for (const raw of raws) {
      throttled.add(raw);
    }

    const during = deriveMapFromAggregates(throttled.getAggregateSnapshot(NOW), NOW);
    expect(during.waves).toHaveLength(0);
    expect(during.longGenerations).toHaveLength(0);
    for (const station of during.stations) {
      expect(station.busy).toBe(false);
      expect(station.live).toBe(false);
      expect(station.rate).toBeNull();
    }
    for (const spoke of during.spokes) {
      expect(spoke.live).toBe(false);
      expect(spoke.rate).toBeNull();
    }
    for (const childSpoke of during.childSpokes) {
      expect(childSpoke.live).toBe(false);
    }

    throttled.setCatchingUp(false);
    const after = deriveMapFromAggregates(throttled.getAggregateSnapshot(NOW), NOW);
    const expected = deriveMapFromAggregates(normal.getAggregateSnapshot(NOW), NOW);

    expect(deepEqual(after, expected)).toBe(true);
    expect(after.waves).toHaveLength(1);
    expect(after.longGenerations).toHaveLength(1);
    expect(after.spokes.some((spoke) => spoke.live)).toBe(true);
    expect(after.spokes.some((spoke) => spoke.rate === 50)).toBe(true);
  });

  it('shows a steady placeholder while catching up, then renders once and animates live events', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(NOW));

    const client = new CatchingClient(true);
    const { container } = renderView(client);

    expect(screen.getAllByText('Loading history…')).toHaveLength(2);
    expect(screen.getAllByText('0 events processed')).toHaveLength(2);

    const oldReplay = [
      makeEvent('session.start', -60_000, { data: { model: 'claude-opus-5-5' } }),
      makeEvent('model.request', -60_000, {
        data: { provider: 'anthropic', model: 'claude-opus-5-5', class: 'turn', prompt_id: 'p1' },
      }),
      makeEvent('model.response', -60_000, {
        data: {
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 20,
          tokens_per_s: 50,
          context_tokens: 50_000,
          context_window: 200_000,
        },
      }),
      makeEvent('tool.start', -60_000, {
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'old-1', input: { command: 'go test ./...' } },
      }),
      makeEvent('tool.end', -60_000, {
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'old-1', duration_ms: 10 },
      }),
      makeEvent('turn.end', -60_000, { data: { last_assistant_message: 'done' } }),
    ];
    await emitAll(client, oldReplay);
    act(() => {
      vi.advanceTimersByTime(300);
    });

    expect(screen.getAllByText('6 events processed')).toHaveLength(2);
    expect(screen.queryByText('go test ./...')).not.toBeInTheDocument();
    expect(container.querySelector('[data-wave]')).toBeNull();
    expect(container.querySelector('[data-pulse]')).toBeNull();
    expect(container.querySelector('[data-spinner]')).toBeNull();
    expect(container.querySelector('[data-orbit]')).toBeNull();

    act(() => {
      client.setCatchingUp(false);
    });
    await act(async () => {
      await Promise.resolve();
    });

    expect(screen.queryByText('Loading history…')).not.toBeInTheDocument();
    expect(screen.getByText('go test ./...')).toBeInTheDocument();
    expect(container.querySelector('[data-wave]')).toBeNull();
    expect(container.querySelector('[data-pulse]')).toBeNull();

    await emitAll(client, [
      makeEvent('tool.start', 0, {
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'live-1', input: { command: 'echo live' } },
      }),
      makeEvent('turn.end', 0, { data: { last_assistant_message: 'done' } }),
    ]);

    expect(container.querySelector('[data-wave]')).not.toBeNull();
    expect(container.querySelector('[data-pulse]')).not.toBeNull();
    expect(screen.getByText('echo live')).toBeInTheDocument();
  });
});
