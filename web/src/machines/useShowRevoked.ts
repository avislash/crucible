import { useCallback, useState } from 'react';

export const SHOW_REVOKED_STORAGE_KEY = 'crucible.machines.showRevoked';

function readPreference(): boolean {
  try {
    if (typeof globalThis.localStorage === 'undefined') {
      return false;
    }
    return globalThis.localStorage.getItem(SHOW_REVOKED_STORAGE_KEY) === 'true';
  } catch {
    return false;
  }
}

function writePreference(show: boolean): void {
  try {
    if (typeof globalThis.localStorage === 'undefined') {
      return;
    }
    globalThis.localStorage.setItem(SHOW_REVOKED_STORAGE_KEY, show ? 'true' : 'false');
  } catch {
    // Remembering the choice is optional; storage can be unavailable.
  }
}

/** Whether revoked machines are revealed, remembered in localStorage. */
export function useShowRevoked(): readonly [boolean, (show: boolean) => void] {
  const [show, setShow] = useState<boolean>(readPreference);
  const update = useCallback((next: boolean): void => {
    setShow(next);
    writePreference(next);
  }, []);
  return [show, update];
}
