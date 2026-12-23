import { useState, type ReactElement } from 'react';
import type { ApprovalDecisionAction } from '../api/client';
import { ApprovalCard, ApprovalDecisionPanel } from '../approvals/ApprovalCard';
import { formatDecisionTime, type ApprovalItem } from '../approvals/derive';
import { SectionHeading } from '../components/SectionHeading';
import { useApprovalBoard } from '../state/derived';
import { useHubClient } from '../state/hub';
import { useNow } from '../state/useNow';
import styles from './PhoneApprovals.module.css';

function decidedByText(approval: ApprovalItem): string {
  if (approval.decidedBy === null || approval.decidedBy === '') {
    return approval.agent;
  }
  return `${approval.agent} · by ${approval.decidedBy}`;
}

function badgeText(decision: ApprovalItem['decision']): string {
  if (decision === 'approved') {
    return 'Approved';
  }
  if (decision === 'denied') {
    return 'Denied';
  }
  return 'Decided';
}

function badgeClass(decision: ApprovalItem['decision']): string {
  if (decision === 'approved') {
    return styles.badgeApproved ?? '';
  }
  if (decision === 'denied') {
    return styles.badgeDenied ?? '';
  }
  return styles.badgeDecided ?? '';
}

function HistoryRow({
  approval,
  now,
}: {
  readonly approval: ApprovalItem;
  readonly now: number;
}): ReactElement {
  return (
    <div className={styles.historyRow}>
      <span className={badgeClass(approval.decision)}>{badgeText(approval.decision)}</span>
      <span className={styles.historyBody}>
        <span className={styles.historyWhat}>{approval.title}</span>
        <span className={styles.historyWho}>{decidedByText(approval)}</span>
      </span>
      {approval.decidedAt === null ? null : (
        <time className={styles.historyTime} dateTime={approval.decidedAt}>
          {formatDecisionTime(approval.decidedAt, now)}
        </time>
      )}
    </div>
  );
}

type BusyByKey = Readonly<Record<string, ApprovalDecisionAction>>;

function withoutKey<T>(record: Readonly<Record<string, T>>, key: string): Record<string, T> {
  const next: Record<string, T> = {};
  for (const [entryKey, value] of Object.entries(record)) {
    if (entryKey !== key) {
      next[entryKey] = value;
    }
  }
  return next;
}

function requestedAtMs(approval: ApprovalItem): number {
  const value = Date.parse(approval.requestedAt);
  return Number.isFinite(value) ? value : 0;
}

export function PhoneApprovals(): ReactElement {
  const client = useHubClient();
  const now = useNow(1000);
  const board = useApprovalBoard();

  const [busyByKey, setBusyByKey] = useState<BusyByKey>({});
  const [errors, setErrors] = useState<Readonly<Record<string, string>>>({});
  const [decidedHere, setDecidedHere] = useState<ReadonlySet<string>>(() => new Set<string>());

  const decide = (approval: ApprovalItem, decision: ApprovalDecisionAction): void => {
    if (busyByKey[approval.key] !== undefined) {
      return;
    }

    setBusyByKey((previous) => ({ ...previous, [approval.key]: decision }));
    setErrors((previous) =>
      approval.key in previous ? withoutKey(previous, approval.key) : previous,
    );

    void client.decide(approval.requestId, decision).then(
      () => {
        setBusyByKey((previous) => withoutKey(previous, approval.key));
        setDecidedHere((previous) => {
          if (previous.has(approval.key)) {
            return previous;
          }
          const next = new Set(previous);
          next.add(approval.key);
          return next;
        });
      },
      (reason: unknown) => {
        setBusyByKey((previous) => withoutKey(previous, approval.key));
        const message =
          reason instanceof Error
            ? reason.message
            : "Can't send decisions yet: the hub doesn't support approvals";
        setErrors((previous) => ({ ...previous, [approval.key]: message }));
      },
    );
  };

  const locallyDecided = board.decided.filter((approval) => decidedHere.has(approval.key));
  const visible = [...board.pending, ...locallyDecided].sort(
    (left, right) => requestedAtMs(left) - requestedAtMs(right),
  );
  const pendingNote =
    board.pendingCount === 0 ? 'nothing waiting' : `${board.pendingCount} waiting`;

  return (
    <>
      <header className={styles.header}>
        <h1 className={styles.title}>Approvals</h1>
        <span className={styles.headerNote}>{pendingNote}</span>
      </header>

      <div className={styles.content}>
        {board.pendingCount === 0 ? (
          <div className={styles.emptyPanel}>
            <div className={styles.emptyTitle}>Approvals</div>
            <div>Nothing waiting for you.</div>
          </div>
        ) : null}

        {visible.map((approval) =>
          approval.decidedAt === null ? (
            <ApprovalCard
              key={approval.key}
              approval={approval}
              now={now}
              variant="phone"
              busy={busyByKey[approval.key] ?? null}
              error={errors[approval.key] ?? null}
              onDecide={(decision) => {
                decide(approval, decision);
              }}
            />
          ) : (
            <ApprovalDecisionPanel key={`decision:${approval.key}`} approval={approval} />
          ),
        )}

        <SectionHeading>Recently decided</SectionHeading>

        {board.decided.length === 0 ? (
          <p className={styles.muted}>Nothing decided yet.</p>
        ) : (
          board.decided.map((approval) => (
            <HistoryRow key={`history:${approval.key}`} approval={approval} now={now} />
          ))
        )}
      </div>
    </>
  );
}
