import { useState, type ReactElement } from 'react';
import type { ApprovalDecisionAction } from '../api/client';
import { ApprovalCard } from '../approvals/ApprovalCard';
import { useApprovalBoard } from '../state/derived';
import { useHubClient } from '../state/hub';
import { useNow } from '../state/useNow';
import styles from './Inspector.module.css';

export interface InspectorApprovalProps {
  readonly approvalKey: string;
}

export function InspectorApproval({ approvalKey }: InspectorApprovalProps): ReactElement {
  const client = useHubClient();
  const now = useNow(1000);
  const board = useApprovalBoard();

  const [busy, setBusy] = useState<ApprovalDecisionAction | null>(null);
  const [error, setError] = useState<string | null>(null);

  const approval =
    board.pending.find((item) => item.key === approvalKey) ??
    board.decided.find((item) => item.key === approvalKey);

  const decide = (decision: ApprovalDecisionAction): void => {
    if (approval === undefined || busy !== null) {
      return;
    }

    setBusy(decision);
    setError(null);
    void client.decide(approval.requestId, decision).then(
      () => {
        setBusy(null);
      },
      (reason: unknown) => {
        setBusy(null);
        setError(
          reason instanceof Error
            ? reason.message
            : "Can't send decisions yet: the hub doesn't support approvals",
        );
      },
    );
  };

  if (approval === undefined) {
    return (
      <div className={styles.approvalDetail}>
        <div className={styles.ioEmpty}>This approval is no longer available.</div>
      </div>
    );
  }

  return (
    <div className={styles.approvalDetail}>
      <ApprovalCard
        approval={approval}
        now={now}
        variant="desktop"
        busy={busy}
        error={error}
        onDecide={decide}
      />
    </div>
  );
}
