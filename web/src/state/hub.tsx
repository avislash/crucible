import {
  useCallback,
  useEffect,
  useMemo,
  useState,
  useSyncExternalStore,
  type ReactElement,
  type ReactNode,
} from 'react';
import type { HubClient, HubStatus } from '../api/client';
import type { CrucibleEvent } from '../api/event';
import { EventStore, type EventStoreStats } from './eventStore';
import { HubContext, useHubContext, type HubContextValue } from './hubContext';
import { selectNodes, type NodeRef } from './nodes';
import {
  selectActiveSessions,
  selectMachines,
  selectSessionLabels,
  selectSessions,
  type SessionSummary,
} from './selectors';
import { selectTurns, type Turn } from './turns';

export interface HubProviderProps {
  readonly client: HubClient;
  readonly store?: EventStore;
  readonly children: ReactNode;
}

export function HubProvider({
  client,
  store: providedStore,
  children,
}: HubProviderProps): ReactElement {
  const [store] = useState<EventStore>(() => providedStore ?? new EventStore());

  useEffect(() => {
    let cancelled = false;
    const unsubscribe = client.subscribe((raw) => {
      store.add(raw);
    });

    const backfill = async (): Promise<void> => {
      try {
        const raws = await client.recent(500);
        if (!cancelled) {
          store.addMany(raws);
        }
      } catch {
        // Backfill is best effort; live events keep arriving through subscribe.
      }
    };

    void backfill();

    return () => {
      cancelled = true;
      unsubscribe();
    };
  }, [client, store]);

  useEffect(() => {
    store.setCatchingUp(client.catchingUp());
    return client.onCatchingUp((catching) => {
      store.setCatchingUp(catching);
    });
  }, [client, store]);

  const value = useMemo<HubContextValue>(() => ({ client, store }), [client, store]);

  return <HubContext.Provider value={value}>{children}</HubContext.Provider>;
}

function useHubStore(): EventStore {
  return useHubContext().store;
}

export function useHubClient(): HubClient {
  return useHubContext().client;
}

export function useHubStatus(): HubStatus {
  const client = useHubClient();
  const subscribe = useCallback(
    (onStoreChange: () => void) =>
      client.onStatus(() => {
        onStoreChange();
      }),
    [client],
  );
  const getSnapshot = useCallback(() => client.status(), [client]);
  return useSyncExternalStore(subscribe, getSnapshot);
}

export function useEvents(): readonly CrucibleEvent[] {
  const store = useHubStore();
  const subscribe = useCallback(
    (onStoreChange: () => void) => store.subscribe(onStoreChange),
    [store],
  );
  const getSnapshot = useCallback(() => store.getSnapshot(), [store]);
  return useSyncExternalStore(subscribe, getSnapshot);
}

export function useSessions(): readonly SessionSummary[] {
  const events = useEvents();
  return useMemo(() => selectSessions(events), [events]);
}

export function useActiveSessions(): readonly SessionSummary[] {
  const events = useEvents();
  return useMemo(() => selectActiveSessions(events), [events]);
}

export function useMachines(): readonly string[] {
  const events = useEvents();
  return useMemo(() => selectMachines(events), [events]);
}

export function useTurns(): readonly Turn[] {
  const events = useEvents();
  return useMemo(() => selectTurns(events), [events]);
}

export function useSessionLabels(): ReadonlyMap<string, string> {
  const events = useEvents();
  const store = useHubStore();
  return useMemo(() => {
    const labels = new Map<string, string>(selectSessionLabels(events));
    // The aggregate store keeps a session's cwd even after its session.start
    // event has been evicted from the raw event window. Pass 0 so reading
    // labels is pure and does not evict sessions based on render time.
    const snapshot = store.getAggregateSnapshot(0);
    for (const [id, session] of snapshot.sessions) {
      labels.set(id, session.label);
    }
    return labels;
  }, [events, store]);
}

export function useStoreStats(): EventStoreStats {
  const store = useHubStore();
  const subscribe = useCallback(
    (onStoreChange: () => void) => store.subscribe(onStoreChange),
    [store],
  );
  const getSnapshot = useCallback(() => store.getStatsSnapshot(), [store]);
  return useSyncExternalStore(subscribe, getSnapshot);
}

export function useNodes(): readonly NodeRef[] {
  const events = useEvents();
  return useMemo(() => selectNodes(events), [events]);
}
