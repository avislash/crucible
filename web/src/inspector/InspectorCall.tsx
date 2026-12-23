import { useMemo, type ReactElement } from 'react';
import { formatClock } from '../feed/format';
import { useEvents } from '../state/hub';
import { inspectCall, inspectGap } from './inspect';
import styles from './Inspector.module.css';

export interface InspectorCallProps {
  readonly callKey: string;
}

export function InspectorCall({ callKey }: InspectorCallProps): ReactElement {
  const events = useEvents();
  const gapDetail = useMemo(() => inspectGap(events, callKey), [events, callKey]);
  const detail = useMemo(() => inspectCall(events, callKey), [events, callKey]);

  if (gapDetail !== null) {
    return (
      <div className={styles.detail}>
        <div className={styles.detailTop}>
          <div className={styles.titleLine}>
            <span className={styles.title}>{gapDetail.title}</span>
          </div>
          <div className={styles.kindLine}>{gapDetail.kindLine}</div>
          <div className={styles.rows}>
            {gapDetail.rows.map((row) => (
              <div key={row.label} className={styles.row}>
                <span className={styles.rowLabel}>{row.label}</span>
                <span className={styles.rowValue}>{row.value}</span>
              </div>
            ))}
          </div>
        </div>
      </div>
    );
  }

  if (detail === null) {
    return (
      <div className={styles.approvalDetail}>
        <div className={styles.ioEmpty}>This call is no longer available.</div>
      </div>
    );
  }

  return (
    <div className={styles.detail}>
      <div className={styles.detailTop}>
        <div className={styles.titleLine}>
          <span className={styles.title}>{detail.command}</span>
        </div>
        <div className={styles.kindLine}>
          {detail.agent} · {detail.route} · {formatClock(detail.at)}
        </div>
        <div className={styles.rows}>
          <div className={styles.row}>
            <span className={styles.rowLabel}>Result</span>
            <span className={detail.failed ? styles.rowValueDanger : styles.rowValue}>
              {detail.result}
            </span>
          </div>
        </div>
      </div>

      <div className={styles.callSections}>
        <section className={styles.callSection} aria-label="Input">
          <div className={styles.callLabel}>Input</div>
          <pre className={styles.callText}>
            {detail.input === '' ? '(no input recorded)' : detail.input}
          </pre>
        </section>
        <section className={styles.callSection} aria-label="Output">
          <div className={styles.callLabel}>Output</div>
          <pre className={styles.callText}>
            {detail.output === '' ? '(no output recorded)' : detail.output}
          </pre>
        </section>
      </div>
    </div>
  );
}
