import { useMemo, useState, type ReactElement } from 'react';
import { Panel } from '../components/Panel';
import { StatusDot } from '../components/StatusDot';
import { formatClock } from '../feed/format';
import { href } from '../layout/route';
import type { SessionSummary } from '../state/selectors';
import { useEvents, useSessions } from '../state/hub';
import { useNow } from '../state/useNow';
import {
  deriveTranscript,
  sessionHeader,
  type ToolStatus,
  type TranscriptDelegated,
  type TranscriptItem,
  type TranscriptTool,
} from '../phone/derive';
import styles from './TranscriptPanel.module.css';

function statusSymbol(status: ToolStatus): { symbol: string; className: string } {
  switch (status) {
    case 'running':
      return { symbol: '◐', className: styles.statusWarn ?? '' };
    case 'ok':
      return { symbol: '✓', className: styles.statusOk ?? '' };
    case 'error':
      return { symbol: '✗', className: styles.statusDanger ?? '' };
    case 'delegated':
      return { symbol: '↗', className: styles.statusWarn ?? '' };
  }
}

function ToolCard({
  item,
  open,
  onToggle,
}: {
  readonly item: TranscriptTool;
  readonly open: boolean;
  readonly onToggle: () => void;
}): ReactElement {
  const status = statusSymbol(item.status);

  return (
    <button type="button" className={styles.toolCard} aria-expanded={open} onClick={onToggle}>
      <span className={styles.toolRow}>
        <span className={`${styles.toolStatus} ${status.className}`}>{status.symbol}</span>
        <span className={styles.toolName}>{item.tool}</span>
        <span className={styles.toolArg}>{item.arg}</span>
        <span className={styles.toolChevron}>{open ? '▴' : '▾'}</span>
      </span>
      {open && item.output !== null ? (
        <span className={styles.toolOutput}>{item.output}</span>
      ) : null}
    </button>
  );
}

function DelegatedCard({
  item,
  open,
  onToggle,
}: {
  readonly item: TranscriptDelegated;
  readonly open: boolean;
  readonly onToggle: () => void;
}): ReactElement {
  const detail = item.detail === null ? item.label : `${item.label} · ${item.detail}`;

  return (
    <button type="button" className={styles.toolCard} aria-expanded={open} onClick={onToggle}>
      <span className={styles.toolRow}>
        <span className={`${styles.toolStatus} ${styles.statusWarn}`}>↗</span>
        <span className={styles.toolName}>Delegated</span>
        <span className={styles.toolArg}>{detail}</span>
        <span className={styles.toolChevron}>{open ? '▴' : '▾'}</span>
      </span>
      {open && item.output !== null ? (
        <span className={styles.toolOutput}>{item.output}</span>
      ) : null}
    </button>
  );
}

function TranscriptItemView({
  item,
  open,
  onToggle,
}: {
  readonly item: TranscriptItem;
  readonly open: boolean;
  readonly onToggle: () => void;
}): ReactElement {
  switch (item.kind) {
    case 'prompt':
      return <div className={styles.promptBubble}>{item.text}</div>;
    case 'assistant':
      return <div className={styles.assistantText}>{item.text}</div>;
    case 'tool':
      return <ToolCard item={item} open={open} onToggle={onToggle} />;
    case 'delegated':
      return <DelegatedCard item={item} open={open} onToggle={onToggle} />;
  }
}

function endedText(session: SessionSummary): string {
  if (session.endedAt === undefined) {
    return 'Session ended · read-only transcript.';
  }
  return `Session ended · ${formatClock(session.endedAt).slice(0, 5)} · read-only transcript.`;
}

function TranscriptDetail({ session }: { readonly session: SessionSummary }): ReactElement {
  const events = useEvents();
  const now = useNow(1000);
  const header = sessionHeader(session);
  const transcript = useMemo(
    () => deriveTranscript(events, session.id, now, session.active),
    [events, session.id, now, session.active],
  );
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() => new Set<string>());

  const toggle = (key: string): void => {
    setExpanded((previous) => {
      const next = new Set(previous);
      if (next.has(key)) {
        next.delete(key);
      } else {
        next.add(key);
      }
      return next;
    });
  };

  return (
    <Panel
      label="Session transcript"
      fill
      header={
        <>
          <a className={styles.back} href={href({ name: 'sessions' })}>
            ‹ Sessions
          </a>
          <h1 className={styles.title}>{header.title}</h1>
          <span className={styles.subtitle}>{header.subtitle}</span>
          <span className={styles.readOnly}>Read-only</span>
        </>
      }
    >
      <div className={styles.transcript}>
        {session.active ? null : (
          <div role="note" className={styles.endedNote}>
            {endedText(session)}
          </div>
        )}

        {transcript.items.length === 0 ? (
          <p className={styles.empty}>No messages in this session yet.</p>
        ) : (
          transcript.items.map((item) => (
            <TranscriptItemView
              key={item.key}
              item={item}
              open={expanded.has(item.key)}
              onToggle={() => {
                toggle(item.key);
              }}
            />
          ))
        )}

        {transcript.running === null ? null : (
          <div className={styles.runningLine}>
            <StatusDot color="var(--warn)" size={8} live />
            <span>{transcript.running.text}</span>
          </div>
        )}
      </div>
    </Panel>
  );
}

export interface TranscriptPanelProps {
  readonly id: string;
}

export function TranscriptPanel({ id }: TranscriptPanelProps): ReactElement {
  const sessions = useSessions();
  const session = sessions.find((candidate) => candidate.id === id);

  if (session === undefined) {
    return (
      <Panel label="Session transcript" fill header={<h1 className={styles.title}>Session</h1>}>
        <div className={styles.transcript}>
          <p className={styles.empty}>Not available yet.</p>
        </div>
      </Panel>
    );
  }

  return <TranscriptDetail key={session.id} session={session} />;
}
