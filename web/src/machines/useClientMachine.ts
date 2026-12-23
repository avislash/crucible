import { useCallback, useState } from 'react';
import { CLIENT_MACHINE_STORAGE_KEY } from './clientStatus';

/** The machine remembered for the Client chip, or null for the "browser" default. */
export function readClientMachine(): string | null {
  try {
    if (typeof globalThis.localStorage === 'undefined') {
      return null;
    }
    const value = globalThis.localStorage.getItem(CLIENT_MACHINE_STORAGE_KEY);
    if (value === null || value === '' || value === 'browser') {
      return null;
    }
    return value;
  } catch {
    return null;
  }
}

function writeClientMachine(name: string | null): void {
  try {
    if (typeof globalThis.localStorage === 'undefined') {
      return;
    }
    if (name === null) {
      globalThis.localStorage.removeItem(CLIENT_MACHINE_STORAGE_KEY);
    } else {
      globalThis.localStorage.setItem(CLIENT_MACHINE_STORAGE_KEY, name);
    }
  } catch {
    // Remembering the choice is optional; storage can be unavailable.
  }
}

/** The remembered machine, kept in localStorage (`crucible.clientMachine.v1`). */
export function useClientMachine(): readonly [string | null, (name: string | null) => void] {
  const [name, setName] = useState<string | null>(readClientMachine);
  const update = useCallback((next: string | null): void => {
    setName(next);
    writeClientMachine(next);
  }, []);
  return [name, update];
}
