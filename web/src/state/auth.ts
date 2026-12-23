import { useCallback, useEffect, useState, useSyncExternalStore } from 'react';
import { useHubClient } from './hub';

/** True while the app must show the sign-in page. */
export function useAuthRequired(): boolean {
  const client = useHubClient();
  const subscribe = useCallback(
    (onStoreChange: () => void) => client.onAuthRequired(onStoreChange),
    [client],
  );
  const getSnapshot = useCallback(() => client.authRequired(), [client]);
  return useSyncExternalStore(subscribe, getSnapshot);
}

/**
 * The signed-in user name, or null while it is unknown. The hub reports it
 * through `me()`; a missing session flips `authRequired` and the sign-in page
 * replaces this view.
 */
export function useCurrentUser(): string | null {
  const client = useHubClient();
  const authRequired = useAuthRequired();
  const [username, setUsername] = useState<string | null>(null);

  useEffect(() => {
    if (authRequired) {
      return;
    }

    let cancelled = false;
    client.me().then(
      (me) => {
        if (!cancelled) {
          setUsername(me.username);
        }
      },
      () => {
        if (!cancelled) {
          setUsername(null);
        }
      },
    );

    return () => {
      cancelled = true;
    };
  }, [client, authRequired]);

  return username;
}
