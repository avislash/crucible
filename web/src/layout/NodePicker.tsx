import type { ReactElement } from 'react';
import { Chip } from '../components/Chip';
import { useActiveSessions, useNodes, useSessionLabels } from '../state/hub';
import { nodeColor, nodeKey, nodeTitle, type NodeRef } from '../state/nodes';
import { useSelection } from '../state/selection';
import styles from './NodePicker.module.css';

interface Group {
  readonly label: string;
  readonly items: readonly NodeRef[];
}

export function NodePicker(): ReactElement {
  const activeSessions = useActiveSessions();
  const nodes = useNodes();
  const labels = useSessionLabels();
  const { selected, toggle } = useSelection();

  const selectedKey = selected === null ? null : nodeKey(selected);
  const activeIds = new Set(activeSessions.map((session) => session.id));

  const agentNodes: NodeRef[] = activeSessions.map((session) => ({
    kind: 'agent',
    session: session.id,
  }));
  const stationNodes = nodes.filter(
    (node) => node.kind === 'station' && activeIds.has(node.session),
  );
  const hubNodes: NodeRef[] = [
    { kind: 'hub' },
    ...nodes.filter((node) => node.kind === 'mcp' || node.kind === 'model'),
  ];

  const groups: readonly Group[] = [
    { label: 'Agents', items: agentNodes },
    { label: 'Stations', items: stationNodes },
    { label: 'Hub', items: hubNodes },
  ];

  return (
    <div className={styles.picker}>
      <p className={styles.intro}>The map arrives in a later step. Pick a node to focus it.</p>
      {groups.map((group) => (
        <div key={group.label} className={styles.group}>
          <div className={styles.groupLabel}>{group.label}</div>
          <div className={styles.chips}>
            {group.items.map((node) => {
              const key = nodeKey(node);
              return (
                <Chip
                  key={key}
                  variant="filter"
                  className={styles.nodeChip}
                  pressed={selectedKey !== null && key === selectedKey}
                  onClick={() => {
                    toggle(node);
                  }}
                >
                  <span
                    aria-hidden="true"
                    className={styles.ring}
                    style={{ borderColor: nodeColor(node) }}
                  />
                  <span>{nodeTitle(node, labels)}</span>
                </Chip>
              );
            })}
          </div>
        </div>
      ))}
    </div>
  );
}
