import type { ReactElement } from 'react';
import type { ApprovalDecisionAction } from '../api/client';
import { href } from '../layout/route';
import { formatDecisionTime, formatRelativeTime, type ApprovalItem } from './derive';
import styles from './ApprovalCard.module.css';

export type ApprovalCardVariant = 'phone' | 'desktop';

export interface ApprovalCardProps {
  readonly approval: ApprovalItem;
  /** Current time, supplied by one shared clock on the screen. */
  readonly now: number;
  readonly variant?: ApprovalCardVariant;
  /** The action in flight for this card, if any. */
  readonly busy?: ApprovalDecisionAction | null;
  /** Shown as a short inline message, for example when the hub cannot decide. */
  readonly error?: string | null;
  readonly onDecide?: (decision: ApprovalDecisionAction) => void;
}

function metaLine(approval: ApprovalItem): string {
  const parts = [approval.agent, approval.machine];
  if (approval.model !== null) {
    parts.push(approval.model);
  }
  return parts.join(' · ');
}

function decidedByText(approval: ApprovalItem): string {
  if (approval.decidedBy === null || approval.decidedBy === '') {
    return approval.agent;
  }
  return `${approval.agent} · by ${approval.decidedBy}`;
}

function verdictText(decision: ApprovalItem['decision']): string {
  if (decision === 'approved') {
    return 'Approved';
  }
  if (decision === 'denied') {
    return 'Denied';
  }
  return 'Decided';
}

function verdictClass(decision: ApprovalItem['decision']): string {
  if (decision === 'approved') {
    return styles.badgeApproved ?? '';
  }
  if (decision === 'denied') {
    return styles.badgeDenied ?? '';
  }
  return styles.badgeDecided ?? '';
}

function previewLineClass(line: string): string {
  if (line.startsWith('+')) {
    return styles.previewAdded ?? '';
  }
  if (line.startsWith('-')) {
    return styles.previewRemoved ?? '';
  }
  return styles.previewContext ?? '';
}

function classNames(...values: (string | undefined | false)[]): string {
  return values
    .filter((value): value is string => typeof value === 'string' && value !== '')
    .join(' ');
}

function ApprovalHeader({
  approval,
  now,
}: {
  readonly approval: ApprovalItem;
  readonly now: number;
}): ReactElement {
  const ruleText =
    approval.rule === null || approval.rule === ''
      ? 'Held for approval'
      : `Held by rule: ${approval.rule}`;

  return (
    <div className={styles.header}>
      <span className={styles.dot} aria-hidden="true" />
      <span className={styles.headerText}>{ruleText}</span>
      <time className={styles.headerTime} dateTime={approval.requestedAt}>
        {formatRelativeTime(approval.requestedAt, now)}
      </time>
    </div>
  );
}

function ApprovalDetails({ approval }: { readonly approval: ApprovalItem }): ReactElement | null {
  if (approval.details.length === 0) {
    return null;
  }

  return (
    <dl className={styles.details}>
      {approval.details.map((detail) => (
        <div key={`${detail.label}\u0000${detail.value}`} className={styles.detailRow}>
          <dt className={styles.detailLabel}>{detail.label}</dt>
          <dd className={styles.detailValue}>{detail.value}</dd>
        </div>
      ))}
    </dl>
  );
}

function ApprovalPreview({ preview }: { readonly preview: string }): ReactElement {
  const lines = preview.split('\n');

  return (
    <pre className={styles.preview}>
      {lines.map((line, index) => (
        <span key={index} className={previewLineClass(line)}>
          {line}
          {index < lines.length - 1 ? '\n' : ''}
        </span>
      ))}
    </pre>
  );
}

export function ApprovalCard({
  approval,
  now,
  variant = 'phone',
  busy = null,
  error = null,
  onDecide,
}: ApprovalCardProps): ReactElement {
  const pending = approval.decidedAt === null;
  const cardClass = classNames(styles.card, variant === 'desktop' ? styles.desktop : styles.phone);

  return (
    <section
      aria-label={pending ? 'Pending approval' : 'Approval'}
      className={cardClass}
      aria-busy={busy !== null}
    >
      <ApprovalHeader approval={approval} now={now} />

      <div className={styles.body}>
        <div>
          <div className={styles.meta}>{metaLine(approval)}</div>
          <div className={styles.title}>{approval.title}</div>
        </div>

        <ApprovalDetails approval={approval} />

        {approval.preview === null ? null : <ApprovalPreview preview={approval.preview} />}

        {approval.reason === null ? null : (
          <p className={styles.reason}>
            <span className={styles.reasonLabel}>Agent&apos;s reason:</span> &quot;
            {approval.reason}&quot;
          </p>
        )}

        {variant === 'phone' && approval.session !== null ? (
          <a className={styles.sessionLink} href={href({ name: 'session', id: approval.session })}>
            View the full session
          </a>
        ) : null}
      </div>

      {error === null ? null : (
        <p className={styles.error} role="alert">
          {error}
        </p>
      )}

      {pending ? (
        <div className={styles.buttons}>
          <button
            type="button"
            className={classNames(styles.button, styles.denyButton)}
            disabled={busy !== null}
            onClick={() => {
              onDecide?.('deny');
            }}
          >
            {busy === 'deny' ? 'Denying…' : 'Deny'}
          </button>
          <button
            type="button"
            className={classNames(styles.button, styles.approveButton)}
            disabled={busy !== null}
            onClick={() => {
              onDecide?.('approve');
            }}
          >
            {busy === 'approve' ? 'Approving…' : 'Approve'}
          </button>
        </div>
      ) : (
        <div className={styles.verdict}>
          <span className={verdictClass(approval.decision)}>{verdictText(approval.decision)}</span>
          <span className={styles.verdictWho}>{decidedByText(approval)}</span>
          <time className={styles.verdictTime} dateTime={approval.decidedAt}>
            {formatDecisionTime(approval.decidedAt, now)}
          </time>
        </div>
      )}
    </section>
  );
}

export interface ApprovalDecisionPanelProps {
  readonly approval: ApprovalItem;
}

function decisionBody(approval: ApprovalItem): string {
  if (approval.decision === 'approved') {
    return `${approval.agent} continues. The decision is recorded in the feed.`;
  }
  if (approval.decision === 'denied') {
    return `${approval.agent} is told it was refused and why. The decision is recorded in the feed.`;
  }
  return `${approval.agent} was told the decision. It is recorded in the feed.`;
}

/**
 * The phone screen's confirmation panel. The design board's "Undo (demo)"
 * button is design-only and is deliberately not built.
 */
export function ApprovalDecisionPanel({ approval }: ApprovalDecisionPanelProps): ReactElement {
  const title = verdictText(approval.decision);
  const titleClass =
    approval.decision === 'approved'
      ? styles.decisionApproved
      : approval.decision === 'denied'
        ? styles.decisionDenied
        : styles.decisionDecided;

  return (
    <section aria-label="Decision" className={styles.decisionPanel}>
      <span className={titleClass}>{title}</span>
      <span className={styles.decisionBody}>{decisionBody(approval)}</span>
    </section>
  );
}
