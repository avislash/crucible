import { useId, useState, type ReactElement } from 'react';
import { hubFailure, type PairRequest } from '../api/client';
import { useHubClient } from '../state/hub';
import { formatCountdown, pairOutcome } from './derive';
import styles from './PairRequestCard.module.css';

export interface PairingOutcome {
  readonly decision: 'approved' | 'rejected';
  readonly code: string;
  readonly name: string;
}

export interface PairRequestCardProps {
  readonly request: PairRequest;
  readonly now: number;
  readonly phone?: boolean;
  readonly onDecided: (outcome: PairingOutcome) => void;
}

export function PairRequestCard({
  request,
  now,
  phone = false,
  onDecided,
}: PairRequestCardProps): ReactElement {
  const client = useHubClient();
  const [busy, setBusy] = useState<'approve' | 'reject' | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [renaming, setRenaming] = useState(false);
  const [renameValue, setRenameValue] = useState(request.name);
  const renameId = useId();

  const countdown = formatCountdown(request.expiresAt, now);
  const expiry = countdown === 'expired' ? 'expired' : `expires in ${countdown}`;

  const approve = async (override?: string): Promise<void> => {
    if (busy !== null) {
      return;
    }
    setBusy('approve');
    setError(null);
    try {
      await client.approvePair(request.code, override);
      onDecided({
        decision: 'approved',
        code: request.code,
        name: override === undefined || override === '' ? request.name : override,
      });
    } catch (failure) {
      const hubError = hubFailure(failure);
      if (hubError.kind === 'name_taken') {
        setRenaming(true);
        setError('That name is already taken. Choose another name.');
      } else if (hubError.kind === 'not_found') {
        setError('This request is no longer pending.');
      } else if (hubError.kind !== 'unauthorized') {
        setError("Couldn't approve the request. Try again.");
      }
    } finally {
      setBusy(null);
    }
  };

  const reject = async (): Promise<void> => {
    if (busy !== null) {
      return;
    }
    setBusy('reject');
    setError(null);
    try {
      await client.denyPair(request.code);
      onDecided({ decision: 'rejected', code: request.code, name: request.name });
    } catch (failure) {
      const hubError = hubFailure(failure);
      if (hubError.kind === 'not_found') {
        setError('This request is no longer pending.');
      } else if (hubError.kind !== 'unauthorized') {
        setError("Couldn't reject the request. Try again.");
      }
    } finally {
      setBusy(null);
    }
  };

  const classes = [styles.card, phone ? styles.phone : undefined]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return (
    <section aria-label={`Pairing request ${request.code}`} className={classes}>
      <div className={styles.header}>
        <span className={styles.headerDot} aria-hidden="true" />
        <span className={styles.headerTitle}>New machine wants to pair</span>
        <span className={styles.expiry}>{expiry}</span>
      </div>

      <div className={styles.body}>
        <div className={styles.codeBlock}>
          <span className={styles.label}>Code shown in its terminal</span>
          <span className={styles.code}>{request.code}</span>
          <span className={styles.note}>Only approve if it matches exactly.</span>
        </div>

        <dl className={styles.details}>
          <dt className={styles.detailLabel}>Name</dt>
          <dd className={styles.detailValue}>{request.name}</dd>
          <dt className={styles.detailLabel}>Machine</dt>
          <dd className={styles.detailValue}>{request.machine}</dd>
        </dl>

        <div className={styles.actions}>
          <button
            type="button"
            className={styles.reject}
            disabled={busy !== null}
            onClick={() => void reject()}
          >
            {busy === 'reject' ? 'Rejecting…' : 'Reject'}
          </button>
          <button
            type="button"
            className={styles.approve}
            disabled={busy !== null}
            onClick={() => void approve()}
          >
            {busy === 'approve' ? 'Approving…' : 'Approve'}
          </button>
        </div>
      </div>

      {error === null ? null : (
        <div role="alert" className={styles.error}>
          {error}
        </div>
      )}

      {renaming ? (
        <form
          className={styles.rename}
          onSubmit={(event) => {
            event.preventDefault();
            void approve(renameValue.trim());
          }}
        >
          <label htmlFor={renameId} className={styles.label}>
            Approve under another name
          </label>
          <div className={styles.renameRow}>
            <input
              id={renameId}
              className={styles.input}
              type="text"
              autoComplete="off"
              value={renameValue}
              onChange={(event) => {
                setRenameValue(event.target.value);
              }}
            />
            <button
              type="submit"
              className={styles.approve}
              disabled={busy !== null || renameValue.trim() === ''}
            >
              Approve with this name
            </button>
          </div>
        </form>
      ) : null}
    </section>
  );
}

export function PairingOutcomeLine({
  outcome,
}: {
  readonly outcome: PairingOutcome;
}): ReactElement {
  const text = pairOutcome(outcome.decision, outcome.name);
  const toneClass = text.tone === 'ok' ? styles.outcomeOk : styles.outcomeDanger;
  return (
    <div role="status" className={styles.outcome}>
      <span className={`${styles.outcomeTitle} ${toneClass}`}>{text.title}</span>
      <span className={styles.outcomeBody}>{text.body}</span>
    </div>
  );
}
