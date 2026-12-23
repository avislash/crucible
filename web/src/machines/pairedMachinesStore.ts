import type { HubClient, PairedMachine } from '../api/client';
import { startPolling, type PollingHandle } from './usePolling';

export const MACHINES_POLL_INTERVAL_MS = 15_000;

export interface PairedMachinesSnapshot {
  readonly machines: readonly PairedMachine[];
  readonly loaded: boolean;
  readonly error: unknown;
}

export interface PairedMachinesStore {
  subscribe(listener: () => void): () => void;
  getSnapshot(): PairedMachinesSnapshot;
  refresh(): Promise<void>;
}

const EMPTY_SNAPSHOT: PairedMachinesSnapshot = {
  machines: [],
  loaded: false,
  error: null,
};

class ClientMachinesStore implements PairedMachinesStore {
  private readonly client: HubClient;
  private readonly listeners = new Set<() => void>();
  private snapshot: PairedMachinesSnapshot = EMPTY_SNAPSHOT;
  private polling: PollingHandle | null = null;
  private requestSequence = 0;

  constructor(client: HubClient) {
    this.client = client;
  }

  subscribe(listener: () => void): () => void {
    this.listeners.add(listener);
    if (this.listeners.size === 1) {
      this.polling = startPolling(async () => {
        await this.fetch();
      }, MACHINES_POLL_INTERVAL_MS);
    }
    return () => {
      if (!this.listeners.delete(listener)) {
        return;
      }
      if (this.listeners.size === 0) {
        this.polling?.stop();
        this.polling = null;
      }
    };
  }

  getSnapshot(): PairedMachinesSnapshot {
    return this.snapshot;
  }

  refresh(): Promise<void> {
    return this.fetch();
  }

  private notify(): void {
    for (const listener of [...this.listeners]) {
      listener();
    }
  }

  private publish(next: PairedMachinesSnapshot): void {
    this.snapshot = next;
    this.notify();
  }

  private async fetch(): Promise<void> {
    const sequence = ++this.requestSequence;
    try {
      const machines = await this.client.machines();
      if (sequence !== this.requestSequence) {
        return;
      }
      this.publish({ machines, loaded: true, error: null });
    } catch (error) {
      if (sequence !== this.requestSequence) {
        return;
      }
      this.publish({ ...this.snapshot, loaded: true, error });
    }
  }
}

const stores = new WeakMap<HubClient, ClientMachinesStore>();

/** One shared, visible-only 15 s poller for the paired machines of `client`. */
export function pairedMachinesStore(client: HubClient): PairedMachinesStore {
  let store = stores.get(client);
  if (store === undefined) {
    store = new ClientMachinesStore(client);
    stores.set(client, store);
  }
  return store;
}
