import { useId, useMemo, useState, type ReactElement } from 'react';
import { hubFailure } from '../api/client';
import { ContextRing } from '../components/ContextRing';
import { StatusDot } from '../components/StatusDot';
import { formatClock } from '../feed/format';
import { href } from '../layout/route';
import { machineActionError } from '../machines/derive';
import { useAggregateSnapshot } from '../state/derived';
import type { SessionSummary } from '../state/selectors';
import { useEvents, useHubClient, useSessions } from '../state/hub';
import { useNow } from '../state/useNow';
import { useTerminals } from '../terminal/useTerminals';
import { XtermView } from '../terminal/XtermView';
import {
  deriveSessionContext,
  deriveTranscript,
  sessionHeader,
  type ToolStatus,
  type TranscriptDelegated,
  type TranscriptItem,
  type TranscriptTool,
} from './derive';
import { PhonePickers } from './PhonePickers';
import { useTerminalChannel } from './useTerminalChannel';
import styles from './PhoneSession.module.css';

type View = 'chat' | 'terminal';

interface ToolStatusDisplay {
  readonly symbol: string;
  readonly className: string;
}

function toolStatusDisplay(status: ToolStatus): ToolStatusDisplay {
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
  const status = toolStatusDisplay(item.status);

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
  const arg = item.detail === null ? item.label : `${item.label} · ${item.detail}`;

  return (
    <button type="button" className={styles.toolCard} aria-expanded={open} onClick={onToggle}>
      <span className={styles.toolRow}>
        <span className={`${styles.toolStatus} ${styles.statusWarn}`}>↗</span>
        <span className={styles.toolName}>Delegated</span>
        <span className={styles.toolArg}>{arg}</span>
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

function SessionDetail({ session }: { readonly session: SessionSummary }): ReactElement {
  const client = useHubClient();
  const events = useEvents();
  const now = useNow(1000);
  const aggregates = useAggregateSnapshot(now);
  const header = sessionHeader(session);
  const context = useMemo(
    () => deriveSessionContext(aggregates, events, session.id),
    [aggregates, events, session.id],
  );
  const transcript = useMemo(
    () => deriveTranscript(events, session.id, now, session.active),
    [events, session.id, now, session.active],
  );
  const terminals = useTerminals();
  const terminalInfo = terminals.find((info) => info.session === session.id);
  const terminalMachine = terminalInfo?.machine ?? session.machine;
  const [turnedOn, setTurnedOn] = useState(false);
  const [confirmingTurnOn, setConfirmingTurnOn] = useState(false);
  const [turningOn, setTurningOn] = useState(false);
  const [terminalError, setTerminalError] = useState<string | null>(null);
  const terminalAllowed = turnedOn || (terminalInfo?.allowed ?? true);
  const terminal = useTerminalChannel(session.id, terminalMachine, terminalAllowed);

  const [view, setView] = useState<View>('chat');
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() => new Set<string>());
  const [failuresOnly, setFailuresOnly] = useState(false);
  const [message, setMessage] = useState('');
  const inputId = useId();

  const visibleItems = useMemo(() => {
    if (!failuresOnly) {
      return transcript.items;
    }
    return transcript.items.filter((item) => item.kind === 'tool' && item.status === 'error');
  }, [failuresOnly, transcript.items]);

  const channelOpen = terminal !== null && terminal.state === 'open';

  const send = (): void => {
    if (terminal === null || !channelOpen || message === '') {
      return;
    }
    terminal.channel.write(`${message}\r`);
    setMessage('');
  };

  const allowTerminal = async (): Promise<void> => {
    if (turningOn) {
      return;
    }
    setTurningOn(true);
    setTerminalError(null);
    try {
      await client.setMachineTerminalAllowed(terminalMachine, true);
      setTurnedOn(true);
      setConfirmingTurnOn(false);
    } catch (failure) {
      setTerminalError(machineActionError(hubFailure(failure), 'terminal'));
    } finally {
      setTurningOn(false);
    }
  };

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
    <>
      <header className={styles.header}>
        <div className={styles.headerTop}>
          <a className={styles.back} href={href({ name: 'home' })} aria-label="Back to Home">
            ‹
          </a>
          <div className={styles.sessionHeading}>
            <h1 className={styles.title}>{header.title}</h1>
            <span className={styles.subtitle}>{header.subtitle}</span>
          </div>
          <span className={styles.ringWrap}>
            <ContextRing percent={context.percent} size="header" label={header.title} />
          </span>
          <PhonePickers sessionId={session.id} />
        </div>

        <div role="group" aria-label="View" className={styles.segment}>
          <button
            type="button"
            className={`${styles.segmentButton} ${view === 'chat' ? styles.segmentOn : ''}`}
            aria-pressed={view === 'chat'}
            onClick={() => {
              setView('chat');
            }}
          >
            Chat
          </button>
          <button
            type="button"
            className={`${styles.segmentButton} ${view === 'terminal' ? styles.segmentOn : ''}`}
            aria-pressed={view === 'terminal'}
            onClick={() => {
              setView('terminal');
            }}
          >
            Terminal
          </button>
        </div>
      </header>

      {view === 'chat' ? (
        <div className={styles.chat}>
          {session.active ? null : (
            <div role="note" className={styles.endedNote}>
              Session ended
              {session.endedAt === undefined
                ? ''
                : ` · ${formatClock(session.endedAt).slice(0, 5)}`}{' '}
              · read-only transcript.
            </div>
          )}
          <div className={styles.chatFilterBar}>
            <button
              type="button"
              className={`${styles.chatFilterButton} ${failuresOnly ? styles.chatFilterOn : ''}`}
              aria-pressed={failuresOnly}
              onClick={() => {
                setFailuresOnly((current) => !current);
              }}
            >
              Failures
            </button>
          </div>
          {visibleItems.length === 0 && failuresOnly ? (
            <div className={styles.muted}>No failed calls.</div>
          ) : (
            visibleItems.map((item) => (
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
          {!failuresOnly && transcript.running !== null ? (
            <div className={styles.runningLine}>
              <StatusDot color="var(--warn)" size={8} live />
              <span>{transcript.running.text}</span>
            </div>
          ) : null}
        </div>
      ) : (
        <div className={styles.terminalPane}>
          <div className={styles.terminalArea}>
            {terminal === null ? (
              terminalAllowed ? null : (
                <div className={styles.terminalOffBlock}>
                  {confirmingTurnOn ? (
                    <>
                      <p className={styles.terminalOff}>
                        Allow typing into {terminalMachine}&apos;s sessions from the browser?
                      </p>
                      <div className={styles.terminalActions}>
                        <button
                          type="button"
                          className={styles.terminalCancel}
                          disabled={turningOn}
                          onClick={() => {
                            setTerminalError(null);
                            setConfirmingTurnOn(false);
                          }}
                        >
                          Cancel
                        </button>
                        <button
                          type="button"
                          className={styles.terminalAllow}
                          disabled={turningOn}
                          onClick={() => void allowTerminal()}
                        >
                          {turningOn ? 'Allowing…' : 'Allow'}
                        </button>
                      </div>
                    </>
                  ) : (
                    <p className={styles.terminalOff}>
                      Terminal access is off for {terminalMachine}.{' '}
                      <button
                        type="button"
                        className={styles.turnOn}
                        onClick={() => {
                          setTerminalError(null);
                          setConfirmingTurnOn(true);
                        }}
                      >
                        Turn on
                      </button>
                    </p>
                  )}
                  {terminalError === null ? null : (
                    <div role="alert" className={styles.terminalError}>
                      {terminalError}
                    </div>
                  )}
                </div>
              )
            ) : (
              <XtermView channel={terminal.channel} dimmed={!session.active} />
            )}
          </div>
          <p className={styles.terminalHint}>
            Read-mostly on a phone. Rotate or use a hardware keyboard to type here.
          </p>
        </div>
      )}

      <form
        className={styles.composer}
        onSubmit={(event) => {
          event.preventDefault();
          send();
        }}
      >
        <label htmlFor={inputId} className={styles.visuallyHidden}>
          Message {header.title}
        </label>
        <textarea
          id={inputId}
          className={styles.textarea}
          rows={1}
          placeholder={`Message ${header.title}…`}
          value={message}
          disabled={!channelOpen}
          onChange={(event) => {
            setMessage(event.target.value);
          }}
        />
        <button
          type="submit"
          className={styles.sendButton}
          aria-label="Send"
          disabled={!channelOpen || message === ''}
        >
          <svg
            width="18"
            height="18"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="2.2"
            strokeLinecap="round"
            strokeLinejoin="round"
            aria-hidden="true"
          >
            <path d="M12 19V5" />
            <path d="M5 12l7-7 7 7" />
          </svg>
        </button>
      </form>
    </>
  );
}

export interface PhoneSessionProps {
  readonly id: string;
}

export function PhoneSession({ id }: PhoneSessionProps): ReactElement {
  const sessions = useSessions();
  const session = sessions.find((candidate) => candidate.id === id);

  if (session === undefined) {
    return (
      <>
        <header className={styles.header}>
          <div className={styles.headerTop}>
            <a className={styles.back} href={href({ name: 'home' })} aria-label="Back to Home">
              ‹
            </a>
            <div className={styles.sessionHeading}>
              <h1 className={styles.title}>Session</h1>
            </div>
          </div>
        </header>
        <div className={styles.chat}>
          <p className={styles.muted}>Not available yet.</p>
        </div>
      </>
    );
  }

  return <SessionDetail session={session} />;
}
