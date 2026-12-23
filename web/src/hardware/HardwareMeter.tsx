import type { ReactElement } from 'react';
import { meterWidth } from '../styles/tokens';
import type { MachineBar } from './derive';
import styles from './hardware.module.css';

export interface HardwareMeterProps {
  readonly bar: MachineBar;
}

export function HardwareMeter({ bar }: HardwareMeterProps): ReactElement {
  const percent = bar.percent;
  const valueClasses =
    percent === null ? `${styles.meterValue} ${styles.meterValueMissing}` : styles.meterValue;

  return (
    <span className={styles.meter}>
      <span className={styles.meterRow}>
        <span className={styles.meterLabel}>{bar.label}</span>
        <span className={valueClasses}>{bar.value}</span>
      </span>
      <span className={styles.track}>
        {percent === null ? null : (
          <span
            className={styles.fill}
            style={{ width: `${meterWidth(percent)}%`, background: bar.color }}
          />
        )}
      </span>
    </span>
  );
}
