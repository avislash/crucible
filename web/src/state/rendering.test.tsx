import { act, render } from '@testing-library/react';
import { useEffect, type ReactElement } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MockHub } from '../api/mock/mockHub';
import { inspectNode } from '../inspector/inspect';
import { useFeed, useInspectDetail, useMapModel } from './derived';
import { deepEqual } from './equality';
import { EventStore } from './eventStore';
import { HubProvider, useStoreStats } from './hub';
import type { NodeRef } from './nodes';

const ROOT = 'cs_0123456789abcdef';
const OTHER = 'cs_1111111111111111';
const METRICS_SESSION = 'cs_9999999999999999';
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const NOW = BASE + 60_000;
const AGENT: NodeRef = { kind: 'agent', session: ROOT };

let nextIndex = 0;

function encodeBase32(value: number, length: number): string {
  let out = '';
  let current = value;
  for (let index = 0; index < length; index += 1) {
    out = `${ID_CHARS[current % ID_CHARS.length] ?? '0'}${out}`;
    current = Math.floor(current / ID_CHARS.length);
  }
  return out;
}

function event(overrides: Readonly<Record<string, unknown>>): Readonly<Record<string, unknown>> {
  const index = nextIndex;
  nextIndex += 1;
  return {
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(BASE + index * 50).toISOString(),
    machine: 'laptop',
    session: ROOT,
    parent_session: null,
    harness: 'claude-code',
    kind: 'session.start',
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  };
}

function metric(index: number): Readonly<Record<string, unknown>> {
  return event({
    kind: 'metric',
    session: METRICS_SESSION,
    ts: new Date(BASE + index * 50).toISOString(),
    data: { host: 'laptop', name: 'cpu_percent', value: 30 + (index % 20) },
  });
}

function tool(session: string, id: string): Readonly<Record<string, unknown>> {
  return event({
    kind: 'tool.start',
    session,
    target: 'Bash',
    data: { tool: 'Bash', tool_use_id: id, input: { command: 'go test ./...' } },
  });
}

const COUNTS = { feed: 0, map: 0, inspector: 0 };

function FeedProbe(): ReactElement {
  useFeed();
  useEffect(() => {
    COUNTS.feed += 1;
  });
  return <></>;
}

function MapProbe(): ReactElement {
  useMapModel(NOW);
  useEffect(() => {
    COUNTS.map += 1;
  });
  return <></>;
}

function InspectorProbe(): ReactElement {
  const stats = useStoreStats();
  useInspectDetail(AGENT, stats);
  useEffect(() => {
    COUNTS.inspector += 1;
  });
  return <></>;
}

async function addEvents(store: EventStore, raws: readonly unknown[]): Promise<void> {
  await act(async () => {
    for (const raw of raws) {
      store.add(raw);
    }
    await Promise.resolve();
  });
}

describe('rendering performance with a busy hub', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    COUNTS.feed = 0;
    COUNTS.map = 0;
    COUNTS.inspector = 0;
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('does not re-render the feed, map or inspector for unrelated metrics', async () => {
    const client = new MockHub({ loop: false });
    const store = new EventStore();

    render(
      <HubProvider client={client} store={store}>
        <FeedProbe />
        <MapProbe />
        <InspectorProbe />
      </HubProvider>,
    );

    await addEvents(store, [
      event({ session: ROOT, kind: 'session.start' }),
      event({ session: OTHER, kind: 'session.start', machine: 'spark-01' }),
      tool(ROOT, 'tool-a'),
    ]);

    const feedBefore = COUNTS.feed;
    const mapBefore = COUNTS.map;
    const inspectorBefore = COUNTS.inspector;
    const detailBefore = inspectNode(store.getSnapshot(), AGENT, store.getStatsSnapshot());

    const statsBefore = store.getStatsSnapshot();
    const metrics = Array.from({ length: 1200 }, (_, index) => metric(index));
    await addEvents(store, metrics);
    expect(store.stats()).toEqual({ invalid: 0, duplicates: 0, evicted: 0 });
    expect(store.getStatsSnapshot()).toBe(statsBefore);

    const detailAfter = inspectNode(store.getSnapshot(), AGENT, store.getStatsSnapshot());
    expect(deepEqual(detailBefore, detailAfter)).toBe(true);

    expect(COUNTS.feed).toBe(feedBefore);
    expect(COUNTS.map).toBe(mapBefore);
    expect(COUNTS.inspector).toBe(inspectorBefore);

    client.close();
  });

  it('re-renders only the views whose selected data changed', async () => {
    const client = new MockHub({ loop: false });
    const store = new EventStore();

    render(
      <HubProvider client={client} store={store}>
        <FeedProbe />
        <MapProbe />
        <InspectorProbe />
      </HubProvider>,
    );

    await addEvents(store, [
      event({ session: ROOT, kind: 'session.start' }),
      event({ session: OTHER, kind: 'session.start', machine: 'spark-01' }),
    ]);

    const feedBefore = COUNTS.feed;
    const mapBefore = COUNTS.map;
    const inspectorBefore = COUNTS.inspector;

    await addEvents(store, [tool(OTHER, 'tool-b')]);

    expect(COUNTS.feed).toBeGreaterThan(feedBefore);
    expect(COUNTS.map).toBeGreaterThan(mapBefore);
    expect(COUNTS.inspector).toBe(inspectorBefore);

    const feedAfterOther = COUNTS.feed;
    const mapAfterOther = COUNTS.map;

    await addEvents(store, [tool(ROOT, 'tool-a')]);

    expect(COUNTS.feed).toBeGreaterThan(feedAfterOther);
    expect(COUNTS.map).toBeGreaterThan(mapAfterOther);
    expect(COUNTS.inspector).toBeGreaterThan(inspectorBefore);

    client.close();
  });
});
