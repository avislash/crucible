import { useEffect, useId, useMemo, useState, type ReactElement } from 'react';
import type { TerminalChannel, TerminalExit, TerminalState } from '../api/client';
import { Chip } from '../components/Chip';
import { Panel } from '../components/Panel';
import { StatusDot } from '../components/StatusDot';
import { formatClock } from '../feed/format';
import { href } from '../layout/route';
import { useHubClient, useSessionLabels, useSessions } from '../state/hub';
import { sessionLabel } from '../state/sessionLabel';
import { openTabs, selectTabId, tabsEqual, type SessionInfo, type TerminalTab } from './tabs';
import { useTerminals } from './useTerminals';
import { XtermView } from './XtermView';
import styles from './TerminalPanel.module.css';

// The design board's terminal panel height; the panel grows past it when the
// window is taller and never shrinks below it.
const TERMINAL_MIN_HEIGHT = 400;

interface ChannelState {
  readonly session: string;
  readonly channel: TerminalChannel;
  readonly state: TerminalState;
  readonly exit: TerminalExit | null;
}

function clockMinutes(ts: string): string {
  return formatClock(ts).slice(0, 5);
}

function exitLabel(exit: TerminalExit): string {
  const time = clockMinutes(exit.at);
  return exit.code === null ? ` (${time})` : ` (exit ${exit.code}, ${time})`;
}

export function TerminalPanel(): ReactElement {
  const client = useHubClient();
  const sessions = useSessions();
  const labels = useSessionLabels();
  const terminals = useTerminals();

  const [closed, setClosed] = useState<ReadonlySet<string>>(() => new Set<string>());
  const [tabs, setTabs] = useState<readonly TerminalTab[]>([]);
  const [selected, setSelected] = useState<string | null>(null);
  const [channelState, setChannelState] = useState<ChannelState | null>(null);
  const [message, setMessage] = useState('');
  const inputId = useId();

  const sessionInfos = useMemo<readonly SessionInfo[]>(() => {
    if (terminals.length > 0) {
      return terminals.map((info) => ({
        id: info.session,
        label: sessionLabel(info.session, info.cwd, info.harness),
        machine: info.machine,
        active: true,
        allowed: info.allowed,
      }));
    }
    // Until the first terminal poll returns, the event stream is the only
    // source of session names and machines.
    return sessions.map((session) => ({
      id: session.id,
      label: labels.get(session.id) ?? sessionLabel(session.id, session.cwd, session.harness),
      machine: session.machine,
      active: session.active,
      allowed: true,
    }));
  }, [terminals, sessions, labels]);

  const computedTabs = openTabs(tabs, sessionInfos, closed);
  if (!tabsEqual(tabs, computedTabs)) {
    setTabs(computedTabs);
  }

  const activeIds = sessionInfos.filter((session) => session.active).map((session) => session.id);
  if (activeIds.some((id) => closed.has(id))) {
    // A session that started again is no longer covered by an earlier close.
    setClosed((previous) => {
      const next = new Set(previous);
      for (const id of activeIds) {
        next.delete(id);
      }
      return next;
    });
  }

  const selectedId = selectTabId(computedTabs, selected);
  const selectedTab = computedTabs.find((tab) => tab.id === selectedId) ?? null;
  const selectedStartedAt =
    terminals.find((info) => info.session === selectedId)?.startedAt ??
    sessions.find((session) => session.id === selectedId)?.startedAt;
  const selectedMachine = selectedTab?.machine;
  const selectedAllowed = selectedTab?.allowed ?? true;

  // Re-attach when the selected session starts again under the same id, and
  // close the channel when terminal access is turned off for its machine.
  useEffect(() => {
    if (selectedId === null || selectedMachine === undefined || !selectedAllowed) {
      // The channel is an external resource tied to the selected tab.
      // eslint-disable-next-line react-hooks/set-state-in-effect -- the channel is an external resource created per selected tab
      setChannelState(null);
      return undefined;
    }
    const channel = client.terminal(selectedId, selectedMachine);
    setChannelState({ session: selectedId, channel, state: channel.state(), exit: null });
    const unsubscribeState = channel.onState((state) => {
      setChannelState((previous) => {
        if (previous?.channel !== channel) {
          return previous;
        }
        return { ...previous, state };
      });
    });
    const unsubscribeExit = channel.onExit((exit) => {
      setChannelState((previous) => {
        if (previous?.channel !== channel) {
          return previous;
        }
        return { ...previous, exit };
      });
    });
    return () => {
      unsubscribeState();
      unsubscribeExit();
      channel.close();
    };
  }, [client, selectedId, selectedStartedAt, selectedMachine, selectedAllowed]);

  const current =
    channelState !== null && channelState.session === selectedId ? channelState : null;
  const channel = current?.channel ?? null;
  const channelOpen = current?.state === 'open';
  const exit = current?.exit ?? undefined;
  const ended =
    selectedTab !== null &&
    (selectedTab.ended || exit !== undefined || current?.state === 'exited');
  const blockedTab = selectedTab !== null && !selectedTab.allowed ? selectedTab : null;

  const closeTab = (): void => {
    if (selectedId === null) {
      return;
    }
    setClosed((previous) => {
      const next = new Set(previous);
      next.add(selectedId);
      return next;
    });
  };

  const send = (): void => {
    if (channel === null || !channelOpen || message === '') {
      return;
    }
    channel.write(`${message}\r`);
    setMessage('');
  };

  const header = (
    <>
      {computedTabs.map((tab) => {
        const tabClosed = tab.ended || !tab.allowed;
        return (
          <Chip
            key={tab.id}
            variant="tab"
            pressed={tab.id === selectedId}
            onClick={() => {
              setSelected(tab.id);
            }}
          >
            <StatusDot color={tabClosed ? 'var(--text-faint)' : 'var(--ok)'} size={7} />
            <span>{tab.label}</span>
            <span className={styles.tabMachine}>{tab.machine}</span>
          </Chip>
        );
      })}
      <Chip variant="dashed" disabled title="Not available yet" className={styles.newButton}>
        + New ▾
      </Chip>
    </>
  );

  const body =
    computedTabs.length === 0 ? (
      <div className={styles.body}>
        <div className={styles.empty}>No sessions yet.</div>
      </div>
    ) : blockedTab !== null ? (
      <div className={styles.body}>
        <div className={styles.permission}>
          <span>
            Terminal access is off for {blockedTab.machine}. Turn it on in{' '}
            <a className={styles.permissionLink} href={href({ name: 'machines' })}>
              Machines
            </a>
            .
          </span>
        </div>
      </div>
    ) : (
      <div className={styles.body}>
        <div className={styles.terminalArea}>
          {channel === null ? null : <XtermView channel={channel} dimmed={ended} />}
        </div>
        {ended ? (
          <div className={styles.endedFooter}>
            <span className={styles.endedText}>
              Session ended
              {exit === undefined ? null : (
                <span className={styles.endedMeta}>{exitLabel(exit)}</span>
              )}
            </span>
            <div className={styles.actions}>
              <button type="button" className={styles.resume} disabled title="Not available yet">
                Resume
              </button>
              <button type="button" className={styles.closeTab} onClick={closeTab}>
                Close tab
              </button>
            </div>
          </div>
        ) : current !== null && current.state === 'closed' ? (
          <div className={styles.endedFooter}>
            <span className={styles.endedText}>
              Terminal closed
              {current.channel.error() === null ? null : (
                <span className={styles.endedMeta}> · {current.channel.error()}</span>
              )}
            </span>
            <div className={styles.actions}>
              <button type="button" className={styles.closeTab} onClick={closeTab}>
                Close tab
              </button>
            </div>
          </div>
        ) : (
          <div className={styles.footer}>
            <label className={styles.prompt} htmlFor={inputId}>
              &gt;
            </label>
            <input
              id={inputId}
              className={styles.input}
              type="text"
              placeholder="Message the agent…"
              value={message}
              disabled={!channelOpen}
              onChange={(event) => {
                setMessage(event.target.value);
              }}
              onKeyDown={(event) => {
                if (event.key === 'Enter') {
                  event.preventDefault();
                  send();
                }
              }}
            />
          </div>
        )}
      </div>
    );

  return (
    <Panel label="Agent terminals" fill minHeight={TERMINAL_MIN_HEIGHT} header={header}>
      {body}
    </Panel>
  );
}
