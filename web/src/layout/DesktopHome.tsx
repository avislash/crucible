import { useEffect, useState, type ReactElement } from 'react';
import { formatRelativeTime } from '../approvals/derive';
import { Chip } from '../components/Chip';
import { LoadingHistory } from '../components/LoadingHistory';
import { Panel } from '../components/Panel';
import { FeedPanel } from '../feed/FeedPanel';
import { HardwarePanel } from '../hardware/HardwarePanel';
import { Inspector } from '../inspector/Inspector';
import { FirstRunMap } from '../map/FirstRunMap';
import { LiveMap } from '../map/LiveMap';
import { pinAgent, unpinAgent, usePinnedAgents } from '../map/pins';
import { useClearedFailures } from '../state/clearedFailures';
import { useMapModel } from '../state/derived';
import { useEvents, useSessionLabels } from '../state/hub';
import { nodeKey, nodeTitle } from '../state/nodes';
import { useSelection } from '../state/selection';
import { useCatchingUp } from '../state/useCatchingUp';
import { useNow } from '../state/useNow';
import { TerminalPanel } from '../terminal/TerminalPanel';
import styles from './DesktopShell.module.css';

const LEGEND = [
  { label: 'Cloud model', color: 'var(--kind-cloud)' },
  { label: 'Spark model', color: 'var(--kind-spark)' },
  { label: 'MCP on hub', color: 'var(--kind-mcp)' },
  { label: 'Local tool', color: 'var(--kind-tool)' },
] as const;

function DesktopHomeLoading(): ReactElement {
  const inspectorClasses = [styles.inspectorSlot, styles.compact]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');
  const terminalsClasses = [styles.terminalsSlot, styles.compact]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return (
    <>
      <h1 className="sr-only">Live</h1>
      <div className={styles.main}>
        <div className={styles.hardwareSlot}>
          <Panel
            label="Hardware"
            height={540}
            header={<span className={styles.panelTitle}>Hardware</span>}
          >
            <HardwarePanel />
          </Panel>
        </div>

        <div className={styles.mapSlot}>
          <Panel
            label="Live map"
            variant="map"
            height={540}
            header={<span className={styles.panelTitle}>Live map</span>}
          >
            <div className={styles.mapBody}>
              <LoadingHistory />
            </div>
          </Panel>
        </div>

        <div className={inspectorClasses}>
          <Panel
            label="Inspector and command feed"
            height={540}
            header={<span className={styles.panelTitle}>Command feed</span>}
          >
            <div className={styles.mapBody}>
              <LoadingHistory />
            </div>
          </Panel>
        </div>
      </div>

      <div className={terminalsClasses}>
        <TerminalPanel />
      </div>
    </>
  );
}

function DesktopHomeContent(): ReactElement {
  const { selected, approval, clear, pane, setPane, inspectedCall, canGoBack, back } =
    useSelection();
  const events = useEvents();
  const sessionLabels = useSessionLabels();
  const cleared = useClearedFailures();
  const pins = usePinnedAgents();
  const now = useNow(500);
  const model = useMapModel(now, cleared, pins);
  const [moreOpen, setMoreOpen] = useState(false);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent): void => {
      if (event.key !== 'Escape' || event.defaultPrevented || !canGoBack) {
        return;
      }
      const target = event.target instanceof Element ? event.target : null;
      if (target !== null) {
        if (target.closest('input, textarea, select, [contenteditable="true"]')) {
          return;
        }
        if (target.closest('[aria-label="Agent terminals"]')) {
          return;
        }
        const inRegion = target.closest(
          '[aria-label="Live map"], [aria-label="Inspector and command feed"]',
        );
        if (inRegion === null) {
          return;
        }
      }
      event.preventDefault();
      back();
    };
    document.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('keydown', onKeyDown);
    };
  }, [canGoBack, back]);

  const selectedKey =
    approval !== null ? `approval:${approval}` : selected === null ? null : nodeKey(selected);

  const focusTitle =
    approval !== null
      ? 'Approval'
      : selected === null
        ? inspectedCall !== null
          ? 'Failed call'
          : ''
        : nodeTitle(selected, sessionLabels);

  const inspectorClasses = [styles.inspectorSlot, styles.compact]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');
  const terminalsClasses = [styles.terminalsSlot, styles.compact]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  const hasAgents = model.agents.length > 0 || model.hiddenSessions.length > 0;
  const showMore = model.hiddenAgents > 0 || model.pinnedSessions.length > 0;

  return (
    <>
      <h1 className="sr-only">Live</h1>
      <div className={styles.main}>
        <div className={styles.hardwareSlot}>
          <Panel
            label="Hardware"
            height={540}
            header={
              <>
                <span className={styles.panelTitle}>Hardware</span>
                <span className={styles.panelNote}>exporters on each host · 1 s</span>
              </>
            }
          >
            <HardwarePanel />
          </Panel>
        </div>

        <div className={styles.mapSlot}>
          <Panel
            label="Live map"
            variant="map"
            height={540}
            header={
              <>
                <span className={styles.panelTitle}>Live map</span>
                <div className={styles.legend}>
                  {LEGEND.map((item) => (
                    <span key={item.label} className={styles.legendItem}>
                      <span className={styles.legendRing} style={{ borderColor: item.color }} />
                      {item.label}
                    </span>
                  ))}
                  <span className={styles.legendNote}>
                    Ring = context used · thicker spoke = used more
                  </span>
                </div>
                {showMore ? (
                  <span className={styles.moreWrap}>
                    <button
                      type="button"
                      className={styles.moreChip}
                      aria-haspopup="dialog"
                      aria-expanded={moreOpen}
                      onClick={() => {
                        setMoreOpen((open) => !open);
                      }}
                    >
                      {model.hiddenAgents > 0 ? `+${model.hiddenAgents} more` : 'Pinned'}
                    </button>
                    {moreOpen ? (
                      <div
                        role="dialog"
                        aria-label="Hidden agents"
                        className={styles.morePopover}
                        onKeyDown={(event) => {
                          if (event.key === 'Escape') {
                            setMoreOpen(false);
                          }
                        }}
                      >
                        {model.hiddenSessions.length > 0 ? (
                          <>
                            <div className={styles.moreHeading}>Hidden sessions</div>
                            <ul className={styles.moreList}>
                              {model.hiddenSessions.map((session) => (
                                <li key={session.id} className={styles.moreItem}>
                                  <span className={styles.moreInfo}>
                                    <span className={styles.moreLabel}>{session.label}</span>
                                    <span className={styles.moreMeta}>
                                      {session.machine} ·{' '}
                                      {formatRelativeTime(
                                        new Date(session.lastActivity).toISOString(),
                                        now,
                                      )}
                                    </span>
                                  </span>
                                  <button
                                    type="button"
                                    className={styles.pinButton}
                                    aria-label={`Pin ${session.label}`}
                                    onClick={() => {
                                      pinAgent(session.id);
                                    }}
                                  >
                                    Pin
                                  </button>
                                </li>
                              ))}
                            </ul>
                          </>
                        ) : null}
                        {model.pinnedSessions.length > 0 ? (
                          <>
                            <div className={styles.moreHeading}>Pinned</div>
                            <ul className={styles.moreList}>
                              {model.pinnedSessions.map((session) => (
                                <li key={session.id} className={styles.moreItem}>
                                  <span className={styles.moreInfo}>
                                    <span className={styles.moreLabel}>{session.label}</span>
                                    <span className={styles.moreMeta}>{session.machine}</span>
                                  </span>
                                  <button
                                    type="button"
                                    className={styles.pinButton}
                                    aria-label={`Unpin ${session.label}`}
                                    onClick={() => {
                                      unpinAgent(session.id);
                                    }}
                                  >
                                    Unpin
                                  </button>
                                </li>
                              ))}
                            </ul>
                          </>
                        ) : null}
                      </div>
                    ) : null}
                  </span>
                ) : null}
                {selectedKey === null && approval === null && inspectedCall === null ? null : (
                  <button type="button" className={styles.clearFocus} onClick={clear}>
                    Clear focus: {focusTitle}{' '}
                    <span aria-hidden="true" className={styles.clearIcon}>
                      ✕
                    </span>
                  </button>
                )}
              </>
            }
          >
            {!hasAgents ? (
              events.length === 0 ? (
                <FirstRunMap />
              ) : (
                <div className={styles.mapBody}>
                  No agents yet. Run claude in a terminal to see it here.
                </div>
              )
            ) : (
              <LiveMap />
            )}
          </Panel>
        </div>

        <div className={inspectorClasses}>
          <Panel
            label="Inspector and command feed"
            height={540}
            header={
              <>
                <Chip
                  variant="filter"
                  pressed={pane === 'inspector'}
                  onClick={() => {
                    setPane('inspector');
                  }}
                >
                  Inspector
                </Chip>
                <Chip
                  variant="filter"
                  pressed={pane === 'feed'}
                  onClick={() => {
                    setPane('feed');
                  }}
                >
                  Command feed
                </Chip>
                <span className={styles.focusTitle}>{focusTitle}</span>
              </>
            }
          >
            {pane === 'inspector' ? <Inspector /> : <FeedPanel />}
          </Panel>
        </div>
      </div>

      <div className={terminalsClasses}>
        <TerminalPanel />
      </div>
    </>
  );
}

export function DesktopHome(): ReactElement {
  const catchingUp = useCatchingUp();
  if (catchingUp) {
    return <DesktopHomeLoading />;
  }
  return <DesktopHomeContent />;
}
