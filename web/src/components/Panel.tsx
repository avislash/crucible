import type { CSSProperties, ReactElement, ReactNode } from 'react';
import styles from './Panel.module.css';

export interface PanelProps {
  readonly label: string;
  readonly header: ReactNode;
  readonly variant?: 'panel' | 'map';
  readonly height?: number;
  readonly minHeight?: number;
  readonly fill?: boolean;
  readonly children?: ReactNode;
}

export function Panel({
  label,
  header,
  variant = 'panel',
  height,
  minHeight,
  fill = false,
  children,
}: PanelProps): ReactElement {
  const classes = [
    styles.panel,
    variant === 'map' ? styles.map : undefined,
    fill ? styles.fill : undefined,
  ]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  const style: CSSProperties = {};
  if (height !== undefined) {
    style.height = height;
  }
  if (minHeight !== undefined) {
    style.minHeight = minHeight;
  }
  const hasStyle = height !== undefined || minHeight !== undefined;

  return (
    <section aria-label={label} className={classes} {...(hasStyle ? { style } : {})}>
      <div className={styles.header}>{header}</div>
      <div className={styles.body}>{children}</div>
    </section>
  );
}
