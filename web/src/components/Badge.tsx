import type { ReactElement, ReactNode } from 'react';
import styles from './Badge.module.css';

export type BadgeTone = 'llm' | 'bash' | 'mcp' | 'edit' | 'task' | 'ok' | 'danger';

export interface BadgeProps {
  readonly tone: BadgeTone;
  readonly children: ReactNode;
}

export function Badge({ tone, children }: BadgeProps): ReactElement {
  const classes = [styles.badge, styles[tone]]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');
  return <span className={classes}>{children}</span>;
}
