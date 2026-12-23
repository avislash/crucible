import { useCallback, useRef, useSyncExternalStore } from 'react';
import type { CrucibleEvent } from '../api/event';
import { deriveApprovalBoard, type ApprovalBoard } from '../approvals/derive';
import { deriveFeed, type FeedItem } from '../feed/derive';
import { deriveMachines, linkedMachineHosts, type HardwareMachine } from '../hardware/derive';
import {
  inspectNode,
  overviewStats,
  type NodeDetail,
  type OverviewStats,
} from '../inspector/inspect';
import { deriveMapFromAggregates, type MapModel } from '../map/derive';
import { derivePendingApprovals, type ApprovalSummary } from '../phone/derive';
import type { EventStoreStats } from './eventStore';
import { deepEqual } from './equality';
import { EMPTY_CLEARED_FAILURE_STATE, type ClearedFailureState } from './clearedFailures';
import { useHubContext } from './hubContext';
import type { NodeRef } from './nodes';
import type { AggregateSnapshot } from './sessionAggregates';

type Selector<T> = (events: readonly CrucibleEvent[]) => T;

/**
 * Subscribe to the event store through a selector. The selector runs after
 * each event, but the component only re-renders when the selected value
 * changes structurally. A new selector (for example after the clock or a
 * selected node changed) invalidates the cached value.
 */
export function useEventSelector<T>(selector: Selector<T>): T {
  const { store } = useHubContext();
  const cache = useRef<{
    readonly events: readonly CrucibleEvent[];
    readonly selector: Selector<T>;
    readonly value: T;
  } | null>(null);

  const subscribe = useCallback(
    (onStoreChange: () => void) => store.subscribe(onStoreChange),
    [store],
  );

  const getSnapshot = useCallback((): T => {
    const events = store.getSnapshot();
    const cached = cache.current;
    if (cached !== null && cached.events === events && cached.selector === selector) {
      return cached.value;
    }

    const next = selector(events);
    if (cached !== null && deepEqual(cached.value, next)) {
      cache.current = { events, selector, value: cached.value };
      return cached.value;
    }

    cache.current = { events, selector, value: next };
    return next;
  }, [store, selector]);

  return useSyncExternalStore(subscribe, getSnapshot);
}

export function useFeed(labels?: ReadonlyMap<string, string>): readonly FeedItem[] {
  const selector = useCallback(
    (events: readonly CrucibleEvent[]) => deriveFeed(events, labels),
    [labels],
  );
  return useEventSelector(selector);
}

const NO_PINS: readonly string[] = Object.freeze([]);

export function useAggregateSnapshot(now: number): AggregateSnapshot {
  const { store } = useHubContext();
  const subscribe = useCallback(
    (onStoreChange: () => void) => store.subscribe(onStoreChange),
    [store],
  );
  const getSnapshot = useCallback(() => store.getAggregateSnapshot(now), [store, now]);
  return useSyncExternalStore(subscribe, getSnapshot);
}

interface MapCache {
  readonly aggregates: AggregateSnapshot;
  readonly now: number;
  readonly cleared: ClearedFailureState;
  readonly pinned: readonly string[];
  readonly value: MapModel;
}

export function useMapModel(
  now: number,
  clearedFailures: ClearedFailureState = EMPTY_CLEARED_FAILURE_STATE,
  pinnedAgents: readonly string[] = NO_PINS,
): MapModel {
  const { store } = useHubContext();
  const cache = useRef<MapCache | null>(null);

  const subscribe = useCallback(
    (onStoreChange: () => void) => store.subscribe(onStoreChange),
    [store],
  );

  const getSnapshot = useCallback((): MapModel => {
    const aggregates = store.getAggregateSnapshot(now);
    const cached = cache.current;
    if (
      cached !== null &&
      cached.aggregates === aggregates &&
      cached.now === now &&
      cached.cleared === clearedFailures &&
      cached.pinned === pinnedAgents
    ) {
      return cached.value;
    }

    const previousSlots = cached?.value.slots;
    const next = deriveMapFromAggregates(aggregates, now, {
      clearedFailures: clearedFailures.points,
      dismissedFailures: clearedFailures.dismissed,
      pinnedAgents,
      ...(previousSlots === undefined ? {} : { slots: previousSlots }),
    });
    if (
      cached !== null &&
      cached.cleared === clearedFailures &&
      cached.pinned === pinnedAgents &&
      deepEqual(cached.value, next)
    ) {
      cache.current = {
        aggregates,
        now,
        cleared: clearedFailures,
        pinned: pinnedAgents,
        value: cached.value,
      };
      return cached.value;
    }

    cache.current = {
      aggregates,
      now,
      cleared: clearedFailures,
      pinned: pinnedAgents,
      value: next,
    };
    return next;
  }, [store, now, clearedFailures, pinnedAgents]);

  return useSyncExternalStore(subscribe, getSnapshot);
}

export function useInspectDetail(
  node: NodeRef,
  stats: EventStoreStats,
  labels?: ReadonlyMap<string, string>,
): NodeDetail {
  const selector = useCallback(
    (events: readonly CrucibleEvent[]) => inspectNode(events, node, stats, labels),
    [node, stats, labels],
  );
  return useEventSelector(selector);
}

export function useOverviewStats(now: number): OverviewStats {
  const selector = useCallback(
    (events: readonly CrucibleEvent[]) => overviewStats(events, now),
    [now],
  );
  return useEventSelector(selector);
}

export function useApprovalBoard(): ApprovalBoard {
  const selector = useCallback(
    (events: readonly CrucibleEvent[]) => deriveApprovalBoard(events),
    [],
  );
  return useEventSelector(selector);
}

export function useHardwareMachines(now: number): readonly HardwareMachine[] {
  const selector = useCallback(
    (events: readonly CrucibleEvent[]) => deriveMachines(events, now),
    [now],
  );
  return useEventSelector(selector);
}

export function useLinkedMachineHosts(
  selected: NodeRef | null,
  machines: readonly HardwareMachine[],
): ReadonlySet<string> {
  const selector = useCallback(
    (events: readonly CrucibleEvent[]) => linkedMachineHosts(events, selected, machines),
    [selected, machines],
  );
  return useEventSelector(selector);
}

export function usePendingApprovals(): ApprovalSummary {
  const selector = useCallback(
    (events: readonly CrucibleEvent[]) => derivePendingApprovals(events),
    [],
  );
  return useEventSelector(selector);
}
