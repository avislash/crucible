import { describe, expect, it } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import { selectTurns } from './turns';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const BASE_TIME = Date.parse('2026-11-24T14:00:00.000Z');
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

function makeEvent(overrides: Readonly<Record<string, unknown>>): CrucibleEvent {
  const index = nextIndex;
  nextIndex += 1;
  const result = parseEvent({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(BASE_TIME + index * 1000).toISOString(),
    machine: 'laptop',
    session: 'cs_0123456789abcdef',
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

describe('selectTurns', () => {
  it('marks a prompt, its tools and its turn.end done with all event ids', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        ts: '2026-11-24T14:00:01.000Z',
        data: { prompt: 'Run it.', origin: 'user', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'tool.start',
        ts: '2026-11-24T14:00:02.000Z',
        data: { prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'tool.end',
        ts: '2026-11-24T14:00:03.000Z',
        data: { prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'turn.end',
        ts: '2026-11-24T14:00:04.000Z',
        data: { prompt_id: 'p1' },
      }),
    ];

    const turns = selectTurns(events);
    expect(turns).toHaveLength(1);
    const turn = turns[0];
    expect(turn).toBeDefined();
    if (turn === undefined) {
      return;
    }

    expect(turn.id).toBe('p1');
    expect(turn.session).toBe('cs_0123456789abcdef');
    expect(turn.origin).toBe('user');
    expect(turn.prompt).toBe('Run it.');
    expect(turn.status).toBe('done');
    expect(turn.startedAt).toBe('2026-11-24T14:00:01.000Z');
    expect(turn.endedAt).toBe('2026-11-24T14:00:04.000Z');
    expect(turn.eventIds).toEqual(events.map((event) => event.id));
  });

  it('interrupts a running turn when the next prompt arrives', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        ts: '2026-11-24T14:00:01.000Z',
        data: { prompt: 'One', origin: 'user', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'tool.start',
        ts: '2026-11-24T14:00:02.000Z',
        data: { prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'prompt',
        ts: '2026-11-24T14:00:03.000Z',
        data: { prompt: 'Two', origin: 'user', prompt_id: 'p2' },
      }),
    ];

    const turns = selectTurns(events);
    expect(turns).toHaveLength(2);
    const first = turns[0];
    const second = turns[1];
    expect(first).toBeDefined();
    expect(second).toBeDefined();
    if (first === undefined || second === undefined) {
      return;
    }

    expect(first.status).toBe('interrupted');
    expect(first.endedAt).toBe('2026-11-24T14:00:03.000Z');
    expect(second.status).toBe('running');
    expect(second.id).toBe('p2');
  });

  it('creates a shell turn for a turn.end with an unknown prompt id', () => {
    const end = makeEvent({
      kind: 'turn.end',
      ts: '2026-11-24T14:00:01.000Z',
      data: { prompt_id: 'shell-only' },
    });

    const turns = selectTurns([end]);
    expect(turns).toHaveLength(1);
    const turn = turns[0];
    expect(turn).toBeDefined();
    if (turn === undefined) {
      return;
    }

    expect(turn.id).toBe('shell-only');
    expect(turn.origin).toBe('shell');
    expect(turn.status).toBe('done');
    expect(turn.endedAt).toBe('2026-11-24T14:00:01.000Z');
    expect(turn.eventIds).toEqual([end.id]);
  });

  it('uses the prompt origin and treats a missing origin as user', () => {
    const agentPrompt = makeEvent({
      kind: 'prompt',
      data: { prompt: 'Child report.', origin: 'agent', prompt_id: 'agent-1' },
    });
    const userPrompt = makeEvent({
      kind: 'prompt',
      data: { prompt: 'Plain.', prompt_id: 'user-1' },
    });

    const turns = selectTurns([agentPrompt, userPrompt]);
    expect(turns.map((turn) => turn.origin)).toEqual(['agent', 'user']);
  });

  it('joins events without a prompt id to the open turn and creates implicit turns', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        data: { prompt: 'Go', origin: 'user', prompt_id: 'p1' },
      }),
      makeEvent({ kind: 'tool.start', data: {} }),
      makeEvent({ kind: 'turn.end', data: { prompt_id: 'p1' } }),
      makeEvent({ kind: 'tool.start', data: {} }),
    ];

    const turns = selectTurns(events);
    expect(turns).toHaveLength(2);
    const first = turns[0];
    const second = turns[1];
    expect(first).toBeDefined();
    expect(second).toBeDefined();
    if (first === undefined || second === undefined) {
      return;
    }

    expect(first.eventIds).toEqual([events[0]?.id, events[1]?.id, events[2]?.id]);
    expect(second.id).toBe(`implicit:${events[3]?.id ?? ''}`);
    expect(second.origin).toBe('unknown');
    expect(second.status).toBe('running');
  });

  it('ignores an internal subagent.end and does not change status', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        data: { prompt: 'Go', origin: 'user', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'subagent.end',
        data: { internal: true, prompt_id: 'p1' },
      }),
    ];

    const turns = selectTurns(events);
    expect(turns).toHaveLength(1);
    const turn = turns[0];
    expect(turn).toBeDefined();
    if (turn === undefined) {
      return;
    }

    expect(turn.status).toBe('running');
    expect(turn.eventIds).toEqual([events[0]?.id]);
  });

  it('marks running turns ended on session.end without adding the event', () => {
    const prompt = makeEvent({
      kind: 'prompt',
      data: { prompt: 'Go', origin: 'user', prompt_id: 'p1' },
    });
    const end = makeEvent({
      kind: 'session.end',
      ts: '2026-11-24T14:00:05.000Z',
      data: { prompt_id: 'p1' },
    });

    const turns = selectTurns([prompt, end]);
    expect(turns).toHaveLength(1);
    const turn = turns[0];
    expect(turn).toBeDefined();
    if (turn === undefined) {
      return;
    }

    expect(turn.status).toBe('ended');
    expect(turn.endedAt).toBe('2026-11-24T14:00:05.000Z');
    expect(turn.eventIds).toEqual([prompt.id]);
  });

  it('keeps separate sessions from interfering', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        session: 'cs_aaaaaaaaaaaaaaaa',
        data: { prompt: 'A', origin: 'user', prompt_id: 'a1' },
      }),
      makeEvent({
        kind: 'prompt',
        session: 'cs_bbbbbbbbbbbbbbbb',
        data: { prompt: 'B', origin: 'user', prompt_id: 'b1' },
      }),
      makeEvent({
        kind: 'prompt',
        session: 'cs_aaaaaaaaaaaaaaaa',
        data: { prompt: 'A2', origin: 'user', prompt_id: 'a2' },
      }),
    ];

    const turns = selectTurns(events);
    expect(turns.map((turn) => turn.id)).toEqual(['a1', 'b1', 'a2']);
    expect(turns.map((turn) => turn.status)).toEqual(['interrupted', 'running', 'running']);
  });

  it('keeps a done turn done when later events with its id arrive', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        data: { prompt: 'Go', origin: 'user', prompt_id: 'p1' },
      }),
      makeEvent({ kind: 'turn.end', data: { prompt_id: 'p1' } }),
      makeEvent({ kind: 'tool.start', data: { prompt_id: 'p1' } }),
    ];

    const turns = selectTurns(events);
    expect(turns).toHaveLength(1);
    const turn = turns[0];
    expect(turn).toBeDefined();
    if (turn === undefined) {
      return;
    }

    expect(turn.status).toBe('done');
    expect(turn.eventIds).toEqual(events.map((event) => event.id));
  });

  it('always sets done when a turn.end arrives after an interruption', () => {
    const events = [
      makeEvent({
        kind: 'prompt',
        data: { prompt: 'One', origin: 'user', prompt_id: 'p1' },
      }),
      makeEvent({
        kind: 'prompt',
        data: { prompt: 'Two', origin: 'user', prompt_id: 'p2' },
      }),
      makeEvent({ kind: 'turn.end', data: { prompt_id: 'p1' } }),
    ];

    const turns = selectTurns(events);
    const first = turns[0];
    expect(first).toBeDefined();
    if (first === undefined) {
      return;
    }
    expect(first.status).toBe('done');
  });
});
