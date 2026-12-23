import type { ReactElement } from 'react';
import styles from './StatusDot.module.css';

export interface StatusDotProps {
  readonly color: string;
  readonly size?: number;
  readonly live?: boolean;
}

export function StatusDot({ color, size = 8, live = false }: StatusDotProps): ReactElement {
  const classes = [styles.dot, live ? styles.live : undefined]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');
  return (
    <span
      aria-hidden="true"
      className={classes}
      style={{ width: size, height: size, background: color }}
    />
  );
}
