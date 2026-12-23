import type { ReactElement, ReactNode } from 'react';
import { meterWidth } from '../styles/tokens';
import styles from './MeterBar.module.css';

export interface MeterBarProps {
  readonly label: string;
  readonly value: ReactNode;
  readonly percent: number;
  readonly color: string;
}

export function MeterBar({ label, value, percent, color }: MeterBarProps): ReactElement {
  return (
    <div className={styles.meter}>
      <div className={styles.row}>
        <span className={styles.label}>{label}</span>
        <span className={styles.value}>{value}</span>
      </div>
      <div className={styles.track}>
        <div
          className={styles.fill}
          style={{ width: `${meterWidth(percent)}%`, background: color }}
        />
      </div>
    </div>
  );
}
