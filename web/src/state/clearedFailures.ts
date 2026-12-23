import { useSyncExternalStore } from 'react';

/**
 * Failure clear points, keyed by node (station keys include the session).
 * Values are the cleared-up-to timestamp plus the latest cleared failure event
 * id; the id breaks ties when several events share the same millisecond, so
 * newer failures still count after a clear.
 *
 * Individually dismissed failure ids live next to the clear points in the same
 * record, capped so browser storage cannot grow without bound.
 */
export const CLEARED_FAILURES_STORAGE_KEY = 'crucible.clearedFailures.v1';
export const DISMISSED_FAILURE_LIMIT = 5_000;

export interface ClearedPoint {
  readonly ts: number;
  readonly id?: string;
}

export type ClearedFailures = Readonly<Record<string, ClearedPoint>>;

export interface ClearedFailureState {
  readonly points: ClearedFailures;
  readonly dismissed: ReadonlySet<string>;
}

interface CachedState extends ClearedFailureState {
  readonly dismissedOrder: readonly string[];
}

const EMPTY_POINTS: ClearedFailures = Object.freeze({});
const EMPTY_ORDER: readonly string[] = Object.freeze([]);
const EMPTY_DISMISSED: ReadonlySet<string> = new Set<string>();
export const EMPTY_CLEARED_FAILURE_STATE: ClearedFailureState = Object.freeze({
  points: EMPTY_POINTS,
  dismissed: EMPTY_DISMISSED,
});
const EMPTY_STATE: CachedState = Object.freeze({
  points: EMPTY_POINTS,
  dismissed: EMPTY_DISMISSED,
  dismissedOrder: EMPTY_ORDER,
});

let cachedRaw: string | null = null;
let cached: CachedState = EMPTY_STATE;
let storageBroken = false;
const listeners = new Set<() => void>();

function storage(): Storage | null {
  if (storageBroken || typeof globalThis.localStorage === 'undefined') {
    return null;
  }
  return globalThis.localStorage;
}

function parsePoint(entry: unknown): ClearedPoint | null {
  if (typeof entry === 'number' && Number.isFinite(entry)) {
    return { ts: entry };
  }
  if (typeof entry !== 'object' || entry === null || Array.isArray(entry)) {
    return null;
  }
  const record = entry as Record<string, unknown>;
  if (typeof record.ts !== 'number' || !Number.isFinite(record.ts)) {
    return null;
  }
  const id = typeof record.id === 'string' && record.id !== '' ? record.id : undefined;
  return id === undefined ? { ts: record.ts } : { ts: record.ts, id };
}

function parsePoints(value: unknown): ClearedFailures {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    return EMPTY_POINTS;
  }
  const result: Record<string, ClearedPoint> = {};
  for (const [key, entry] of Object.entries(value)) {
    const point = parsePoint(entry);
    if (point !== null) {
      result[key] = point;
    }
  }
  return result;
}

function parseDismissed(value: unknown): readonly string[] {
  if (!Array.isArray(value)) {
    return EMPTY_ORDER;
  }
  const seen = new Set<string>();
  const result: string[] = [];
  for (const entry of value) {
    if (typeof entry === 'string' && entry !== '' && !seen.has(entry)) {
      seen.add(entry);
      result.push(entry);
    }
  }
  return result.length > DISMISSED_FAILURE_LIMIT
    ? result.slice(result.length - DISMISSED_FAILURE_LIMIT)
    : result;
}

function makeState(points: ClearedFailures, dismissedOrder: readonly string[]): CachedState {
  return {
    points,
    dismissed: new Set(dismissedOrder),
    dismissedOrder,
  };
}

function parse(raw: string | null): CachedState {
  if (raw === null || raw === '') {
    return EMPTY_STATE;
  }
  try {
    const value: unknown = JSON.parse(raw);
    if (typeof value !== 'object' || value === null || Array.isArray(value)) {
      return EMPTY_STATE;
    }
    const record = value as Record<string, unknown>;
    // New format: { clears, dismissed }. Older builds stored the clear-point
    // map directly, so fall back to parsing the whole object as points.
    if (Object.hasOwn(record, 'clears') || Object.hasOwn(record, 'dismissed')) {
      return makeState(parsePoints(record.clears), parseDismissed(record.dismissed));
    }
    return makeState(parsePoints(record), EMPTY_ORDER);
  } catch {
    return EMPTY_STATE;
  }
}

function read(): CachedState {
  const store = storage();
  let raw: string | null = null;
  if (store !== null) {
    try {
      raw = store.getItem(CLEARED_FAILURES_STORAGE_KEY);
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

function write(points: ClearedFailures, dismissedOrder: readonly string[]): void {
  const order =
    dismissedOrder.length > DISMISSED_FAILURE_LIMIT
      ? dismissedOrder.slice(dismissedOrder.length - DISMISSED_FAILURE_LIMIT)
      : dismissedOrder;
  cached = makeState(points, order);
  cachedRaw = JSON.stringify({ clears: points, dismissed: order });
  const store = storage();
  if (store !== null) {
    try {
      store.setItem(CLEARED_FAILURES_STORAGE_KEY, cachedRaw);
    } catch {
      storageBroken = true;
    }
  }
  notify();
}

export function getClearedFailures(): ClearedFailures {
  return read().points;
}

export function getClearedFailureState(): ClearedFailureState {
  return read();
}

export function clearFailuresUpTo(nodeKey: string, upToMs: number, failureId?: string): void {
  if (!Number.isFinite(upToMs)) {
    return;
  }
  const current = read();
  const existing = current.points[nodeKey];
  if (existing !== undefined) {
    if (upToMs < existing.ts) {
      return;
    }
    if (upToMs === existing.ts) {
      const nextId =
        failureId !== undefined && (existing.id === undefined || failureId > existing.id)
          ? failureId
          : existing.id;
      if (nextId === existing.id) {
        return;
      }
      write(
        {
          ...current.points,
          [nodeKey]: nextId === undefined ? { ts: existing.ts } : { ts: existing.ts, id: nextId },
        },
        current.dismissedOrder,
      );
      return;
    }
  }
  write(
    {
      ...current.points,
      [nodeKey]: failureId === undefined ? { ts: upToMs } : { ts: upToMs, id: failureId },
    },
    current.dismissedOrder,
  );
}

export function dismissFailure(failureId: string): void {
  if (failureId === '') {
    return;
  }
  const current = read();
  if (current.dismissed.has(failureId)) {
    return;
  }
  write(current.points, [...current.dismissedOrder, failureId]);
}

export function restoreFailure(failureId: string): void {
  const current = read();
  if (!current.dismissed.has(failureId)) {
    return;
  }
  write(
    current.points,
    current.dismissedOrder.filter((id) => id !== failureId),
  );
}

export function isFailureCleared(
  ts: number,
  failureId: string | undefined,
  point: ClearedPoint | undefined,
): boolean {
  if (point === undefined) {
    return false;
  }
  if (ts < point.ts) {
    return true;
  }
  if (ts > point.ts) {
    return false;
  }
  if (point.id === undefined || failureId === undefined) {
    return true;
  }
  return failureId <= point.id;
}

export function isFailureDismissed(
  failureId: string | undefined,
  dismissed: ReadonlySet<string>,
): boolean {
  return failureId !== undefined && dismissed.has(failureId);
}

/** True when a failure is hidden either by a node-wide clear or by ×. */
export function isFailureSeen(
  ts: number,
  failureId: string | undefined,
  point: ClearedPoint | undefined,
  dismissed: ReadonlySet<string>,
): boolean {
  return isFailureDismissed(failureId, dismissed) || isFailureCleared(ts, failureId, point);
}

export function clearAllClearedFailuresForTests(): void {
  cachedRaw = null;
  cached = EMPTY_STATE;
  const store = storage();
  if (store !== null) {
    try {
      store.removeItem(CLEARED_FAILURES_STORAGE_KEY);
    } catch {
      storageBroken = true;
    }
  }
  notify();
}

/** Drops the in-memory cache without touching storage, as a reload would. */
export function reloadClearedFailuresForTests(): void {
  cachedRaw = null;
  cached = EMPTY_STATE;
  notify();
}

export function useClearedFailures(): ClearedFailureState {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    read,
    () => EMPTY_STATE,
  );
}
