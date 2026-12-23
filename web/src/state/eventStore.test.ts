import { describe, expect, it } from 'vitest';
import { EventStore } from './eventStore';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

function eventId(index: number): string {
  return `evt_01JD6R2V5Q8Z4N7K3M9X2B1C0${ID_CHARS[index % ID_CHARS.length] ?? '0'}`;
}

function makeEvent(index: number): Readonly<Record<string, unknown>> {
  return {
    v: 1,
    id: eventId(index),
    ts: `2026-11-24T14:02:${String(index).padStart(2, '0')}.000Z`,
    machine: 'laptop',
    session: 'cs_0123456789abcdef',
    parent_session: null,
    harness: 'claude-code',
    kind: 'prompt',
    source: 'claude',
    target: '',
    data: {},
  };
}

describe('EventStore', () => {
  it('counts and drops duplicate ids', () => {
    const store = new EventStore();
    expect(store.add(makeEvent(0))).toBe('added');
    expect(store.add(makeEvent(0))).toBe('duplicate');

    expect(store.getSnapshot()).toHaveLength(1);
    expect(store.stats()).toEqual({ invalid: 0, duplicates: 1, evicted: 0 });
  });

  it('counts and drops invalid events', () => {
    const store = new EventStore();
    expect(store.add(null)).toBe('invalid');
    expect(store.add({})).toBe('invalid');
    expect(store.add([])).toBe('invalid');

    expect(store.getSnapshot()).toHaveLength(0);
    expect(store.stats()).toEqual({ invalid: 3, duplicates: 0, evicted: 0 });
  });

  it('evicts the oldest events and keeps arrival order', () => {
    const store = new EventStore({ capacity: 3 });
    for (let index = 0; index < 5; index += 1) {
      expect(store.add(makeEvent(index))).toBe('added');
    }

    expect(store.getSnapshot().map((event) => event.id)).toEqual([
      eventId(2),
      eventId(3),
      eventId(4),
    ]);
    expect(store.stats().evicted).toBe(2);
  });

  it('keeps the snapshot reference stable until something changes', () => {
    const store = new EventStore();
    store.add(makeEvent(0));
    const snapshot = store.getSnapshot();

    store.add(makeEvent(0));
    store.add({});
    expect(store.getSnapshot()).toBe(snapshot);

    store.add(makeEvent(1));
    expect(store.getSnapshot()).not.toBe(snapshot);
  });

  it('keeps the stats snapshot reference stable until a counter changes', () => {
    const store = new EventStore();
    const stats = store.getStatsSnapshot();

    expect(store.getStatsSnapshot()).toBe(stats);

    store.add(makeEvent(0));
    store.add(makeEvent(1));
    expect(store.getStatsSnapshot()).toBe(stats);
  });

  it('notifies once and changes the stats snapshot for an invalid add', async () => {
    const store = new EventStore();
    const events = store.getSnapshot();
    const stats = store.getStatsSnapshot();
    let notifications = 0;
    store.subscribe(() => {
      notifications += 1;
    });

    expect(store.add(null)).toBe('invalid');
    await Promise.resolve();

    expect(notifications).toBe(1);
    expect(store.getSnapshot()).toBe(events);
    expect(store.getStatsSnapshot()).not.toBe(stats);
    expect(store.getStatsSnapshot().invalid).toBe(1);
  });

  it('notifies once and changes the stats snapshot for a duplicate add', async () => {
    const store = new EventStore();
    store.add(makeEvent(0));
    await Promise.resolve();

    const events = store.getSnapshot();
    const stats = store.getStatsSnapshot();
    let notifications = 0;
    store.subscribe(() => {
      notifications += 1;
    });

    expect(store.add(makeEvent(0))).toBe('duplicate');
    await Promise.resolve();

    expect(notifications).toBe(1);
    expect(store.getSnapshot()).toBe(events);
    expect(store.getStatsSnapshot()).not.toBe(stats);
    expect(store.getStatsSnapshot().duplicates).toBe(1);
  });

  it('coalesces ten adds in one tick into one notification', async () => {
    const store = new EventStore();
    let notifications = 0;
    store.subscribe(() => {
      notifications += 1;
    });

    for (let index = 0; index < 10; index += 1) {
      store.add(makeEvent(index));
    }

    await Promise.resolve();
    expect(notifications).toBe(1);
  });

  it('forgets the oldest seen id after four times the capacity', () => {
    const store = new EventStore({ capacity: 2 });

    for (let index = 0; index < 9; index += 1) {
      expect(store.add(makeEvent(index))).toBe('added');
    }

    expect(store.add(makeEvent(0))).toBe('added');
  });

  it('adds many events and stops notifications after unsubscribe', async () => {
    const store = new EventStore();
    let notifications = 0;
    const unsubscribe = store.subscribe(() => {
      notifications += 1;
    });

    store.addMany([makeEvent(0), makeEvent(1), makeEvent(0)]);
    await Promise.resolve();
    expect(store.getSnapshot()).toHaveLength(2);
    expect(notifications).toBe(1);

    unsubscribe();
    store.add(makeEvent(2));
    await Promise.resolve();
    expect(notifications).toBe(1);
  });
});
