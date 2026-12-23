import type { ReactElement, ReactNode } from 'react';
import styles from './SectionHeading.module.css';

export interface SectionHeadingProps {
  readonly children: ReactNode;
}

export function SectionHeading({ children }: SectionHeadingProps): ReactElement {
  return <h2 className={styles.heading}>{children}</h2>;
}
