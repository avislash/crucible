import type { ReactElement, ReactNode } from 'react';
import styles from './StatChip.module.css';

export interface StatChipProps {
  readonly label: string;
  readonly value: ReactNode;
  readonly mono?: boolean;
  readonly title?: string;
  readonly ariaLabel?: string;
}

export function StatChip({
  label,
  value,
  mono = false,
  title,
  ariaLabel,
}: StatChipProps): ReactElement {
  return (
    <div
      className={styles.chip}
      {...(title === undefined ? {} : { title })}
      {...(ariaLabel === undefined ? {} : { 'aria-label': ariaLabel })}
    >
      <span className={styles.label}>{label}</span>
      <span className={mono ? styles.valueMono : styles.value}>{value}</span>
    </div>
  );
}
