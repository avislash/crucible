import { useCallback, useSyncExternalStore } from 'react';
import { useHubClient } from './hub';
import { useHubContext } from './hubContext';

/**
 * Whether the hub client is still replaying buffered events after a
 * (re)connect. Kept in its own file so the hub module exports only hooks.
 */
export function useCatchingUp(): boolean {
  const client = useHubClient();
  const { store } = useHubContext();

  const subscribe = useCallback(
    (onStoreChange: () => void) => {
      const unsubscribeClient = client.onCatchingUp(() => {
        onStoreChange();
      });
      const unsubscribeStore = store.subscribeCatchUp(onStoreChange);
      return () => {
        unsubscribeClient();
        unsubscribeStore();
      };
    },
    [client, store],
  );

  const getSnapshot = useCallback(
    () => client.catchingUp() || store.isCatchingUp(),
    [client, store],
  );

  return useSyncExternalStore(subscribe, getSnapshot);
}

/** Number of events processed so far in the current catch-up replay. */
export function useCatchUpCount(): number {
  const { store } = useHubContext();

  const subscribe = useCallback(
    (onStoreChange: () => void) => store.subscribeCatchUp(onStoreChange),
    [store],
  );

  const getSnapshot = useCallback(() => store.getCatchUpCount(), [store]);

  return useSyncExternalStore(subscribe, getSnapshot);
}
