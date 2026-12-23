import { useMemo, type ReactElement } from 'react';
import type { HubStatus } from '../api/client';
import { ContextRing } from '../components/ContextRing';
import { SectionHeading } from '../components/SectionHeading';
import { StatusDot } from '../components/StatusDot';
import { href } from '../layout/route';
import { useAggregateSnapshot } from '../state/derived';
import { useEvents, useHubClient, useHubStatus, useMachines } from '../state/hub';
import { useNow } from '../state/useNow';
import {
  deriveAgentsFromAggregates,
  deriveMachineSummary,
  deriveModelCards,
  derivePendingApprovals,
  lastEventTime,
  offlineAgentsFromAgents,
  type AgentCard,
  type OfflineAgent,
} from './derive';
import styles from './PhoneHome.module.css';

function statusColor(status: HubStatus): string {
  if (status === 'live') {
    return 'var(--ok)';
  }
  if (status === 'connecting') {
    return 'var(--warn)';
  }
  return 'var(--danger)';
}

function AgentCardView({ agent }: { readonly agent: AgentCard }): ReactElement {
  const classes = [styles.agentCard, agent.child ? styles.agentChild : undefined]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return (
    <a className={classes} href={href({ name: 'session', id: agent.session })}>
      <ContextRing percent={agent.percent} size="card" label={agent.name} />
      <span className={styles.agentBody}>
        <span className={styles.agentNameRow}>
          <span className={styles.agentName}>{agent.name}</span>
          <span className={styles.agentHarness}>{agent.harnessName}</span>
          <StatusDot color={agent.dot} size={7} live />
        </span>
        <span className={styles.agentDoing}>{agent.doing}</span>
        <span className={styles.agentMeta}>{agent.meta}</span>
      </span>
      <span className={styles.chevron} aria-hidden="true">
        ›
      </span>
    </a>
  );
}

function ApprovalBanner({
  count,
  summary,
}: {
  readonly count: number;
  readonly summary: string;
}): ReactElement {
  return (
    <a className={styles.approvalBanner} href={href({ name: 'approvals' })}>
      <span className={styles.approvalCount}>{count}</span>
      <span className={styles.approvalBody}>
        <span className={styles.approvalTitle}>Approval needed</span>
        <span className={styles.approvalSummary}>{summary}</span>
      </span>
      <span className={styles.chevron} aria-hidden="true">
        ›
      </span>
    </a>
  );
}

function ModelTile({
  label,
  dotColor,
  tps,
}: {
  readonly label: string;
  readonly dotColor: string;
  readonly tps: number | null;
}): ReactElement {
  return (
    <div className={styles.modelTile}>
      <div className={styles.modelLabel}>
        <span className={styles.modelDot} style={{ borderColor: dotColor }} />
        {label}
      </div>
      <div className={styles.modelValue}>
        {tps ?? '—'}
        <span className={styles.modelUnit}> tok/s</span>
      </div>
    </div>
  );
}

function OfflineContent({
  time,
  agents,
  onRetry,
}: {
  readonly time: string;
  readonly agents: readonly OfflineAgent[];
  readonly onRetry: () => void;
}): ReactElement {
  return (
    <div className={styles.content}>
      <div role="status" className={styles.offlineBanner}>
        <div className={styles.offlineTitle}>
          <svg
            className={styles.spinner}
            width="14"
            height="14"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="2.4"
            strokeLinecap="round"
            aria-hidden="true"
          >
            <path d="M21 12a9 9 0 1 1-6.2-8.6" />
          </svg>
          Can&apos;t reach the hub
        </div>
        <div className={styles.offlineText}>
          Check that NetBird is connected on this phone. Retrying automatically.
        </div>
        <button type="button" className={styles.retryButton} onClick={onRetry}>
          Retry now
        </button>
      </div>

      <div className={styles.lastKnown}>Last known state · {time} · read-only</div>

      {agents.length === 0 ? (
        <p className={styles.muted}>No agents were running.</p>
      ) : (
        <div className={styles.offlineAgents}>
          {agents.map((agent) => (
            <div key={agent.session} className={styles.offlineAgent}>
              <span className={styles.offlineRing} />
              <span className={styles.offlineAgentBody}>
                <span className={styles.offlineAgentName}>{agent.name}</span>
                <span className={styles.offlineAgentDoing}>{agent.doing}</span>
              </span>
            </div>
          ))}
        </div>
      )}

      <p className={styles.offlineNote}>
        Your agents keep running on their machines. Approvals can&apos;t be answered from here until
        the hub is back; they wait, and nothing is approved by default.
      </p>
    </div>
  );
}

function FirstRunContent({ machines }: { readonly machines: readonly string[] }): ReactElement {
  return (
    <div className={styles.content}>
      <div className={styles.firstRunHero}>
        <span className={styles.firstRunCircle} />
        <div className={styles.firstRunTitle}>No agents running</div>
        <div className={styles.firstRunText}>
          Start <code className={styles.code}>claude</code> or{' '}
          <code className={styles.code}>hermes</code> in a terminal on a paired machine, or resume a
          past session.
        </div>
      </div>

      <a className={styles.resumeLink} href={href({ name: 'sessions' })}>
        Resume a past session
      </a>

      <div className={styles.setupCard}>
        <span className={styles.setupTitle}>Setup</span>
        <span>
          <span className={styles.check}>✓</span> Hub running
        </span>
        {machines.map((machine) => (
          <span key={machine}>
            <span className={styles.check}>✓</span> {machine} seen
          </span>
        ))}
      </div>
    </div>
  );
}

export function PhoneHome(): ReactElement {
  const status = useHubStatus();
  const client = useHubClient();
  const events = useEvents();
  const machines = useMachines();
  const now = useNow(1000);
  const aggregates = useAggregateSnapshot(now);

  const pending = useMemo(() => derivePendingApprovals(events), [events]);
  const agents = useMemo(
    () => deriveAgentsFromAggregates(aggregates, events, now),
    [aggregates, events, now],
  );
  const modelCards = useMemo(() => deriveModelCards(aggregates, now), [aggregates, now]);
  const machineSummary = useMemo(() => deriveMachineSummary(events, now), [events, now]);
  const offlineAgents = useMemo(() => offlineAgentsFromAgents(agents), [agents]);
  const lastKnown = useMemo(() => lastEventTime(events), [events]);

  const header = (
    <header className={styles.header}>
      <h1 className={styles.title}>crucible</h1>
      <div className={styles.pill}>
        <StatusDot color={statusColor(status)} size={7} />
        <span>hub · {machines.length} machines</span>
      </div>
    </header>
  );

  if (status === 'offline') {
    return (
      <>
        {header}
        <OfflineContent
          time={lastKnown ?? '—'}
          agents={offlineAgents}
          onRetry={() => {
            client.reconnect();
          }}
        />
      </>
    );
  }

  if (status === 'live' && agents.length === 0) {
    return (
      <>
        {header}
        <FirstRunContent machines={machines} />
      </>
    );
  }

  const totalTps = agents.reduce((sum, agent) => sum + agent.tps, 0);

  return (
    <>
      {header}
      <div className={styles.content}>
        {pending.count > 0 ? (
          <ApprovalBanner
            count={pending.count}
            summary={pending.first === null ? '' : pending.first.summary}
          />
        ) : null}

        <div className={styles.sectionRow}>
          <SectionHeading>Agents</SectionHeading>
          <span className={styles.tok}>{totalTps} tok/s</span>
        </div>

        {agents.length === 0 ? (
          <p className={styles.muted}>No agents yet.</p>
        ) : (
          agents.map((agent) => <AgentCardView key={agent.session} agent={agent} />)
        )}

        <SectionHeading>Models</SectionHeading>
        {modelCards.length === 0 ? (
          <p className={styles.muted}>No model calls yet.</p>
        ) : (
          <div className={styles.modelsGrid}>
            {modelCards.map((card) => (
              <ModelTile
                key={card.provider}
                label={card.label}
                dotColor={card.dotColor}
                tps={card.tps}
              />
            ))}
          </div>
        )}

        <a className={styles.machinesRow} href={href({ name: 'machines' })}>
          <span className={styles.machineDots}>
            {machineSummary.dots.map((dot) => (
              <span
                key={dot.host}
                className={styles.machineDot}
                style={{ background: dot.color }}
              />
            ))}
          </span>
          <span>Machines</span>
          {machineSummary.warning === null ? null : (
            <span className={styles.machinesWarning}>{machineSummary.warning}</span>
          )}
          <span className={styles.chevron} aria-hidden="true">
            ›
          </span>
        </a>
      </div>
    </>
  );
}
