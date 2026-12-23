import { useCallback, useState } from 'react';
import type { TerminalInfo } from '../api/client';
import { usePolling } from '../machines/usePolling';
import { useHubClient } from '../state/hub';

/** How often the hub's hosted-session list is refreshed while visible. */
export const TERMINALS_POLL_MS = 3_000;

/**
 * The hosted sessions the hub reports. Polling pauses while the page is
 * hidden and resumes as soon as it becomes visible again.
 */
export function useTerminals(): readonly TerminalInfo[] {
  const client = useHubClient();
  const [terminals, setTerminals] = useState<readonly TerminalInfo[]>([]);

  const refresh = useCallback(async (): Promise<void> => {
    try {
      setTerminals(await client.terminals());
    } catch {
      // Keep the last known list; polling tries again shortly.
    }
  }, [client]);

  usePolling(refresh, TERMINALS_POLL_MS);

  return terminals;
}
