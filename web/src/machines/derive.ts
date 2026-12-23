import type { HubFailure, PairedMachine } from '../api/client';

/** A machine seen this recently is shown as green. */
export const FRESH_SEEN_MS = 60_000;

export interface SeenState {
  readonly text: string;
  readonly fresh: boolean;
}

function days(count: number): string {
  return `${count} day${count === 1 ? '' : 's'} ago`;
}

/** "now", "3 min ago", "2 h ago", "12 days ago", or "never". */
export function seenState(lastSeenAt: string | null, now: number): SeenState {
  if (lastSeenAt === null) {
    return { text: 'never', fresh: false };
  }

  const seen = Date.parse(lastSeenAt);
  if (!Number.isFinite(seen)) {
    return { text: 'never', fresh: false };
  }

  const elapsed = Math.max(0, now - seen);
  if (elapsed <= FRESH_SEEN_MS) {
    return { text: 'now', fresh: true };
  }
  if (elapsed < 3_600_000) {
    return { text: `${Math.max(1, Math.floor(elapsed / 60_000))} min ago`, fresh: false };
  }
  if (elapsed < 86_400_000) {
    return { text: `${Math.max(1, Math.floor(elapsed / 3_600_000))} h ago`, fresh: false };
  }
  return { text: days(Math.max(1, Math.floor(elapsed / 86_400_000))), fresh: false };
}

/** The pairing card's countdown, e.g. "4:48", or "expired". */
export function formatCountdown(expiresAt: string, now: number): string {
  const expires = Date.parse(expiresAt);
  if (!Number.isFinite(expires)) {
    return '—';
  }

  const remainingMs = expires - now;
  if (remainingMs <= 0) {
    return 'expired';
  }

  const totalSeconds = Math.floor(remainingMs / 1000);
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = totalSeconds % 60;
  return `${minutes}:${seconds.toString().padStart(2, '0')}`;
}

export type CapabilityTone = 'default' | 'danger';

export interface Capability {
  readonly label: string;
  readonly tone: CapabilityTone;
}

/** What a machine is allowed to do, from the fields the API returns. */
export function capabilitiesFor(machine: PairedMachine): readonly Capability[] {
  const capabilities: Capability[] = [
    {
      label: machine.internal ? 'internal service' : 'runs agents',
      tone: 'default',
    },
  ];
  if (machine.revoked) {
    capabilities.push({ label: 'revoked', tone: 'danger' });
  }
  return capabilities;
}

/** The calendar date a machine was paired, as YYYY-MM-DD, or "—". */
export function pairedDate(pairedAt: string): string {
  const date = new Date(pairedAt);
  if (!Number.isFinite(date.getTime())) {
    return '—';
  }
  return date.toISOString().slice(0, 10);
}

/**
 * Live machines first, revoked ones after them. The sort is stable, so within
 * each group the hub's order is preserved.
 */
export function sortMachines(machines: readonly PairedMachine[]): readonly PairedMachine[] {
  return [...machines].sort((left, right) => Number(left.revoked) - Number(right.revoked));
}

/** The rows to show, with revoked machines absent unless `showRevoked` is set. */
export function visibleMachines(
  machines: readonly PairedMachine[],
  showRevoked: boolean,
): readonly PairedMachine[] {
  const filtered = showRevoked ? machines : machines.filter((machine) => !machine.revoked);
  return sortMachines(filtered);
}

export type MachineAction = 'revoke' | 'terminal' | 'remove';

interface MachineActionText {
  readonly unauthorized: string;
  readonly notFound: string;
  readonly conflict: string;
  readonly forbidden: string;
  readonly network: string;
  readonly fallback: string;
}

function actionText(action: MachineAction): MachineActionText {
  if (action === 'revoke') {
    return {
      unauthorized: 'Your session expired. Sign in again.',
      notFound: 'This machine is no longer paired.',
      conflict: "Internal machines can't be revoked here.",
      forbidden: "Internal machines can't be revoked here.",
      network: "Couldn't revoke the machine. Check the connection and try again.",
      fallback: "Couldn't revoke the machine. Try again.",
    };
  }
  if (action === 'remove') {
    return {
      unauthorized: 'Your session expired. Sign in again.',
      notFound: 'This machine is no longer paired.',
      conflict: 'Only revoked machines can be removed. Revoke it first.',
      forbidden: "Internal machines can't be removed.",
      network: "Couldn't remove the machine. Check the connection and try again.",
      fallback: "Couldn't remove the machine. Try again.",
    };
  }
  return {
    unauthorized: 'Your session expired. Sign in again.',
    notFound: 'This machine is no longer paired.',
    conflict: "Internal machines can't change terminal access.",
    forbidden: "Internal machines can't change terminal access.",
    network: "Couldn't change terminal access. Check the connection and try again.",
    fallback: "Couldn't change terminal access. Try again.",
  };
}

/** The inline message for a failed revoke, remove or terminal-access change. */
export function machineActionError(failure: HubFailure, action: MachineAction): string {
  const text = actionText(action);
  switch (failure.kind) {
    case 'unauthorized':
      return text.unauthorized;
    case 'not_found':
      return text.notFound;
    case 'conflict':
      return text.conflict;
    case 'forbidden':
      return text.forbidden;
    case 'network':
      return text.network;
    default:
      return text.fallback;
  }
}

export interface PairOutcomeText {
  readonly title: string;
  readonly body: string;
  readonly tone: 'ok' | 'danger';
}

/** The outcome line shown after approving or rejecting a request. */
export function pairOutcome(decision: 'approved' | 'rejected', name: string): PairOutcomeText {
  if (decision === 'approved') {
    return {
      title: 'Paired',
      body: `${name} can now run agents and report to this hub.`,
      tone: 'ok',
    };
  }
  return {
    title: 'Rejected',
    body: 'The request was refused; the code can no longer be used.',
    tone: 'danger',
  };
}
