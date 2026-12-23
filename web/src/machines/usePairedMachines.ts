import { useCallback, useSyncExternalStore } from 'react';
import type { PairedMachine } from '../api/client';
import { useHubClient } from '../state/hub';
import { pairedMachinesStore } from './pairedMachinesStore';

export interface PairedMachinesState {
  readonly machines: readonly PairedMachine[];
  readonly loaded: boolean;
  readonly error: unknown;
  readonly refresh: () => Promise<void>;
}

/** The shared machines list, refreshed every 15 s while the page is visible. */
export function usePairedMachines(): PairedMachinesState {
  const client = useHubClient();
  const store = pairedMachinesStore(client);
  const subscribe = useCallback(
    (onStoreChange: () => void) => store.subscribe(onStoreChange),
    [store],
  );
  const getSnapshot = useCallback(() => store.getSnapshot(), [store]);
  const snapshot = useSyncExternalStore(subscribe, getSnapshot);
  const refresh = useCallback(() => store.refresh(), [store]);

  return {
    machines: snapshot.machines,
    loaded: snapshot.loaded,
    error: snapshot.error,
    refresh,
  };
}
