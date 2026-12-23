import type { ReactElement, ReactNode } from 'react';
import { useOverviewStats } from '../state/derived';
import { useNow } from '../state/useNow';
import styles from './Inspector.module.css';

interface TileProps {
  readonly label: string;
  readonly danger?: boolean;
  readonly children: ReactNode;
}

function Tile({ label, danger = false, children }: TileProps): ReactElement {
  const valueClass = danger ? `${styles.tileValue} ${styles.dangerValue}` : styles.tileValue;
  return (
    <div className={styles.tile}>
      <div className={styles.tileLabel}>{label}</div>
      <div className={valueClass}>{children}</div>
    </div>
  );
}

function rateValue(value: number | null): ReactNode {
  if (value === null) {
    return '—';
  }
  return (
    <>
      {value}
      <span className={styles.tileUnit}> tok/s</span>
    </>
  );
}

export function InspectorOverview(): ReactElement {
  const now = useNow();
  const stats = useOverviewStats(now);

  return (
    <div className={styles.overview}>
      <p className={styles.help}>
        Click an agent, a station or the hub band to see only its inputs and outputs. The command
        feed and hardware panel filter to match.
      </p>
      <div className={styles.tiles}>
        <Tile label="Anthropic">{rateValue(stats.anthropicTps)}</Tile>
        <Tile label="DeepSeek · Sparks">{rateValue(stats.deepseekTps)}</Tile>
        <Tile label="Model calls / min">{stats.modelCallsPerMin}</Tile>
        <Tile label="Held for approval" danger={stats.heldForApproval > 0}>
          {stats.heldForApproval}
          {stats.heldForApproval === 0 ? (
            <span className={styles.tileEmpty}>Nothing waiting for you.</span>
          ) : null}
        </Tile>
      </div>
    </div>
  );
}
