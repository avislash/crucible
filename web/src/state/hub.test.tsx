import { act, render, screen, waitFor } from '@testing-library/react';
import { StrictMode, type ReactElement } from 'react';
import { describe, expect, it } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import { EventStore } from './eventStore';
import { HubProvider, useEvents, useStoreStats } from './hub';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

function makeEvent(index: number): Readonly<Record<string, unknown>> {
  return {
    v: 1,
    id: `evt_01JD6R2V5Q8Z4N7K3M9X2B1C0${ID_CHARS[index % ID_CHARS.length] ?? '0'}`,
    ts: `2026-11-24T14:02:${String(index).padStart(2, '0')}.000Z`,
    machine: 'laptop',
    session: 'cs_0123456789abcdef',
    parent_session: null,
    harness: 'claude-code',
    kind: 'prompt',
    source: 'claude',
    target: '',
    data: {},
  };
}

class TestClient implements HubClient {
  readonly name = 'test';
  private readonly statusValue: HubStatus = 'live';
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly statusListeners = new Set<(status: HubStatus) => void>();
  private readonly backfill: readonly unknown[];

  constructor(backfill: readonly unknown[]) {
    this.backfill = backfill;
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

  recent(limit: number): Promise<readonly unknown[]> {
    return Promise.resolve(this.backfill.slice(-Math.max(0, Math.floor(limit))));
  }

  subscribe(listener: (raw: unknown) => void): Unsubscribe {
    this.eventListeners.add(listener);
    return () => {
      this.eventListeners.delete(listener);
    };
  }

  terminal(session: string): TerminalChannel {
    throw new Error(`terminal ${session} is not used in this test`);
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
    // The test client is always live.
  }

  catchingUp(): boolean {
    return false;
  }

  onCatchingUp(): Unsubscribe {
    return () => {
      // The test client never catches up.
    };
  }

  authRequired(): boolean {
    return false;
  }

  onAuthRequired(): Unsubscribe {
    return () => {
      // The test client is always signed in.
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
  }

  emit(raw: unknown): void {
    for (const listener of [...this.eventListeners]) {
      listener(raw);
    }
  }

  listenerCount(): number {
    return this.eventListeners.size;
  }
}

function Probe(): ReactElement {
  const events = useEvents();
  return <span data-testid="event-count">{events.length}</span>;
}

function StatsProbe(): ReactElement {
  const stats = useStoreStats();
  return <span data-testid="invalid-count">{stats.invalid}</span>;
}

describe('HubProvider', () => {
  it('delivers backfill and live events to useEvents', async () => {
    const client = new TestClient([makeEvent(0)]);
    render(
      <HubProvider client={client}>
        <Probe />
      </HubProvider>,
    );

    await waitFor(() => {
      expect(screen.getByTestId('event-count')).toHaveTextContent('1');
    });

    act(() => {
      client.emit(makeEvent(1));
    });

    await waitFor(() => {
      expect(screen.getByTestId('event-count')).toHaveTextContent('2');
    });
  });

  it('deduplicates overlap between backfill and live events', async () => {
    const client = new TestClient([makeEvent(0), makeEvent(1)]);
    const store = new EventStore();
    render(
      <HubProvider client={client} store={store}>
        <Probe />
      </HubProvider>,
    );

    act(() => {
      client.emit(makeEvent(1));
    });

    await waitFor(() => {
      expect(screen.getByTestId('event-count')).toHaveTextContent('2');
    });
    expect(store.stats().duplicates).toBe(1);
  });

  it('subscribes once and cleans up under StrictMode', async () => {
    const client = new TestClient([makeEvent(0)]);
    const { unmount } = render(
      <StrictMode>
        <HubProvider client={client}>
          <Probe />
        </HubProvider>
      </StrictMode>,
    );

    expect(client.listenerCount()).toBe(1);

    act(() => {
      client.emit(makeEvent(1));
    });

    await waitFor(() => {
      expect(screen.getByTestId('event-count')).toHaveTextContent('2');
    });

    unmount();
    expect(client.listenerCount()).toBe(0);
  });

  it('unsubscribes from the client on unmount', () => {
    const client = new TestClient([]);
    const { unmount } = render(
      <HubProvider client={client}>
        <Probe />
      </HubProvider>,
    );

    expect(client.listenerCount()).toBe(1);
    unmount();
    expect(client.listenerCount()).toBe(0);
  });

  it('updates store stats after only an invalid event', async () => {
    const client = new TestClient([]);
    render(
      <HubProvider client={client}>
        <StatsProbe />
      </HubProvider>,
    );

    expect(screen.getByTestId('invalid-count')).toHaveTextContent('0');

    await act(async () => {
      client.emit({ invalid: true });
      await Promise.resolve();
    });

    await waitFor(() => {
      expect(screen.getByTestId('invalid-count')).toHaveTextContent('1');
    });
  });

  it('only accepts valid events into the snapshot', async () => {
    const client = new TestClient([makeEvent(0)]);
    render(
      <HubProvider client={client}>
        <Probe />
      </HubProvider>,
    );

    act(() => {
      client.emit({ invalid: true });
    });

    await waitFor(() => {
      expect(screen.getByTestId('event-count')).toHaveTextContent('1');
    });
  });
});
