import type { Unsubscribe } from '../api/client';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import { SessionAggregateStore, type AggregateSnapshot } from './sessionAggregates';

export type AddResult = 'added' | 'duplicate' | 'invalid';

const NOTIFY_BURST_WINDOW_MS = 1_000;
const NOTIFY_BURST_LIMIT = 4;
const CATCH_UP_PROGRESS_INTERVAL_MS = 250;

function clockNow(): number {
  return typeof performance !== 'undefined' && typeof performance.now === 'function'
    ? performance.now()
    : Date.now();
}

function scheduleAnimationFrame(callback: () => void): void {
  if (typeof requestAnimationFrame === 'function') {
    requestAnimationFrame(() => {
      callback();
    });
    return;
  }
  setTimeout(callback, 16);
}

export interface EventStoreOptions {
  readonly capacity?: number;
}

export interface EventStoreStats {
  readonly invalid: number;
  readonly duplicates: number;
  readonly evicted: number;
}

export class EventStore {
  private readonly capacity: number;
  private readonly seenLimit: number;
  private readonly seen = new Set<string>();
  private readonly seenOrder: string[] = [];
  private seenHead = 0;
  private readonly listeners = new Set<() => void>();
  private readonly catchUpListeners = new Set<() => void>();
  private readonly aggregates = new SessionAggregateStore();
  private readonly events: CrucibleEvent[] = [];
  private eventsHead = 0;
  private snapshot: readonly CrucibleEvent[] = [];
  private snapshotDirty = false;
  private notifyQueued = false;
  private burstCount = 0;
  private lastNotifiedAt = Number.NEGATIVE_INFINITY;
  private invalidCount = 0;
  private duplicateCount = 0;
  private evictedCount = 0;
  private statsSnapshot: EventStoreStats = Object.freeze({
    invalid: 0,
    duplicates: 0,
    evicted: 0,
  });
  private statsDirty = false;
  private catchingUp = false;
  private catchUpCount = 0;
  private lastCatchUpNotifyAt = Number.NEGATIVE_INFINITY;
  private catchUpNotifyTimer: ReturnType<typeof setTimeout> | null = null;

  constructor(options: EventStoreOptions = {}) {
    this.capacity = Math.max(1, Math.floor(options.capacity ?? 5000));
    this.seenLimit = this.capacity * 4;
  }

  add(raw: unknown): AddResult {
    if (this.catchingUp) {
      this.catchUpCount += 1;
      this.noteCatchUpProgress();
    }

    const parsed = parseEvent(raw);
    if (!parsed.ok) {
      this.invalidCount += 1;
      this.statsDirty = true;
      this.scheduleNotify();
      return 'invalid';
    }

    const event = parsed.event;
    if (this.seen.has(event.id)) {
      this.duplicateCount += 1;
      this.statsDirty = true;
      this.scheduleNotify();
      return 'duplicate';
    }

    this.seen.add(event.id);
    this.seenOrder.push(event.id);
    while (this.seenOrder.length - this.seenHead > this.seenLimit) {
      const oldest = this.seenOrder[this.seenHead];
      this.seenHead += 1;
      if (oldest !== undefined) {
        this.seen.delete(oldest);
      }
    }
    if (this.seenHead > this.seenLimit) {
      this.seenOrder.splice(0, this.seenHead);
      this.seenHead = 0;
    }

    this.events.push(event);
    this.aggregates.add(event);
    const size = this.events.length - this.eventsHead;
    if (size > this.capacity) {
      const overflow = size - this.capacity;
      this.evictedCount += overflow;
      this.statsDirty = true;
      this.eventsHead += overflow;
    }
    if (this.eventsHead > this.capacity) {
      this.events.splice(0, this.eventsHead);
      this.eventsHead = 0;
    }

    this.snapshotDirty = true;
    this.scheduleNotify();
    return 'added';
  }

  addMany(raws: readonly unknown[]): void {
    for (const raw of raws) {
      this.add(raw);
    }
  }

  getSnapshot(): readonly CrucibleEvent[] {
    if (this.snapshotDirty) {
      this.snapshot = Object.freeze(this.events.slice(this.eventsHead));
      this.snapshotDirty = false;
    }
    return this.snapshot;
  }

  subscribe(listener: () => void): Unsubscribe {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  getAggregateSnapshot(now: number): AggregateSnapshot {
    return this.aggregates.snapshot(now);
  }

  setCatchingUp(catching: boolean): void {
    if (this.catchingUp === catching) {
      return;
    }
    this.catchingUp = catching;
    this.aggregates.setCatchingUp(catching);
    this.clearCatchUpNotifyTimer();
    if (catching) {
      this.catchUpCount = 0;
      this.lastCatchUpNotifyAt = Number.NEGATIVE_INFINITY;
    }
    this.notifyCatchUp();
    this.queueNotify();
  }

  isCatchingUp(): boolean {
    return this.catchingUp;
  }

  getCatchUpCount(): number {
    return this.catchUpCount;
  }

  subscribeCatchUp(listener: () => void): Unsubscribe {
    this.catchUpListeners.add(listener);
    return () => {
      this.catchUpListeners.delete(listener);
    };
  }

  getStatsSnapshot(): EventStoreStats {
    if (this.statsDirty) {
      this.statsSnapshot = Object.freeze({
        invalid: this.invalidCount,
        duplicates: this.duplicateCount,
        evicted: this.evictedCount,
      });
      this.statsDirty = false;
    }
    return this.statsSnapshot;
  }

  stats(): EventStoreStats {
    return {
      invalid: this.invalidCount,
      duplicates: this.duplicateCount,
      evicted: this.evictedCount,
    };
  }

  private scheduleNotify(): void {
    if (this.catchingUp) {
      return;
    }
    this.queueNotify();
  }

  private noteCatchUpProgress(): void {
    const now = clockNow();
    const elapsed = now - this.lastCatchUpNotifyAt;
    if (elapsed >= CATCH_UP_PROGRESS_INTERVAL_MS) {
      this.lastCatchUpNotifyAt = now;
      this.notifyCatchUp();
      return;
    }
    if (this.catchUpNotifyTimer !== null) {
      return;
    }
    const delay = Math.max(1, Math.ceil(CATCH_UP_PROGRESS_INTERVAL_MS - elapsed));
    this.catchUpNotifyTimer = setTimeout(() => {
      this.catchUpNotifyTimer = null;
      if (!this.catchingUp) {
        return;
      }
      this.lastCatchUpNotifyAt = clockNow();
      this.notifyCatchUp();
    }, delay);
  }

  private clearCatchUpNotifyTimer(): void {
    if (this.catchUpNotifyTimer !== null) {
      clearTimeout(this.catchUpNotifyTimer);
      this.catchUpNotifyTimer = null;
    }
  }

  private notifyCatchUp(): void {
    for (const listener of [...this.catchUpListeners]) {
      listener();
    }
  }

  private queueNotify(): void {
    if (this.notifyQueued) {
      return;
    }
    this.notifyQueued = true;
    const now = clockNow();
    if (now - this.lastNotifiedAt > NOTIFY_BURST_WINDOW_MS) {
      this.burstCount = 0;
    } else {
      this.burstCount += 1;
    }
    // Small, isolated updates stay on the microtask so tests and quiet live
    // traffic see updates immediately. A replay is thousands of updates in
    // quick succession; once a burst is detected, coalesce into one
    // notification per animation frame instead of re-rendering per event.
    if (this.burstCount >= NOTIFY_BURST_LIMIT) {
      scheduleAnimationFrame(() => {
        this.flushNotify();
      });
      return;
    }
    queueMicrotask(() => {
      this.flushNotify();
    });
  }

  private flushNotify(): void {
    this.notifyQueued = false;
    this.lastNotifiedAt = clockNow();
    for (const listener of [...this.listeners]) {
      listener();
    }
  }
}
