import { useMemo, type ReactElement } from 'react';
import type { HubStatus } from '../api/client';
import { StatChip } from '../components/StatChip';
import { StatusDot } from '../components/StatusDot';
import { formatCompactTokens } from '../feed/format';
import { useCurrentUser } from '../state/auth';
import { useAggregateSnapshot } from '../state/derived';
import { useHubClient, useHubStatus } from '../state/hub';
import { deriveHeaderStats, localDayKey, type TokenBreakdown } from '../state/sessionAggregates';
import { useNow } from '../state/useNow';
import { ClientChip } from './ClientChip';
import { useRoute, type Route } from './route';
import styles from './TopBar.module.css';

function statusColor(status: HubStatus): string {
  if (status === 'live') {
    return 'var(--ok)';
  }
  if (status === 'connecting') {
    return 'var(--warn)';
  }
  return 'var(--danger)';
}

function isSessionsRoute(route: Route): boolean {
  return route.name === 'sessions' || route.name === 'session';
}

function navLinkClass(current: boolean): string {
  return current ? `${styles.navLink ?? ''} ${styles.navCurrent ?? ''}` : (styles.navLink ?? '');
}

function tokensTodayTitle(breakdown: TokenBreakdown, unrecordedToday: number): string {
  const base =
    'Tokens today since page load · ' +
    `input ${breakdown.input} · output ${breakdown.output} · ` +
    `cache write ${breakdown.cacheWrite} · cache read ${breakdown.cacheRead}`;
  return unrecordedToday > 0 ? `${base} · (+${unrecordedToday} not recorded)` : base;
}

export function TopBar(): ReactElement {
  const client = useHubClient();
  const status = useHubStatus();
  const now = useNow(1000);
  const aggregates = useAggregateSnapshot(now);
  const headerStats = useMemo(() => deriveHeaderStats(aggregates, now), [aggregates, now]);
  const unrecordedToday = aggregates.days.get(localDayKey(now))?.unrecorded ?? 0;
  const route = useRoute();
  const username = useCurrentUser();
  const liveCurrent = route.name === 'home';
  const sessionsCurrent = isSessionsRoute(route);
  const machinesCurrent = route.name === 'machines';

  return (
    <header className={styles.bar}>
      <div className={styles.brand}>
        <svg
          width={22}
          height={22}
          viewBox="0 0 24 24"
          fill="none"
          stroke="var(--text)"
          strokeWidth={1.8}
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M4 15h11l3-3H7z" />
          <path d="M9 15v3h4v-3" />
          <path d="M6 21h10" />
          <path d="M14 4l2 4" />
          <path d="M18 3l-1 4" />
        </svg>
        <span className={styles.name}>crucible</span>
        <span className={styles.subtitle}>control center</span>
      </div>

      <nav aria-label="Main" className={styles.nav}>
        <a
          href="#/"
          className={navLinkClass(liveCurrent)}
          aria-current={liveCurrent ? 'page' : undefined}
        >
          Live
        </a>
        <a
          href="#/sessions"
          className={navLinkClass(sessionsCurrent)}
          aria-current={sessionsCurrent ? 'page' : undefined}
        >
          Sessions
        </a>
        <a
          href="#/machines"
          className={navLinkClass(machinesCurrent)}
          aria-current={machinesCurrent ? 'page' : undefined}
        >
          Machines
        </a>
      </nav>

      <div className={styles.chips}>
        <ClientChip />
        <div className={styles.statusChip}>
          <span className={styles.chipLabel}>Hub</span>
          <span className={styles.monoValue}>{client.name}</span>
          <StatusDot color={statusColor(status)} size={8} />
          <span className={styles.srOnly}>{status}</span>
        </div>
      </div>

      <div className={styles.stats}>
        <StatChip label="Agents" value={`${headerStats.activeAgents} active`} />
        <StatChip label="Live" value={`${headerStats.liveTps} tok/s`} />
        <StatChip
          label="Tokens today"
          value={
            <span className={styles.tokenValue}>
              {formatCompactTokens(headerStats.workTokensToday)}
              {headerStats.cachedTokensToday > 0 ? (
                <span className={styles.tokenCached}>
                  {` · ${formatCompactTokens(headerStats.cachedTokensToday)} cached`}
                </span>
              ) : null}
            </span>
          }
          title={tokensTodayTitle(headerStats.tokenBreakdownToday, unrecordedToday)}
          ariaLabel={tokensTodayTitle(headerStats.tokenBreakdownToday, unrecordedToday)}
        />
        <StatChip
          label="MCP calls"
          value={String(headerStats.mcpCallsToday)}
          title="MCP calls since page load"
        />
      </div>

      <div className={styles.account}>
        {username === null ? null : <span className={styles.userName}>{username}</span>}
        <button
          type="button"
          className={styles.signOut}
          onClick={() => {
            void client.logout();
          }}
        >
          Sign out
        </button>
      </div>
    </header>
  );
}
