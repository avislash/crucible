import type { ReactElement } from 'react';
import { useCatchUpCount } from '../state/useCatchingUp';
import styles from './LoadingHistory.module.css';

/** Steady placeholder shown in the feed and map areas while replaying. */
export function LoadingHistory(): ReactElement {
  const processed = useCatchUpCount();
  return (
    <div className={styles.loading}>
      <span className={styles.title}>Loading history…</span>
      <span className={styles.count}>
        {processed} {processed === 1 ? 'event' : 'events'} processed
      </span>
    </div>
  );
}
