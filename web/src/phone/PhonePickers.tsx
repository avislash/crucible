import { useState, type ReactElement } from 'react';
import { Icon } from '../components/Icon';
import { PickerMenu, type PickerOption } from '../feed/PickerMenu';
import {
  NODE_GROUP_LABELS,
  buildNodePickerEntries,
  buildSessionPickerEntries,
  shortNodeName,
} from '../feed/pickers';
import { href } from '../layout/route';
import { usePinnedAgents } from '../map/pins';
import { useClearedFailures } from '../state/clearedFailures';
import { useAggregateSnapshot, useFeed, useMapModel } from '../state/derived';
import { nodeKey, type NodeRef } from '../state/nodes';
import { useNow } from '../state/useNow';
import styles from './PhonePickers.module.css';

export interface PhonePickersProps {
  readonly sessionId: string;
}

export function PhonePickers({ sessionId }: PhonePickersProps): ReactElement {
  const now = useNow(1000);
  const clearedState = useClearedFailures();
  const cleared = clearedState.points;
  const dismissed = clearedState.dismissed;
  const pins = usePinnedAgents();
  const snapshot = useAggregateSnapshot(now);
  const mapModel = useMapModel(now, clearedState, pins);
  const feed = useFeed();
  const [open, setOpen] = useState(false);
  const [selectedNode, setSelectedNode] = useState<NodeRef | null>(null);

  const sessionEntries = buildSessionPickerEntries(mapModel, now, cleared, feed, dismissed);
  const currentSession = sessionEntries.find((entry) => entry.id === sessionId)?.label ?? sessionId;
  const nodeGroups = buildNodePickerEntries(snapshot, sessionId, now, {
    failuresMode: false,
    cleared,
    dismissed,
    feed,
  });

  const sessionOptions: PickerOption[] = sessionEntries.map((entry) => ({
    key: entry.id,
    label: entry.label,
    selected: entry.id === sessionId,
    activity: entry.activity,
    statusColor: entry.fresh ? 'var(--ok)' : 'var(--text-muted)',
    ...(entry.failureCount > 0 ? { failureCount: entry.failureCount } : {}),
    onSelect: () => {
      window.location.hash = href({ name: 'session', id: entry.id });
      setOpen(false);
    },
  }));
  const nodeOptions: PickerOption[] = [...nodeGroups.active, ...nodeGroups.older].map((entry) => ({
    key: entry.key,
    label: entry.label,
    selected: selectedNode !== null && nodeKey(selectedNode) === entry.key,
    ...(entry.group === null ? {} : { group: NODE_GROUP_LABELS[entry.group] }),
    ...(entry.failureCount > 0 ? { failureCount: entry.failureCount } : {}),
    onSelect: () => {
      setSelectedNode(entry.node);
      setOpen(false);
    },
  }));

  return (
    <div className={styles.wrap}>
      <button
        type="button"
        className={styles.trigger}
        aria-label="Sessions and nodes"
        aria-haspopup="dialog"
        aria-expanded={open}
        onClick={() => {
          setOpen((current) => !current);
        }}
      >
        <Icon name="chevron-down" size={12} />
      </button>
      {open ? (
        <div className={styles.sheet} role="dialog" aria-label="Sessions and nodes">
          <div className={styles.row}>
            <span className={styles.label}>Session</span>
            <PickerMenu
              triggerLabel={currentSession}
              ariaLabel={`Session: ${currentSession}`}
              listLabel="Sessions"
              options={sessionOptions}
            />
          </div>
          <div className={styles.row}>
            <span className={styles.label}>Node</span>
            <PickerMenu
              triggerLabel={selectedNode === null ? 'All nodes' : shortNodeName(selectedNode)}
              ariaLabel={`Node: ${
                selectedNode === null ? 'All nodes' : shortNodeName(selectedNode)
              }`}
              listLabel="Nodes"
              options={nodeOptions}
            />
          </div>
          <button
            type="button"
            className={styles.close}
            onClick={() => {
              setOpen(false);
            }}
          >
            Close
          </button>
        </div>
      ) : null}
    </div>
  );
}
