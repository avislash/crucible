import { useMemo, useState, type ReactElement } from 'react';
import { href } from '../layout/route';
import { useEvents } from '../state/hub';
import { useNow } from '../state/useNow';
import { deriveSessionRows, type SessionRow } from './derive';
import styles from './PhoneSessions.module.css';

type Tab = 'running' | 'past';

function stateClass(tone: SessionRow['stateTone']): string {
  switch (tone) {
    case 'ok':
      return styles.stateOk ?? '';
    case 'danger':
      return styles.stateDanger ?? '';
    case 'warn':
      return styles.stateWarn ?? '';
    case 'muted':
      return styles.stateMuted ?? '';
  }
}

function badgeClass(tone: SessionRow['badgeTone']): string {
  switch (tone) {
    case 'claude':
      return styles.badgeClaude ?? '';
    case 'hermes':
      return styles.badgeHermes ?? '';
    case 'other':
      return styles.badgeOther ?? '';
  }
}

function SessionRowView({
  row,
  open,
  onToggle,
}: {
  readonly row: SessionRow;
  readonly open: boolean;
  readonly onToggle: () => void;
}): ReactElement {
  const classes = [styles.row, open ? styles.rowOpen : undefined]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return (
    <div className={classes}>
      <button type="button" className={styles.rowButton} aria-expanded={open} onClick={onToggle}>
        <span className={`${styles.badge} ${badgeClass(row.badgeTone)}`}>{row.badge}</span>
        <span className={styles.rowBody}>
          <span className={styles.rowLabel}>{row.label}</span>
          <span className={styles.rowTitle}>{row.title}</span>
          <span className={styles.rowWhere}>{row.where}</span>
        </span>
        <span className={`${styles.state} ${stateClass(row.stateTone)}`}>{row.state}</span>
      </button>

      {open ? (
        <div className={styles.rowDetails}>
          {row.summary === null ? null : <div className={styles.rowSummary}>{row.summary}</div>}
          {row.stats === null ? null : <div className={styles.rowStats}>{row.stats}</div>}
          <div className={styles.rowActions}>
            <a
              className={styles.transcriptAction}
              href={href({ name: 'session', id: row.id })}
              aria-label={`Transcript for ${row.title} (${row.harness} on ${row.machine})`}
            >
              Transcript
            </a>
            {row.active ? (
              <a className={styles.openAction} href={href({ name: 'session', id: row.id })}>
                Open
              </a>
            ) : (
              <button type="button" className={styles.resumeAction} disabled aria-disabled="true">
                Resume
              </button>
            )}
          </div>
        </div>
      ) : null}
    </div>
  );
}

export function PhoneSessions(): ReactElement {
  const events = useEvents();
  const now = useNow(1000);
  const [tab, setTab] = useState<Tab>('running');
  const [openId, setOpenId] = useState<string | null | undefined>(undefined);

  const rows = useMemo(() => deriveSessionRows(events, now), [events, now]);
  const selected = tab === 'running' ? rows.running : rows.past;
  const effectiveOpenId = openId === undefined ? (selected[0]?.id ?? null) : openId;

  const emptyText =
    rows.running.length + rows.past.length === 0
      ? 'No sessions yet.'
      : tab === 'running'
        ? 'No running sessions.'
        : 'No past sessions.';

  return (
    <>
      <header className={styles.header}>
        <h1 className={styles.title}>Sessions</h1>
        <div role="group" aria-label="Show" className={styles.segment}>
          <button
            type="button"
            className={`${styles.segmentButton} ${tab === 'running' ? styles.segmentOn : ''}`}
            aria-pressed={tab === 'running'}
            onClick={() => {
              setTab('running');
              setOpenId(null);
            }}
          >
            Running · {rows.running.length}
          </button>
          <button
            type="button"
            className={`${styles.segmentButton} ${tab === 'past' ? styles.segmentOn : ''}`}
            aria-pressed={tab === 'past'}
            onClick={() => {
              setTab('past');
              setOpenId(null);
            }}
          >
            Past
          </button>
        </div>
      </header>

      <div className={styles.content}>
        {selected.length === 0 ? (
          <p className={styles.empty}>{emptyText}</p>
        ) : (
          selected.map((row) => (
            <SessionRowView
              key={row.id}
              row={row}
              open={effectiveOpenId === row.id}
              onToggle={() => {
                setOpenId(effectiveOpenId === row.id ? null : row.id);
              }}
            />
          ))
        )}
      </div>
    </>
  );
}
