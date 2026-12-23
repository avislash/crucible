import { useState, type ReactElement } from 'react';
import { Badge } from '../components/Badge';
import { Chip } from '../components/Chip';
import { formatClock } from '../feed/format';
import { useInspectDetail } from '../state/derived';
import { useSessionLabels, useStoreStats } from '../state/hub';
import { nodeKey, type NodeRef } from '../state/nodes';
import { useOptionalSelection } from '../state/selection';
import styles from './Inspector.module.css';

type IoFilter = 'all' | 'in' | 'out';

interface FilterState {
  readonly key: string;
  readonly filter: IoFilter;
}

export interface InspectorDetailProps {
  readonly node: NodeRef;
}

export function InspectorDetail({ node }: InspectorDetailProps): ReactElement {
  const stats = useStoreStats();
  const labels = useSessionLabels();
  const selection = useOptionalSelection();
  const key = nodeKey(node);

  const [state, setState] = useState<FilterState>(() => ({ key, filter: 'all' }));
  if (state.key !== key) {
    // Reset the chip choice whenever the focused node changes, including
    // when the user comes back to a node they had filtered before.
    setState({ key, filter: 'all' });
  }
  const filter: IoFilter = state.key === key ? state.filter : 'all';

  const setFilter = (next: IoFilter): void => {
    setState({ key, filter: next });
  };

  const detail = useInspectDetail(node, stats, labels);
  const io =
    filter === 'all'
      ? detail.io
      : detail.io.filter((item) => (filter === 'in' ? item.dir === 'IN' : item.dir === 'OUT'));

  return (
    <div className={styles.detail}>
      <div className={styles.detailTop}>
        <div className={styles.titleLine}>
          <span aria-hidden="true" className={styles.ring} style={{ borderColor: detail.color }} />
          <span className={styles.title}>{detail.title}</span>
        </div>
        <div className={styles.kindLine}>{detail.kindLine}</div>
        <div className={styles.rows}>
          {detail.rows.map((row) =>
            row.label === 'Failures' && selection !== null ? (
              <button
                key={row.label}
                type="button"
                className={styles.failuresRow}
                aria-label="Failures"
                onClick={() => {
                  selection.showFailures(node);
                }}
              >
                <span className={styles.rowLabel}>{row.label}</span>
                <span className={row.tone === 'danger' ? styles.rowValueDanger : styles.rowValue}>
                  {row.value}
                </span>
              </button>
            ) : (
              <div key={row.label} className={styles.row}>
                <span className={styles.rowLabel}>{row.label}</span>
                <span className={row.tone === 'danger' ? styles.rowValueDanger : styles.rowValue}>
                  {row.value}
                </span>
              </div>
            ),
          )}
        </div>
      </div>

      <div className={styles.chips}>
        <Chip
          variant="filter"
          pressed={filter === 'all'}
          onClick={() => {
            setFilter('all');
          }}
        >
          All
        </Chip>
        <Chip
          variant="filter"
          pressed={filter === 'in'}
          onClick={() => {
            setFilter('in');
          }}
        >
          Inputs
        </Chip>
        <Chip
          variant="filter"
          pressed={filter === 'out'}
          onClick={() => {
            setFilter('out');
          }}
        >
          Outputs
        </Chip>
      </div>

      <div className={styles.io}>
        {io.length === 0 ? (
          <div className={styles.ioEmpty}>No inputs or outputs yet.</div>
        ) : (
          io.map((item) => (
            <div key={item.key} className={styles.ioItem}>
              <div className={styles.ioLine1}>
                <Badge tone={item.dir === 'IN' ? 'llm' : 'edit'}>{item.dir}</Badge>
                <span className={styles.ioPeer}>{item.peer}</span>
                <time className={styles.ioTime} dateTime={item.at}>
                  {formatClock(item.at)}
                </time>
              </div>
              <div className={styles.ioText}>{item.text}</div>
            </div>
          ))
        )}
      </div>
    </div>
  );
}
