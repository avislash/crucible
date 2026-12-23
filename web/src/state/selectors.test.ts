import { describe, expect, it } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import {
  selectActiveSessions,
  selectMachines,
  selectSessionLabels,
  selectSessions,
} from './selectors';

const PARENT_SESSION = 'cs_0123456789abcdef';
const CHILD_SESSION = 'cc_00000000-0000-4000-8000-000000000001';

function makeEvent(overrides: Readonly<Record<string, unknown>>): CrucibleEvent {
  const result = parseEvent({
    v: 1,
    id: 'evt_01JD6R2V5Q8Z4N7K3M9X2B1C0D',
    ts: '2026-11-24T14:02:12.000Z',
    machine: 'laptop',
    session: PARENT_SESSION,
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

describe('selectors', () => {
  it('builds sessions from start and end events', () => {
    const events = [
      makeEvent({
        kind: 'session.start',
        ts: '2026-11-24T14:02:01.000Z',
        data: { cwd: '/work/example-project', model: 'claude-opus-5-5' },
      }),
      makeEvent({
        kind: 'prompt',
        ts: '2026-11-24T14:02:02.000Z',
      }),
      makeEvent({
        kind: 'session.start',
        session: CHILD_SESSION,
        parent_session: PARENT_SESSION,
        ts: '2026-11-24T14:02:03.000Z',
        data: { model: 'deepseek' },
      }),
      makeEvent({
        kind: 'session.end',
        session: CHILD_SESSION,
        parent_session: PARENT_SESSION,
        ts: '2026-11-24T14:02:04.000Z',
      }),
      makeEvent({
        kind: 'gap',
        session: null,
        ts: '2026-11-24T14:02:05.000Z',
        data: { dropped: 3 },
      }),
    ];

    const sessions = selectSessions(events);
    expect(sessions).toHaveLength(2);

    const parent = sessions[0];
    const child = sessions[1];
    expect(parent).toBeDefined();
    expect(child).toBeDefined();
    if (parent === undefined || child === undefined) {
      return;
    }

    expect(parent.id).toBe(PARENT_SESSION);
    expect(parent.parentSession).toBeNull();
    expect(parent.cwd).toBe('/work/example-project');
    expect(parent.model).toBe('claude-opus-5-5');
    expect(parent.startedAt).toBe('2026-11-24T14:02:01.000Z');
    expect(parent.lastEventAt).toBe('2026-11-24T14:02:02.000Z');
    expect(parent.active).toBe(true);

    expect(child.id).toBe(CHILD_SESSION);
    expect(child.parentSession).toBe(PARENT_SESSION);
    expect(child.model).toBe('deepseek');
    expect(child.startedAt).toBe('2026-11-24T14:02:03.000Z');
    expect(child.endedAt).toBe('2026-11-24T14:02:04.000Z');
    expect(child.active).toBe(false);
  });

  it('takes the session model from turn calls only', () => {
    const events = [
      makeEvent({
        kind: 'session.start',
        ts: '2026-11-24T14:02:01.000Z',
        data: { cwd: '/work/example-project' },
      }),
      makeEvent({
        kind: 'model.response',
        ts: '2026-11-24T14:02:02.000Z',
        data: { model: 'claude-opus-5-5', provider: 'anthropic', class: 'turn' },
      }),
      makeEvent({
        kind: 'model.response',
        ts: '2026-11-24T14:02:03.000Z',
        data: { model: 'claude-haiku-5-5', provider: 'anthropic', class: 'title' },
      }),
      makeEvent({
        kind: 'model.response',
        ts: '2026-11-24T14:02:04.000Z',
        data: { model: 'claude-haiku-5-5', provider: 'anthropic', class: 'other' },
      }),
    ];

    const sessions = selectSessions(events);
    expect(sessions).toHaveLength(1);
    expect(sessions[0]?.model).toBe('claude-opus-5-5');
  });

  it('ignores gap events and reactivates a session when a start follows an end', () => {
    const events = [
      makeEvent({ kind: 'session.start' }),
      makeEvent({ kind: 'gap', session: null }),
      makeEvent({
        kind: 'session.end',
        session: CHILD_SESSION,
        parent_session: PARENT_SESSION,
        data: {},
      }),
      makeEvent({
        kind: 'session.start',
        session: CHILD_SESSION,
        parent_session: PARENT_SESSION,
      }),
    ];

    const sessions = selectSessions(events);
    expect(sessions.map((session) => session.id)).toEqual([PARENT_SESSION, CHILD_SESSION]);
    expect(sessions.map((session) => session.active)).toEqual([true, true]);
    expect(sessions[1]?.endedAt).toBeUndefined();

    const active = selectActiveSessions(events);
    expect(active.map((session) => session.id)).toEqual([PARENT_SESSION, CHILD_SESSION]);
  });

  it('keeps a session inactive after a start followed by an end', () => {
    const events = [
      makeEvent({ kind: 'session.start', ts: '2026-11-24T14:02:01.000Z' }),
      makeEvent({ kind: 'session.end', ts: '2026-11-24T14:02:02.000Z' }),
    ];

    const sessions = selectSessions(events);
    expect(sessions).toHaveLength(1);
    const session = sessions[0];
    expect(session).toBeDefined();
    if (session === undefined) {
      return;
    }

    expect(session.active).toBe(false);
    expect(session.endedAt).toBe('2026-11-24T14:02:02.000Z');
    expect(selectActiveSessions(events)).toHaveLength(0);
  });

  it('reactivates a session and clears endedAt on a later start', () => {
    const events = [
      makeEvent({ kind: 'session.start', ts: '2026-11-24T14:02:01.000Z' }),
      makeEvent({ kind: 'session.end', ts: '2026-11-24T14:02:02.000Z' }),
      makeEvent({ kind: 'session.start', ts: '2026-11-24T14:02:03.000Z' }),
    ];

    const sessions = selectSessions(events);
    expect(sessions).toHaveLength(1);
    const session = sessions[0];
    expect(session).toBeDefined();
    if (session === undefined) {
      return;
    }

    expect(session.active).toBe(true);
    expect(session.endedAt).toBeUndefined();
    expect(session.startedAt).toBe('2026-11-24T14:02:03.000Z');
    expect(session.lastEventAt).toBe('2026-11-24T14:02:03.000Z');
  });

  it('labels sessions in order of first appearance', () => {
    const events = [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', harness: 'claude-code' }),
      makeEvent({ session: 'cs_bbbbbbbbbbbbbbbb', harness: 'claude-code' }),
      makeEvent({ session: 'cs_cccccccccccccccc', harness: 'hermes' }),
      makeEvent({ kind: 'gap', session: null }),
    ];

    const labels = selectSessionLabels(events);
    expect(labels.get('cs_aaaaaaaaaaaaaaaa')).toBe('Claude Code · aaaa');
    expect(labels.get('cs_bbbbbbbbbbbbbbbb')).toBe('Claude Code · bbbb');
    expect(labels.get('cs_cccccccccccccccc')).toBe('Hermes · cccc');
    expect(labels.size).toBe(3);
  });

  it('distinguishes repeated sessions without a cwd by their short ids', () => {
    const events = [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', harness: 'hermes' }),
      makeEvent({ session: 'cs_bbbbbbbbbbbbbbbb', harness: 'hermes' }),
    ];

    const labels = selectSessionLabels(events);
    expect(labels.get('cs_aaaaaaaaaaaaaaaa')).toBe('Hermes · aaaa');
    expect(labels.get('cs_bbbbbbbbbbbbbbbb')).toBe('Hermes · bbbb');
  });

  it('uses the basename of the cwd from session.start', () => {
    const events = [
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'session.start',
        data: { cwd: '/home/avi/repos/forge/crucible' },
      }),
    ];

    expect(selectSessionLabels(events).get('cs_aaaaaaaaaaaaaaaa')).toBe('crucible · aaaa');
  });

  it('keeps labels for ended sessions', () => {
    const events = [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', kind: 'session.start' }),
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', kind: 'session.end' }),
    ];

    expect(selectSessionLabels(events).get('cs_aaaaaaaaaaaaaaaa')).toBe('Claude Code · aaaa');
  });

  it('ignores gap events when labelling sessions', () => {
    const events = [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa' }),
      makeEvent({ kind: 'gap', session: null }),
      makeEvent({ session: 'cs_bbbbbbbbbbbbbbbb' }),
    ];

    const labels = selectSessionLabels(events);
    expect(labels.get('cs_aaaaaaaaaaaaaaaa')).toBe('Claude Code · aaaa');
    expect(labels.get('cs_bbbbbbbbbbbbbbbb')).toBe('Claude Code · bbbb');
  });

  it('returns sorted unique machines', () => {
    const events = [
      makeEvent({ machine: 'spark-02' }),
      makeEvent({ machine: 'laptop' }),
      makeEvent({ machine: 'hub' }),
      makeEvent({ machine: 'laptop' }),
      makeEvent({ kind: 'gap', session: null, machine: 'spark-01' }),
    ];

    expect(selectMachines(events)).toEqual(['hub', 'laptop', 'spark-01', 'spark-02']);
  });
});
