import { useSyncExternalStore } from 'react';
import { MAX_ROOT_AGENTS } from './windows';

/** Root sessions pinned onto the map, remembered in localStorage. */
export const PINNED_AGENTS_STORAGE_KEY = 'crucible.pinnedAgents.v1';

const EMPTY: readonly string[] = Object.freeze([]);

let cachedRaw: string | null = null;
let cached: readonly string[] = EMPTY;
let storageBroken = false;
const listeners = new Set<() => void>();

function storage(): Storage | null {
  if (storageBroken || typeof globalThis.localStorage === 'undefined') {
    return null;
  }
  return globalThis.localStorage;
}

function parse(raw: string | null): readonly string[] {
  if (raw === null || raw === '') {
    return EMPTY;
  }
  try {
    const value: unknown = JSON.parse(raw);
    if (!Array.isArray(value)) {
      return EMPTY;
    }
    const result: string[] = [];
    for (const entry of value) {
      if (typeof entry === 'string' && entry !== '' && !result.includes(entry)) {
        result.push(entry);
      }
    }
    return result;
  } catch {
    return EMPTY;
  }
}

function read(): readonly string[] {
  const store = storage();
  let raw: string | null = null;
  if (store !== null) {
    try {
      raw = store.getItem(PINNED_AGENTS_STORAGE_KEY);
    } catch {
      storageBroken = true;
    }
  }
  if (raw === cachedRaw) {
    return cached;
  }
  cachedRaw = raw;
  cached = parse(raw);
  return cached;
}

function notify(): void {
  for (const listener of [...listeners]) {
    listener();
  }
}

function write(next: readonly string[]): void {
  cached = next;
  cachedRaw = JSON.stringify(next);
  const store = storage();
  if (store !== null) {
    try {
      store.setItem(PINNED_AGENTS_STORAGE_KEY, cachedRaw);
    } catch {
      storageBroken = true;
    }
  }
  notify();
}

export function getPinnedAgents(): readonly string[] {
  return read();
}

export function pinAgent(id: string): void {
  const current = read();
  if (current.includes(id)) {
    return;
  }
  const next = [...current, id];
  while (next.length > MAX_ROOT_AGENTS) {
    next.shift();
  }
  write(next);
}

export function unpinAgent(id: string): void {
  const current = read();
  if (!current.includes(id)) {
    return;
  }
  write(current.filter((entry) => entry !== id));
}

export function clearPinnedAgentsForTests(): void {
  cachedRaw = null;
  cached = EMPTY;
  const store = storage();
  if (store !== null) {
    try {
      store.removeItem(PINNED_AGENTS_STORAGE_KEY);
    } catch {
      storageBroken = true;
    }
  }
  notify();
}

export function usePinnedAgents(): readonly string[] {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    read,
    () => EMPTY,
  );
}
