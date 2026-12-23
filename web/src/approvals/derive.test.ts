import { beforeEach, describe, expect, it } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import {
  deriveApprovalBoard,
  formatDecisionTime,
  formatRelativeTime,
  pendingApprovalCount,
} from './derive';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const OTHER = 'cs_bbbbbbbbbbbbbbbb';

let nextIndex = 0;

function encodeBase32(value: number, length: number): string {
  let out = '';
  let current = value;
  for (let index = 0; index < length; index += 1) {
    out = `${ID_CHARS[current % ID_CHARS.length] ?? '0'}${out}`;
    current = Math.floor(current / ID_CHARS.length);
  }
  return out;
}

function ts(offsetMs: number): string {
  return new Date(BASE + offsetMs).toISOString();
}

function makeEvent(overrides: Readonly<Record<string, unknown>>): CrucibleEvent {
  const index = nextIndex;
  nextIndex += 1;
  const result = parseEvent({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: ts(index * 1000),
    machine: 'laptop',
    session: ROOT,
    parent_session: null,
    harness: 'claude-code',
    kind: 'prompt',
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  });
  if (!result.ok) {
    throw new Error(result.error);
  }
  return result.event;
}

function sessionStart(
  session: string,
  options: { readonly model?: string; readonly harness?: string; readonly ts?: string } = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'session.start',
    session,
    harness: options.harness ?? 'claude-code',
    data: {
      claude_session_id: session,
      ...(options.model === undefined ? {} : { model: options.model }),
    },
    ...(options.ts === undefined ? {} : { ts: options.ts }),
  });
}

function modelResponse(session: string, model: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'model.response',
    session,
    ts: ts(offsetMs),
    data: { model, provider: 'anthropic', tokens_per_s: 10 },
  });
}

function approvalRequest(
  session: string,
  approvalId: string | undefined,
  offsetMs: number,
  data: Readonly<Record<string, unknown>> = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'approval.request',
    session,
    ts: ts(offsetMs),
    target: 'github.push',
    data: {
      ...(approvalId === undefined ? {} : { approval_id: approvalId }),
      action: 'push-branch',
      rule: 'GitHub write actions',
      tool: 'github.push',
      ...data,
    },
  });
}

function approvalDecision(
  session: string,
  approvalId: string | undefined,
  offsetMs: number,
  data: Readonly<Record<string, unknown>> = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'approval.decision',
    session,
    ts: ts(offsetMs),
    target: 'github.push',
    data: {
      ...(approvalId === undefined ? {} : { approval_id: approvalId }),
      decision: 'approved',
      decided_by: 'you on phone',
      ...data,
    },
  });
}

beforeEach(() => {
  nextIndex = 0;
});

describe('deriveApprovalBoard', () => {
  it('pairs requests and decisions and keeps the newest decision first', () => {
    const events = [
      approvalRequest(ROOT, 'a1', 0),
      approvalRequest(ROOT, 'a2', 1000),
      approvalDecision(ROOT, 'a1', 2000, { decision: 'denied', decided_by: 'you' }),
      approvalDecision(ROOT, 'a2', 3000, { decision: 'approved', decided_by: 'you on laptop' }),
    ];

    const board = deriveApprovalBoard(events);
    expect(board.pendingCount).toBe(0);
    expect(board.pending).toHaveLength(0);
    expect(board.decided.map((item) => item.requestId)).toEqual(['a2', 'a1']);
    expect(board.decided[0]?.decision).toBe('approved');
    expect(board.decided[0]?.decidedBy).toBe('you on laptop');
    expect(board.decided[0]?.decidedAt).toBe(ts(3000));
    expect(board.decided[1]?.decision).toBe('denied');
    expect(board.decided[1]?.decidedBy).toBe('you');
  });

  it('returns pending requests oldest first', () => {
    const events = [approvalRequest(ROOT, 'later', 2000), approvalRequest(OTHER, 'earlier', 1000)];

    const board = deriveApprovalBoard(events);
    expect(board.pendingCount).toBe(2);
    expect(board.pending.map((item) => item.requestId)).toEqual(['earlier', 'later']);
  });

  it('derives the card fields, details, preview and reason', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      approvalRequest(ROOT, 'a1', 1000, {
        repository: 'example/crucible',
        branch: 'bump-vllm',
        changes: '1 file · +12 −3',
        diff: '- old\n+ new',
        reason: 'Branch is ready.',
      }),
    ];

    const board = deriveApprovalBoard(events);
    const item = board.pending[0];
    expect(item).toBeDefined();
    if (item === undefined) {
      return;
    }

    expect(item.key).toBe(`${ROOT}\u0000a1`);
    expect(item.requestId).toBe('a1');
    expect(item.agent).toBe('Claude Code · aaaa');
    expect(item.machine).toBe('laptop');
    expect(item.model).toBe('claude-opus-5-5');
    expect(item.rule).toBe('GitHub write actions');
    expect(item.action).toBe('push-branch');
    expect(item.tool).toBe('github.push');
    expect(item.title).toBe('push-branch');
    expect(item.details).toEqual([
      { label: 'Tool', value: 'github.push' },
      { label: 'Repository', value: 'example/crucible' },
      { label: 'Branch', value: 'bump-vllm' },
      { label: 'Changes', value: '1 file · +12 −3' },
    ]);
    expect(item.preview).toBe('- old\n+ new');
    expect(item.reason).toBe('Branch is ready.');
    expect(item.requestedAt).toBe(ts(1000));
    expect(item.decision).toBeNull();
    expect(item.decidedAt).toBeNull();
    expect(item.decidedBy).toBeNull();
  });

  it('labels a session without a start event with its harness name and short id', () => {
    const events = [approvalRequest(ROOT, 'a1', 1000)];
    const board = deriveApprovalBoard(events);
    expect(board.pending[0]?.agent).toBe('Claude Code · aaaa');
  });

  it('uses the latest turn model for the card model when session.start has none', () => {
    const events = [
      sessionStart(ROOT),
      modelResponse(ROOT, 'claude-opus-5-5', 500),
      modelResponse(ROOT, 'claude-haiku-5-5', 600),
      approvalRequest(ROOT, 'a1', 1000),
    ];

    expect(deriveApprovalBoard(events).pending[0]?.model).toBe('claude-haiku-5-5');
  });

  it('prefers the session main model over another model turn call', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      modelResponse(ROOT, 'claude-haiku-5-5', 500),
      approvalRequest(ROOT, 'a1', 1000),
    ];

    expect(deriveApprovalBoard(events).pending[0]?.model).toBe('claude-opus-5-5');
  });

  it('ignores side-class model calls for the card model', () => {
    const events = [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(500),
        data: { model: 'claude-haiku-5-5', provider: 'anthropic', class: 'title' },
      }),
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(600),
        data: { model: 'claude-haiku-5-5', provider: 'anthropic', class: 'other' },
      }),
      approvalRequest(ROOT, 'a1', 1000),
    ];

    expect(deriveApprovalBoard(events).pending[0]?.model).toBe('claude-opus-5-5');
  });

  it('labels sessions with their folder and short id, or the harness fallback', () => {
    const events = [approvalRequest(ROOT, 'a1', 0)];
    const hermes = makeEvent({
      kind: 'approval.request',
      session: OTHER,
      harness: 'hermes',
      data: { approval_id: 'a2', action: 'fetch', rule: 'web', tool: 'WebFetch' },
    });

    const board = deriveApprovalBoard([...events, hermes]);
    expect(board.pending.find((item) => item.session === OTHER)?.agent).toBe('Hermes · bbbb');
  });

  it('falls back to the request event id when the request has no approval_id', () => {
    const request = approvalRequest(ROOT, undefined, 0);
    const decision = approvalDecision(ROOT, request.id, 1000);

    const board = deriveApprovalBoard([request, decision]);
    expect(board.pendingCount).toBe(0);
    expect(board.decided).toHaveLength(1);
    expect(board.decided[0]?.requestId).toBe(request.id);
    expect(board.decided[0]?.key).toBe(`${ROOT}\u0000${request.id}`);
  });

  it('ignores a decision with no matching request', () => {
    const board = deriveApprovalBoard([
      approvalRequest(ROOT, 'a1', 0),
      approvalDecision(OTHER, 'a1', 1000),
      approvalDecision(ROOT, 'missing', 2000),
    ]);

    expect(board.pendingCount).toBe(1);
    expect(board.decided).toHaveLength(0);
  });

  it('removes a pending request when its decision has no verdict', () => {
    const board = deriveApprovalBoard([
      approvalRequest(ROOT, 'a1', 0),
      makeEvent({
        kind: 'approval.decision',
        session: ROOT,
        ts: ts(1000),
        data: { approval_id: 'a1' },
      }),
    ]);

    expect(board.pendingCount).toBe(0);
    expect(board.decided[0]?.decision).toBeNull();
  });

  it('keeps requests independent per session', () => {
    const board = deriveApprovalBoard([
      approvalRequest(ROOT, 'a1', 0),
      approvalRequest(OTHER, 'a1', 1000),
      approvalDecision(ROOT, 'a1', 2000),
    ]);

    expect(board.pendingCount).toBe(1);
    expect(board.pending[0]?.session).toBe(OTHER);
    expect(board.decided).toHaveLength(1);
  });
});

describe('pendingApprovalCount', () => {
  it('counts pending requests overall and per session', () => {
    const events = [
      approvalRequest(ROOT, 'a1', 0),
      approvalRequest(OTHER, 'a2', 1000),
      approvalDecision(ROOT, 'a1', 2000),
    ];

    expect(pendingApprovalCount(events)).toBe(1);
    expect(pendingApprovalCount(events, ROOT)).toBe(0);
    expect(pendingApprovalCount(events, OTHER)).toBe(1);
  });
});

describe('formatRelativeTime', () => {
  it('formats just now, seconds, minutes, hours and days', () => {
    expect(formatRelativeTime(ts(0), BASE + 3000)).toBe('just now');
    expect(formatRelativeTime(ts(0), BASE + 12_000)).toBe('12 s ago');
    expect(formatRelativeTime(ts(0), BASE + 2 * 60_000)).toBe('2 min ago');
    expect(formatRelativeTime(ts(0), BASE + 3 * 3_600_000)).toBe('3 h ago');
    expect(formatRelativeTime(ts(0), BASE + 2 * 86_400_000)).toBe('2 d ago');
    expect(formatRelativeTime('not a timestamp', BASE)).toBe('');
  });
});

describe('formatDecisionTime', () => {
  it('uses clock time for today', () => {
    expect(formatDecisionTime(ts(0), BASE + 60_000)).toBe('14:00');
  });

  it('uses a weekday for the last week', () => {
    const earlier = ts(-3 * 86_400_000);
    const expected = new Intl.DateTimeFormat('en-GB', { weekday: 'short' }).format(
      new Date(earlier),
    );
    expect(formatDecisionTime(earlier, BASE)).toBe(expected);
  });

  it('uses a short date for older decisions', () => {
    const older = ts(-10 * 86_400_000);
    const expected = new Intl.DateTimeFormat('en-GB', { day: '2-digit', month: 'short' }).format(
      new Date(older),
    );
    expect(formatDecisionTime(older, BASE)).toBe(expected);
  });
});
