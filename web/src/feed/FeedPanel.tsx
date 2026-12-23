import {
  useEffect,
  useId,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactElement,
  type RefObject,
} from 'react';
import { Chip } from '../components/Chip';
import { Icon } from '../components/Icon';
import { LoadingHistory } from '../components/LoadingHistory';
import { StatusDot } from '../components/StatusDot';
import { usePinnedAgents } from '../map/pins';
import {
  clearFailuresUpTo,
  dismissFailure,
  restoreFailure,
  useClearedFailures,
} from '../state/clearedFailures';
import { useAggregateSnapshot, useFeed, useMapModel } from '../state/derived';
import { useSessionLabels, useStoreStats } from '../state/hub';
import { nodeKey, nodeTitle } from '../state/nodes';
import { useSelection } from '../state/selection';
import { useCatchingUp } from '../state/useCatchingUp';
import { useNow } from '../state/useNow';
import {
  FEED_LIMIT,
  filterFailures,
  filterFeed,
  filterFeedCleared,
  isFailureFeedItem,
  isFailureItemCleared,
  type FeedItem,
} from './derive';
import { FeedRow } from './FeedRow';
import { PickerMenu, type PickerOption } from './PickerMenu';
import {
  NODE_GROUP_LABELS,
  buildNodePickerEntries,
  buildSessionPickerEntries,
  shortNodeName,
} from './pickers';
import styles from './FeedPanel.module.css';

function FeedPanelContent(): ReactElement {
  const labels = useSessionLabels();
  const feed = useFeed(labels);
  const stats = useStoreStats();
  const now = useNow(1000);
  const clearedState = useClearedFailures();
  const cleared = clearedState.points;
  const dismissed = clearedState.dismissed;
  const pins = usePinnedAgents();
  const snapshot = useAggregateSnapshot(now);
  const mapModel = useMapModel(now, clearedState, pins);
  const {
    selected,
    approval,
    feedMode,
    showClearedFailures,
    inspectedCall,
    canGoBack,
    backTarget,
    selectApproval,
    pickNode,
    showFailures,
    showAllFailures,
    resetFailuresFilter,
    setShowClearedFailures,
    inspectCall,
    back,
  } = useSelection();
  const [confirmClearAll, setConfirmClearAll] = useState(false);
  const clearAllButtonRef = useRef<HTMLButtonElement | null>(null);

  const allItems = feed.slice(0, FEED_LIMIT);
  const key = selected === null ? null : nodeKey(selected);

  let items: readonly FeedItem[];
  let clearedCount: number;
  let header: string;
  let unclearedFailureCount = 0;

  if (feedMode === 'all-failures') {
    const result = filterFailures(feed, null, cleared, showClearedFailures, dismissed);
    items = result.items.slice(0, FEED_LIMIT);
    clearedCount = result.clearedCount;
    header = `failed calls · ${result.items.length} of ${allItems.length}`;
  } else if (feedMode === 'node-failures' && selected !== null && key !== null) {
    const result = filterFailures(feed, key, cleared, showClearedFailures, dismissed);
    items = result.items.slice(0, FEED_LIMIT);
    clearedCount = result.clearedCount;
    unclearedFailureCount = result.totalFailures - result.clearedCount;
    header = `failed calls for ${nodeTitle(selected, labels)} · ${result.items.length} of ${allItems.length}`;
  } else {
    const base = filterFeed(feed, key);
    const result =
      key === null
        ? { items: base, clearedCount: 0, totalFailures: 0 }
        : filterFeedCleared(base, key, cleared, showClearedFailures, dismissed);
    items = result.items.slice(0, FEED_LIMIT);
    clearedCount = result.clearedCount;
    header =
      selected === null
        ? `all agents · last ${allItems.length}`
        : `filtered to ${nodeTitle(selected, labels)} · ${result.items.length} of ${allItems.length}`;
  }

  const clearNodeFailures = (): void => {
    if (key === null) {
      return;
    }
    let latest = 0;
    let latestId: string | undefined;
    for (const item of feed) {
      if (!isFailureFeedItem(item)) {
        continue;
      }
      const nodes = item.kind === 'row' ? item.nodes : (item.nodes ?? []);
      if (!nodes.includes(key)) {
        continue;
      }
      const at = Date.parse(item.at);
      if (!Number.isFinite(at)) {
        continue;
      }
      if (at > latest) {
        latest = at;
        latestId = item.failureId;
      } else if (at === latest && item.failureId !== undefined) {
        if (latestId === undefined || item.failureId > latestId) {
          latestId = item.failureId;
        }
      }
    }
    clearFailuresUpTo(key, Math.max(now, latest), latestId);
  };

  const clearSessionFailures = (): void => {
    if (selected?.kind !== 'agent') {
      return;
    }
    const sessionKey = nodeKey(selected);
    const points = new Map<string, { latest: number; latestId: string | undefined }>();
    for (const item of feed) {
      if (!isFailureFeedItem(item)) {
        continue;
      }
      const nodes = item.kind === 'row' ? item.nodes : (item.nodes ?? []);
      if (!nodes.includes(sessionKey)) {
        continue;
      }
      const at = Date.parse(item.at);
      if (!Number.isFinite(at)) {
        continue;
      }
      for (const node of nodes) {
        if (node === 'hub') {
          continue;
        }
        const existing = points.get(node);
        if (existing === undefined) {
          points.set(node, { latest: at, latestId: item.failureId });
        } else if (at > existing.latest) {
          existing.latest = at;
          existing.latestId = item.failureId;
        } else if (
          at === existing.latest &&
          item.failureId !== undefined &&
          (existing.latestId === undefined || item.failureId > existing.latestId)
        ) {
          existing.latestId = item.failureId;
        }
      }
    }
    for (const [nodeKeyValue, point] of points) {
      clearFailuresUpTo(nodeKeyValue, Math.max(now, point.latest), point.latestId);
    }
    setConfirmClearAll(false);
  };

  const showClearedToggle = clearedCount > 0 && (feedMode !== 'selection' || selected !== null);
  const showClear = feedMode === 'node-failures' && selected !== null && key !== null;
  const isFailureMode = feedMode !== 'selection';
  const isFailureView = feedMode === 'all-failures' || feedMode === 'node-failures';
  const isSessionWideClear = showClear && selected.kind === 'agent';

  const selectedSessionId =
    selected !== null && (selected.kind === 'agent' || selected.kind === 'station')
      ? selected.session
      : null;
  const sessionEntries = buildSessionPickerEntries(mapModel, now, cleared, feed, dismissed);
  const currentSessionEntry =
    selectedSessionId === null
      ? undefined
      : sessionEntries.find((entry) => entry.id === selectedSessionId);
  const currentSessionLabel =
    currentSessionEntry?.label ??
    (selectedSessionId === null
      ? 'Sessions'
      : (labels.get(selectedSessionId) ?? selectedSessionId));
  const nodeGroups = buildNodePickerEntries(
    snapshot,
    selectedSessionId ?? sessionEntries[0]?.id ?? '',
    now,
    { failuresMode: feedMode === 'node-failures', cleared, dismissed, feed },
  );

  const sessionOptions: PickerOption[] = sessionEntries.map((entry) => ({
    key: entry.id,
    label: entry.label,
    selected: entry.id === selectedSessionId,
    activity: entry.activity,
    statusColor: entry.fresh ? 'var(--ok)' : 'var(--text-muted)',
    ...(entry.failureCount > 0 ? { failureCount: entry.failureCount } : {}),
    onSelect: () => {
      pickNode({ kind: 'agent', session: entry.id }, 'selection');
    },
  }));

  const showNodeFailureCounts = feedMode !== 'node-failures';
  const toNodeOption = (entry: (typeof nodeGroups.active)[number]): PickerOption => ({
    key: entry.key,
    label: entry.label,
    selected: selected !== null && nodeKey(selected) === entry.key,
    ...(entry.group === null ? {} : { group: NODE_GROUP_LABELS[entry.group] }),
    ...(showNodeFailureCounts && entry.failureCount > 0
      ? { failureCount: entry.failureCount }
      : {}),
    onSelect: () => {
      pickNode(entry.node, feedMode === 'node-failures' ? 'node-failures' : 'selection');
    },
  });
  const nodeOptions: PickerOption[] = nodeGroups.active.map(toNodeOption);
  const olderNodeOptions: PickerOption[] = nodeGroups.older.map(toNodeOption);

  const failuresPressed =
    selected !== null ? feedMode === 'node-failures' : feedMode === 'all-failures';
  const failuresLabel = selected === null ? 'Failures' : `Failures · ${shortNodeName(selected)}`;

  const backLabel =
    backTarget === null
      ? 'Back'
      : backTarget.selected === null
        ? backTarget.feedMode === 'all-failures'
          ? 'Back to all failures'
          : 'Back to all agents'
        : `Back to ${nodeTitle(backTarget.selected, labels)}`;

  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>): void => {
    if (event.key !== 'Escape' || event.defaultPrevented || !canGoBack) {
      return;
    }
    const target = event.target;
    if (
      target instanceof Element &&
      target.closest('input, textarea, select, [contenteditable="true"]')
    ) {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    back();
  };

  return (
    <div className={styles.panel} onKeyDown={onKeyDown}>
      <div className={styles.header}>
        {canGoBack ? (
          <button type="button" className={styles.back} aria-label={backLabel} onClick={back}>
            <Icon name="chevron-left" size={15} />
          </button>
        ) : null}
        <StatusDot color="var(--ok)" size={7} />
        {selected !== null ? (
          <div className={styles.breadcrumb}>
            <PickerMenu
              triggerLabel={currentSessionLabel}
              ariaLabel={`Session: ${currentSessionLabel}`}
              listLabel="Sessions"
              options={sessionOptions}
            />
            <span aria-hidden="true" className={styles.separator}>
              /
            </span>
            <PickerMenu
              triggerLabel={shortNodeName(selected)}
              ariaLabel={`Node: ${shortNodeName(selected)}`}
              listLabel="Nodes"
              options={nodeOptions}
              olderOptions={olderNodeOptions}
              emptyLabel={feedMode === 'node-failures' ? 'No failures in this session' : undefined}
            />
          </div>
        ) : (
          <span>{header}</span>
        )}
      </div>
      <div className={styles.filterBar}>
        <Chip
          variant="filter"
          pressed={failuresPressed}
          onClick={() => {
            if (selected !== null) {
              if (feedMode === 'node-failures') {
                resetFailuresFilter();
              } else {
                showFailures(selected);
              }
            } else if (feedMode === 'all-failures') {
              resetFailuresFilter();
            } else {
              showAllFailures();
            }
          }}
        >
          {failuresLabel}
          {failuresPressed ? <span aria-hidden="true"> ✓</span> : null}
        </Chip>
        {showClear ? (
          isSessionWideClear ? (
            <button
              ref={clearAllButtonRef}
              type="button"
              className={`${styles.filterAction} ${styles.clearAllButton ?? ''}`}
              aria-label={`Hide all in ${currentSessionLabel}`}
              title={`Hide all in ${currentSessionLabel}`}
              onClick={() => {
                setConfirmClearAll(true);
              }}
            >
              Hide all in {currentSessionLabel}
            </button>
          ) : (
            <button
              type="button"
              className={styles.filterAction}
              aria-label={`Hide failures on ${shortNodeName(selected)}`}
              onClick={clearNodeFailures}
            >
              Hide
            </button>
          )
        ) : null}
        {showClearedToggle ? (
          <button
            type="button"
            className={styles.filterAction}
            aria-pressed={showClearedFailures}
            aria-label={`${showClearedFailures ? 'Hide' : 'Show'} ${clearedCount} hidden failures`}
            onClick={() => {
              setShowClearedFailures(!showClearedFailures);
            }}
          >
            <span>{clearedCount} hidden</span>{' '}
            <span aria-hidden="true">{showClearedFailures ? 'Hide' : 'Show'}</span>
          </button>
        ) : null}
      </div>
      {confirmClearAll && isSessionWideClear ? (
        <ClearAllDialog
          sessionLabel={currentSessionLabel}
          count={unclearedFailureCount}
          returnFocusRef={clearAllButtonRef}
          onCancel={() => {
            setConfirmClearAll(false);
          }}
          onConfirm={clearSessionFailures}
        />
      ) : null}
      {stats.evicted === 0 ? null : (
        <div className={styles.evicted} role="note">
          Older events not shown ({stats.evicted} dropped)
        </div>
      )}
      {items.length === 0 ? (
        <div className={styles.empty}>
          <div className={styles.emptyTitle}>{isFailureMode ? 'No failed calls' : 'Feed'}</div>
          <div>
            {isFailureMode
              ? 'Nothing has failed in this view.'
              : 'Commands appear here as agents run them.'}
          </div>
        </div>
      ) : (
        <ol aria-label="Command feed" className={styles.list}>
          {items.map((item) => {
            const failureId = item.failureId;
            const isFailure = isFailureFeedItem(item);
            const dismissedItem = failureId !== undefined && dismissed.has(failureId);
            const clearedItem = isFailureItemCleared(item, key, cleared, dismissed);
            const showDismiss =
              isFailureView && isFailure && failureId !== undefined && !dismissedItem;
            const showUndo = showClearedFailures && isFailure && dismissedItem;
            return (
              <FeedRow
                key={item.key}
                item={item}
                onSelectApproval={selectApproval}
                dimmed={showClearedFailures && clearedItem}
                {...((item.kind === 'row' && item.result.color === 'danger') ||
                (item.kind === 'gap' && item.warning === true)
                  ? {
                      onInspect: (callKey: string): void => {
                        inspectCall(callKey);
                      },
                    }
                  : {})}
                {...(showDismiss ? { onDismiss: dismissFailure } : {})}
                {...(showUndo ? { onUndo: restoreFailure } : {})}
                selected={
                  (item.kind === 'row' &&
                    ((approval !== null && item.approvalKey === approval) ||
                      (inspectedCall !== null && item.key === inspectedCall))) ||
                  (item.kind === 'gap' &&
                    item.warning === true &&
                    inspectedCall !== null &&
                    item.key === inspectedCall)
                }
              />
            );
          })}
        </ol>
      )}
    </div>
  );
}

function ClearAllDialog({
  sessionLabel,
  count,
  returnFocusRef,
  onCancel,
  onConfirm,
}: {
  readonly sessionLabel: string;
  readonly count: number;
  readonly returnFocusRef: RefObject<HTMLButtonElement | null>;
  readonly onCancel: () => void;
  readonly onConfirm: () => void;
}): ReactElement {
  const cancelRef = useRef<HTMLButtonElement | null>(null);
  const titleId = useId();
  const descId = useId();
  const noun = count === 1 ? 'failure' : 'failures';

  useEffect(() => {
    const previous = document.activeElement;
    const trigger = returnFocusRef.current;
    cancelRef.current?.focus();
    return () => {
      const target = trigger?.isConnected
        ? trigger
        : previous instanceof HTMLElement && previous.isConnected
          ? previous
          : null;
      target?.focus();
    };
  }, [returnFocusRef]);

  return (
    <div className={styles.dialogBackdrop}>
      <div
        role="alertdialog"
        aria-modal="true"
        aria-labelledby={titleId}
        aria-describedby={descId}
        className={styles.dialog}
        onKeyDown={(event) => {
          if (event.key !== 'Escape') {
            return;
          }
          event.preventDefault();
          event.stopPropagation();
          onCancel();
        }}
      >
        <p id={titleId} className={styles.dialogTitle}>
          Hide all {count} {noun} in {sessionLabel}?
        </p>
        <p id={descId} className={styles.dialogBody}>
          They stay in the history and can be shown again from the hidden list.
        </p>
        <div className={styles.dialogActions}>
          <button ref={cancelRef} type="button" className={styles.filterAction} onClick={onCancel}>
            Cancel
          </button>
          <button type="button" className={styles.filterAction} onClick={onConfirm}>
            Hide all
          </button>
        </div>
      </div>
    </div>
  );
}

export function FeedPanel(): ReactElement {
  const catchingUp = useCatchingUp();
  if (catchingUp) {
    return (
      <div className={styles.panel}>
        <div className={styles.header}>
          <StatusDot color="var(--ok)" size={7} />
          <span>Command feed</span>
        </div>
        <LoadingHistory />
      </div>
    );
  }
  return <FeedPanelContent />;
}
