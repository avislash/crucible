import { useMemo, type ReactElement } from 'react';
import { deriveMachines } from '../hardware/derive';
import { useEvents, useHubStatus, useMachines } from '../state/hub';
import { useNow } from '../state/useNow';
import styles from './FirstRunMap.module.css';

/**
 * The live map before anything has happened: no agents and no events yet.
 * Machine names come from the store rather than the design board's examples.
 */
export function FirstRunMap(): ReactElement {
  const events = useEvents();
  const machines = useMachines();
  const status = useHubStatus();
  const now = useNow(1000);

  const hasModelServer = useMemo(
    () => deriveMachines(events, now).some((machine) => machine.role === 'spark'),
    [events, now],
  );

  const hubText =
    status === 'live' ? 'Hub running' : status === 'connecting' ? 'Hub connecting' : 'Hub offline';

  return (
    <div className={styles.map}>
      <div className={styles.band} aria-hidden="true">
        <span className={styles.bandLabel}>hub · gateway + MCP</span>
      </div>

      <div className={styles.body}>
        <div className={styles.circle} aria-hidden="true" />
        <div className={styles.title}>No agents running yet</div>
        <div className={styles.text}>
          Run <code className={styles.code}>claude</code> or{' '}
          <code className={styles.code}>hermes</code> in any terminal on a paired machine and it
          appears here.
        </div>

        <div className={styles.setup}>
          <span>
            <span className={styles.check}>✓</span> {hubText}
          </span>
          {machines.map((machine) => (
            <span key={machine}>
              <span className={styles.check}>✓</span> {machine} seen
            </span>
          ))}
          {hasModelServer ? null : (
            <span>
              <span className={styles.pending}>○</span> No model server yet
            </span>
          )}
        </div>
      </div>
    </div>
  );
}
