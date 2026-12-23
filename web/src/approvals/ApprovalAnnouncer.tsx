import type { ReactElement } from 'react';
import { usePendingApprovals } from '../state/derived';

/**
 * Announces approval arrivals politely. The visible screens already show the
 * pending requests; this region only carries the change for screen readers.
 */
export function ApprovalAnnouncer(): ReactElement {
  const pending = usePendingApprovals();
  if (pending.count === 0) {
    return <></>;
  }

  return (
    <div role="status" aria-live="polite" className="sr-only">
      {pending.count} {pending.count === 1 ? 'approval' : 'approvals'} waiting
    </div>
  );
}
