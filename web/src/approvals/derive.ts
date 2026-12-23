import { dataString } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import { approvalFields, type ApprovalDecision } from '../api/mock/provisional';
import { formatClock } from '../feed/format';
import { selectSessionLabels } from '../state/selectors';
import {
  buildSessionIdentityResolver,
  isGatewayEvent,
  type SessionIdentityResolver,
} from '../state/sessionIdentity';
import {
  accumulateSessionModel,
  emptySessionModelState,
  modelDisplay,
  type SessionModelState,
} from '../state/sessionModel';
import { harnessDisplayName, sessionLabel } from '../state/sessionLabel';

export interface ApprovalDetail {
  readonly label: string;
  readonly value: string;
}

/**
 * A held action, from its `approval.request` and (once decided) the matching
 * `approval.decision`. Requests and decisions are paired per session on the
 * provisional `approval_id`, falling back to the request event id when the
 * request carries no id.
 */
export interface ApprovalItem {
  readonly key: string;
  /** The id passed to `HubClient.decide`. */
  readonly requestId: string;
  readonly session: string | null;
  readonly agent: string;
  readonly machine: string;
  readonly model: string | null;
  readonly rule: string | null;
  readonly action: string | null;
  readonly tool: string | null;
  readonly title: string;
  readonly details: readonly ApprovalDetail[];
  readonly preview: string | null;
  readonly reason: string | null;
  readonly requestedAt: string;
  readonly decision: ApprovalDecision | null;
  readonly decidedAt: string | null;
  readonly decidedBy: string | null;
}

export interface ApprovalBoard {
  /** Requests with no matching decision, oldest first. */
  readonly pending: readonly ApprovalItem[];
  /** Paired requests and decisions, newest decision first. */
  readonly decided: readonly ApprovalItem[];
  readonly pendingCount: number;
}

const RESERVED_APPROVAL_KEYS: ReadonlySet<string> = new Set([
  'approval_id',
  'action',
  'rule',
  'tool',
  'decision',
  'decided_by',
  'prompt_id',
  'tool_use_id',
  'diff',
  'preview',
  'reason',
  'agent_reason',
]);

function parseTs(ts: string): number {
  const value = Date.parse(ts);
  return Number.isFinite(value) ? value : 0;
}

export function approvalAgentName(harness: string): string {
  return harnessDisplayName(harness);
}

/**
 * The stable key shared by an approval request and its decision. A decision
 * without an `approval_id` gets a key of its own and therefore never matches a
 * request.
 */
export function approvalRequestKey(
  event: CrucibleEvent,
  session: string | null = event.session,
): string {
  const fields = approvalFields(event);
  const id =
    fields.approval_id !== undefined && fields.approval_id !== '' ? fields.approval_id : event.id;
  return `${session ?? ''}\u0000${id}`;
}

function humanizeKey(key: string): string {
  const spaced = key.replace(/[_-]+/g, ' ').trim();
  if (spaced === '') {
    return key;
  }
  return `${spaced.charAt(0).toUpperCase()}${spaced.slice(1)}`;
}

function detailValue(value: unknown): string | null {
  if (typeof value === 'string') {
    return value === '' ? null : value;
  }
  if (typeof value === 'number') {
    return Number.isFinite(value) ? String(value) : null;
  }
  if (typeof value === 'boolean') {
    return String(value);
  }
  if (value === null || value === undefined) {
    return null;
  }
  try {
    const serialized: unknown = JSON.stringify(value);
    if (typeof serialized !== 'string' || serialized === '') {
      return null;
    }
    return serialized;
  } catch {
    return null;
  }
}

function modelBySession(
  events: readonly CrucibleEvent[],
  resolver: SessionIdentityResolver,
): ReadonlyMap<string, string> {
  const states = new Map<string, SessionModelState>();

  for (const event of events) {
    const session = resolver.resolveEventSession(event);
    if (session === null) {
      continue;
    }
    let state = states.get(session);
    if (state === undefined) {
      state = emptySessionModelState();
      states.set(session, state);
    }
    accumulateSessionModel(state, event, parseTs(event.ts), {
      gateway: isGatewayEvent(event),
    });
  }

  const models = new Map<string, string>();
  for (const [session, state] of states) {
    const model = modelDisplay(state).model;
    if (model !== null) {
      models.set(session, model);
    }
  }
  return models;
}

function firstString(event: CrucibleEvent, keys: readonly string[]): string | null {
  for (const key of keys) {
    const value = dataString(event, key);
    if (value !== undefined && value !== '') {
      return value;
    }
  }
  return null;
}

function buildApprovalItem(
  event: CrucibleEvent,
  model: string | null,
  labels: ReadonlyMap<string, string>,
  session: string | null,
): ApprovalItem {
  const fields = approvalFields(event);
  const details: ApprovalDetail[] = [];

  if (fields.tool !== undefined && fields.tool !== '') {
    details.push({ label: 'Tool', value: fields.tool });
  }

  for (const [key, value] of Object.entries(event.data)) {
    if (RESERVED_APPROVAL_KEYS.has(key)) {
      continue;
    }
    const text = detailValue(value);
    if (text !== null) {
      details.push({ label: humanizeKey(key), value: text });
    }
  }

  const previewText = firstString(event, ['diff', 'preview']);
  const reasonText = firstString(event, ['reason', 'agent_reason']);
  const action = fields.action ?? null;

  return {
    key: approvalRequestKey(event, session),
    requestId:
      fields.approval_id !== undefined && fields.approval_id !== '' ? fields.approval_id : event.id,
    session,
    agent:
      session === null
        ? harnessDisplayName(event.harness)
        : (labels.get(session) ?? sessionLabel(session, undefined, event.harness)),
    machine: event.machine,
    model,
    rule: fields.rule ?? null,
    action,
    tool: fields.tool ?? null,
    title: action ?? fields.tool ?? 'Approval',
    details,
    preview: previewText,
    reason: reasonText,
    requestedAt: event.ts,
    decision: null,
    decidedAt: null,
    decidedBy: null,
  };
}

/**
 * The number of requests with no matching decision, optionally for one
 * session. Kept separate from `deriveApprovalBoard` so callers that only need
 * a count do not build every detail.
 */
export function pendingApprovalCount(events: readonly CrucibleEvent[], session?: string): number {
  const pending = new Set<string>();
  const resolver = buildSessionIdentityResolver(events);

  for (const event of events) {
    if (event.kind !== 'approval.request' && event.kind !== 'approval.decision') {
      continue;
    }
    const eventSession = resolver.resolveEventSession(event);
    if (session !== undefined && eventSession !== session) {
      continue;
    }
    const key = approvalRequestKey(event, eventSession);
    if (event.kind === 'approval.request') {
      pending.add(key);
    } else {
      pending.delete(key);
    }
  }

  return pending.size;
}

export function deriveApprovalBoard(events: readonly CrucibleEvent[]): ApprovalBoard {
  const resolver = buildSessionIdentityResolver(events);
  const models = modelBySession(events, resolver);
  const labels = selectSessionLabels(events);
  const pending = new Map<string, ApprovalItem>();
  const decided: ApprovalItem[] = [];

  for (const event of events) {
    if (event.kind === 'approval.request') {
      const eventSession = resolver.resolveEventSession(event);
      const key = approvalRequestKey(event, eventSession);
      pending.set(
        key,
        buildApprovalItem(event, models.get(eventSession ?? '') ?? null, labels, eventSession),
      );
      continue;
    }

    if (event.kind !== 'approval.decision') {
      continue;
    }

    const key = approvalRequestKey(event, resolver.resolveEventSession(event));
    const request = pending.get(key);
    if (request === undefined) {
      continue;
    }

    pending.delete(key);
    const fields = approvalFields(event);
    decided.push({
      ...request,
      decision: fields.decision ?? null,
      decidedAt: event.ts,
      decidedBy: fields.decided_by ?? null,
    });
  }

  const pendingItems = [...pending.values()].sort(
    (left, right) => parseTs(left.requestedAt) - parseTs(right.requestedAt),
  );
  decided.sort((left, right) => parseTs(right.decidedAt ?? '') - parseTs(left.decidedAt ?? ''));

  return {
    pending: pendingItems,
    decided,
    pendingCount: pendingItems.length,
  };
}

/** A short "2 min ago" style age, rounded down. */
export function formatRelativeTime(ts: string, nowMs: number): string {
  const value = Date.parse(ts);
  if (!Number.isFinite(value)) {
    return '';
  }

  const seconds = Math.max(0, Math.floor((nowMs - value) / 1000));
  if (seconds < 5) {
    return 'just now';
  }
  if (seconds < 60) {
    return `${seconds} s ago`;
  }

  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) {
    return `${minutes} min ago`;
  }

  const hours = Math.floor(minutes / 60);
  if (hours < 24) {
    return `${hours} h ago`;
  }

  return `${Math.floor(hours / 24)} d ago`;
}

function startOfDay(date: Date): Date {
  return new Date(date.getFullYear(), date.getMonth(), date.getDate());
}

function sameDay(left: Date, right: Date): boolean {
  return (
    left.getFullYear() === right.getFullYear() &&
    left.getMonth() === right.getMonth() &&
    left.getDate() === right.getDate()
  );
}

/**
 * A decision time: clock time for today, weekday for the last week, and a
 * short date before that.
 */
export function formatDecisionTime(ts: string, nowMs: number): string {
  const value = Date.parse(ts);
  if (!Number.isFinite(value)) {
    return '';
  }

  const date = new Date(value);
  const now = new Date(nowMs);
  if (sameDay(date, now)) {
    return formatClock(ts).slice(0, 5);
  }

  const dayDiff = Math.floor((startOfDay(now).getTime() - startOfDay(date).getTime()) / 86_400_000);
  if (dayDiff >= 0 && dayDiff < 7) {
    return new Intl.DateTimeFormat('en-GB', { weekday: 'short' }).format(date);
  }

  return new Intl.DateTimeFormat('en-GB', { day: '2-digit', month: 'short' }).format(date);
}
