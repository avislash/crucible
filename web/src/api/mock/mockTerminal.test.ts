import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { TerminalExit, TerminalState } from '../client';
import type { CrucibleEvent, EventKind } from '../event';
import { parseEvent } from '../validate';
import { MockHub } from './mockHub';
import { OUTPUT_BUFFER_LIMIT, terminalLinesFor } from './mockTerminal';
import { SCENARIO_DURATION_MS } from './scenario';

const SESSION = 'cs_0123456789abcdef';
const EVENT_ID = 'evt_01JD6R2V5Q8Z4N7K3M9X2B1C00';
const TS = '2026-11-24T14:00:00.000Z';
const FORBIDDEN_TEXT = /@|sk-|https?:\/\//;

function makeEvent(
  kind: EventKind,
  data: Readonly<Record<string, unknown>>,
  session: string = SESSION,
  ts: string = TS,
): CrucibleEvent {
  return {
    v: 1,
    id: EVENT_ID,
    ts,
    machine: 'laptop',
    session,
    parent_session: null,
    harness: 'claude-code',
    kind,
    source: 'claude',
    target: '',
    data,
  };
}

function stringChunks(): { chunks: string[]; listener: (data: string | Uint8Array) => void } {
  const chunks: string[] = [];
  return {
    chunks,
    listener: (data) => {
      chunks.push(typeof data === 'string' ? data : '');
    },
  };
}

describe('terminalLinesFor', () => {
  it('renders the session header with a model', () => {
    const text = terminalLinesFor(makeEvent('session.start', { model: 'claude-opus-5-5' }));

    expect(text).toContain('~/example-project $ claude');
    expect(text).toContain('Claude Code · claude-opus-5-5 · via hub');
    expect(text).toContain('\x1b[2m');
  });

  it('renders the session header without a model for a child session', () => {
    const text = terminalLinesFor(makeEvent('session.start', {}));

    expect(text).toContain('~/example-project $ claude');
    expect(text).toContain('Claude Code · via hub');
    expect(text).not.toContain('claude-opus-5-5');
  });

  it('renders a prompt with a blue chevron', () => {
    const text = terminalLinesFor(makeEvent('prompt', { prompt: 'Run the suite.' }));

    expect(text).toBe('\x1b[34m>\x1b[0m Run the suite.\r\n');
  });

  it('renders a tool start with a green dot and a short argument', () => {
    const text = terminalLinesFor(
      makeEvent('tool.start', { tool: 'Bash', input: { command: 'go test ./...' } }),
    );

    expect(text).toBe('\x1b[32m●\x1b[0m Bash go test ./...\r\n');
  });

  it('renders a failing tool end in red', () => {
    const text = terminalLinesFor(makeEvent('tool.end', { tool: 'Bash', error: 'exit status 1' }));

    expect(text).toBe('\x1b[31m  └ failed\x1b[0m\r\n');
  });

  it('renders nothing for a successful tool end', () => {
    expect(terminalLinesFor(makeEvent('tool.end', { tool: 'Bash' }))).toBe('');
  });

  it('renders the last message of a turn on its own line', () => {
    const text = terminalLinesFor(
      makeEvent('turn.end', { last_assistant_message: 'The build is clean.' }),
    );

    expect(text).toBe('The build is clean.\r\n');
  });

  it('renders nothing for unrelated kinds', () => {
    expect(terminalLinesFor(makeEvent('metric', { host: 'laptop' }))).toBe('');
  });
});

describe('MockTerminalChannel', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('attaches on the next tick, replays the buffer once and then streams live output', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', { model: 'claude-opus-5-5' }));

    const channel = hub.terminal(SESSION);
    const { chunks, listener } = stringChunks();
    channel.onOutput(listener);

    expect(channel.state()).toBe('attaching');
    vi.advanceTimersByTime(0);

    expect(channel.state()).toBe('open');
    expect(chunks).toHaveLength(1);
    expect(chunks[0]).toContain('~/example-project $ claude');
    expect(chunks[0]).toContain('Claude Code · claude-opus-5-5 · via hub');

    hub.inject(makeEvent('prompt', { prompt: 'Run the tests.' }));
    expect(chunks).toHaveLength(2);
    expect(chunks[1]).toContain('Run the tests.');

    const later = stringChunks();
    channel.onOutput(later.listener);
    expect(later.chunks).toHaveLength(0);

    hub.inject(makeEvent('tool.start', { tool: 'Bash', input: { command: 'go test ./...' } }));
    expect(later.chunks).toHaveLength(1);
    expect(later.chunks[0]).toContain('Bash go test ./...');

    hub.close();
  });

  it('queues output while there is no listener and delivers it in order on subscribe', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', { model: 'claude-opus-5-5' }));

    const channel = hub.terminal(SESSION);
    vi.advanceTimersByTime(0);
    expect(channel.state()).toBe('open');

    hub.inject(makeEvent('prompt', { prompt: 'Queued before subscribe.' }));

    const { chunks, listener } = stringChunks();
    channel.onOutput(listener);

    expect(chunks).toHaveLength(1);
    const queued = chunks[0] ?? '';
    expect(queued).toContain('~/example-project $ claude');
    expect(queued).toContain('Queued before subscribe.');
    expect(queued.indexOf('~/example-project $ claude')).toBeLessThan(
      queued.indexOf('Queued before subscribe.'),
    );
    expect(queued.split('Queued before subscribe.')).toHaveLength(2);

    hub.close();
  });

  it('queues output again after every listener unsubscribes', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));

    const channel = hub.terminal(SESSION);
    const first = stringChunks();
    const unsubscribe = channel.onOutput(first.listener);
    vi.advanceTimersByTime(0);
    expect(first.chunks).toHaveLength(1);

    unsubscribe();
    hub.inject(makeEvent('prompt', { prompt: 'While nobody listened.' }));

    const second = stringChunks();
    channel.onOutput(second.listener);

    expect(second.chunks).toHaveLength(1);
    expect(second.chunks[0]).toContain('While nobody listened.');
    expect(second.chunks[0]).not.toContain('~/example-project $ claude');

    hub.close();
  });

  it('caps the queued output and trims it at a line start', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));

    const channel = hub.terminal(SESSION);
    vi.advanceTimersByTime(0);
    expect(channel.state()).toBe('open');

    const line = 'x'.repeat(120);
    for (let index = 0; index < 800; index += 1) {
      hub.inject(makeEvent('turn.end', { last_assistant_message: line }));
    }

    const { chunks, listener } = stringChunks();
    channel.onOutput(listener);

    expect(chunks).toHaveLength(1);
    const queued = chunks[0] ?? '';
    expect(queued.length).toBeGreaterThan(0);
    expect(queued.length).toBeLessThanOrEqual(OUTPUT_BUFFER_LIMIT);
    expect(queued.split('\r\n')[0]).toBe(line);

    hub.close();
  });

  it('reports the state sequence for a normal attach and an exit', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));

    const channel = hub.terminal(SESSION);
    const states: TerminalState[] = [];
    channel.onState((state) => {
      states.push(state);
    });

    vi.advanceTimersByTime(0);
    expect(states).toEqual(['open']);

    hub.inject(makeEvent('session.end', {}, SESSION, '2026-11-24T14:03:00.000Z'));
    expect(states).toEqual(['open', 'exited']);

    hub.close();
  });

  it('reports a close', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));

    const channel = hub.terminal(SESSION);
    const states: TerminalState[] = [];
    channel.onState((state) => {
      states.push(state);
    });

    vi.advanceTimersByTime(0);
    channel.close();

    expect(states).toEqual(['open', 'closed']);

    hub.close();
  });

  it('reports open then exited when attaching to an ended session', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));
    hub.inject(makeEvent('session.end', {}, SESSION, '2026-11-24T14:03:00.000Z'));

    const channel = hub.terminal(SESSION);
    const states: TerminalState[] = [];
    channel.onState((state) => {
      states.push(state);
    });

    vi.advanceTimersByTime(0);
    expect(states).toEqual(['open', 'exited']);

    hub.close();
  });

  it('echoes typed input per channel without appending it to the shared buffer', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));

    const channel = hub.terminal(SESSION);
    const { chunks, listener } = stringChunks();
    channel.onOutput(listener);
    vi.advanceTimersByTime(0);
    const replayCount = chunks.length;

    channel.write('ab');
    expect(chunks.at(-1)).toBe('ab');

    channel.write('\x7f');
    expect(chunks.at(-1)).toBe('\b \b');

    channel.write('\r');
    expect(chunks.at(-1)).toContain('\r\n');
    expect(chunks.at(-1)).toContain('\x1b[2m(mock) sent to the agent: a\x1b[0m');

    expect(chunks.length).toBeGreaterThan(replayCount);

    const second = hub.terminal(SESSION);
    const secondChunks = stringChunks();
    second.onOutput(secondChunks.listener);
    vi.advanceTimersByTime(0);
    expect(secondChunks.chunks).toHaveLength(1);
    expect(secondChunks.chunks[0]).not.toContain('(mock) sent to the agent');

    hub.close();
  });

  it('ignores input unless the channel is open', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));

    const channel = hub.terminal(SESSION);
    const { chunks, listener } = stringChunks();
    channel.onOutput(listener);

    channel.write('x');
    expect(chunks).toHaveLength(0);

    vi.advanceTimersByTime(0);
    const count = chunks.length;

    channel.close();
    channel.write('y');
    expect(chunks).toHaveLength(count);

    hub.close();
  });

  it('stores valid resize sizes and ignores invalid ones', () => {
    const hub = new MockHub({ loop: false });
    const channel = hub.terminal(SESSION);

    expect(channel.lastSize()).toBeNull();

    channel.resize(80, 24);
    expect(channel.lastSize()).toEqual({ cols: 80, rows: 24 });

    channel.resize(0, 24);
    channel.resize(80, -1);
    channel.resize(80.5, 24);
    channel.resize(80, 24.5);

    expect(channel.lastSize()).toEqual({ cols: 80, rows: 24 });

    hub.close();
  });

  it('reports views and notifies open channels when the count changes', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));

    const first = hub.terminal(SESSION);
    const firstViews: number[] = [];
    first.onViews((views) => {
      firstViews.push(views);
    });

    expect(first.views()).toBe(1);
    vi.advanceTimersByTime(0);
    expect(first.state()).toBe('open');
    expect(first.views()).toBe(2);
    expect(firstViews.at(-1)).toBe(2);

    const second = hub.terminal(SESSION);
    const secondViews: number[] = [];
    second.onViews((views) => {
      secondViews.push(views);
    });
    vi.advanceTimersByTime(0);

    expect(first.views()).toBe(3);
    expect(second.views()).toBe(3);
    expect(firstViews.at(-1)).toBe(3);
    expect(secondViews.at(-1)).toBe(3);

    second.close();
    expect(second.state()).toBe('closed');
    expect(first.views()).toBe(2);
    expect(firstViews.at(-1)).toBe(2);

    hub.close();
  });

  it('exits every open channel with the session end time', () => {
    const hub = new MockHub({ loop: false });
    const endTs = '2026-11-24T14:03:00.000Z';
    hub.inject(makeEvent('session.start', {}));

    const channel = hub.terminal(SESSION);
    const exits: TerminalExit[] = [];
    channel.onExit((exit) => {
      exits.push(exit);
    });

    vi.advanceTimersByTime(0);
    expect(channel.state()).toBe('open');

    hub.inject(makeEvent('session.end', {}, SESSION, endTs));

    expect(channel.state()).toBe('exited');
    expect(exits).toEqual([{ code: 0, at: endTs }]);

    hub.close();
  });

  it('attaches to an already ended session, replays and then exits immediately', () => {
    const hub = new MockHub({ loop: false });
    const endTs = '2026-11-24T14:03:00.000Z';
    hub.inject(makeEvent('session.start', { model: 'claude-opus-5-5' }));
    hub.inject(makeEvent('session.end', {}, SESSION, endTs));

    const channel = hub.terminal(SESSION);
    const { chunks, listener } = stringChunks();
    const exits: TerminalExit[] = [];
    channel.onOutput(listener);
    channel.onExit((exit) => {
      exits.push(exit);
    });

    vi.advanceTimersByTime(0);

    expect(channel.state()).toBe('exited');
    expect(chunks).toHaveLength(1);
    expect(chunks[0]).toContain('~/example-project $ claude');
    expect(exits).toEqual([{ code: 0, at: endTs }]);

    hub.close();
  });

  it('closes idempotently', () => {
    const hub = new MockHub({ loop: false });
    const channel = hub.terminal(SESSION);

    channel.close();
    channel.close();

    expect(channel.state()).toBe('closed');

    hub.close();
  });

  it('closes every channel and leaves no timers when the hub closes', () => {
    const hub = new MockHub({ loop: false });
    hub.inject(makeEvent('session.start', {}));
    const channel = hub.terminal(SESSION);
    vi.advanceTimersByTime(0);
    expect(channel.state()).toBe('open');

    hub.close();

    expect(channel.state()).toBe('closed');
    expect(vi.getTimerCount()).toBe(0);
  });

  it('caps the shared buffer and trims from a line start', () => {
    const hub = new MockHub({ loop: false });
    const line = 'x'.repeat(120);
    for (let index = 0; index < 800; index += 1) {
      hub.inject(makeEvent('turn.end', { last_assistant_message: line }));
    }

    const channel = hub.terminal(SESSION);
    const { chunks, listener } = stringChunks();
    channel.onOutput(listener);
    vi.advanceTimersByTime(0);

    expect(chunks).toHaveLength(1);
    const replay = chunks[0] ?? '';
    expect(replay.length).toBeGreaterThan(0);
    expect(replay.length).toBeLessThanOrEqual(OUTPUT_BUFFER_LIMIT);
    expect(replay.startsWith('x')).toBe(true);
    expect(replay.split('\r\n')[0]).toBe('x'.repeat(120));

    hub.close();
  });

  it('never puts an email, token prefix or URL in terminal output', () => {
    const hub = new MockHub({ seed: 3, loop: false });
    const chunks: string[] = [];
    const channels = new Set<string>();

    hub.subscribe((raw) => {
      const parsed = parseEvent(raw);
      if (
        parsed.ok &&
        parsed.event.kind === 'session.start' &&
        parsed.event.session !== null &&
        !channels.has(parsed.event.session)
      ) {
        const session = parsed.event.session;
        channels.add(session);
        const channel = hub.terminal(session);
        channel.onOutput((data) => {
          chunks.push(typeof data === 'string' ? data : '');
        });
      }
    });

    vi.advanceTimersByTime(300 + SCENARIO_DURATION_MS);

    expect(channels.size).toBeGreaterThanOrEqual(2);
    expect(chunks.length).toBeGreaterThan(0);
    expect(chunks.join('')).not.toMatch(FORBIDDEN_TEXT);

    hub.close();
  });
});
