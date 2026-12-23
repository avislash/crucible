import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { StrictMode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { TerminalChannel, TerminalExit, TerminalState, Unsubscribe } from '../api/client';
import { MockHub } from '../api/mock/mockHub';
import { formatClock } from '../feed/format';
import { HubProvider } from '../state/hub';
import { TerminalFactoryContext, type TerminalLike } from './terminalFactory';
import { TerminalPanel } from './TerminalPanel';
import { XtermView } from './XtermView';

const SESSION = 'cs_0123456789abcdef';
const OTHER_SESSION = 'cs_bbbbbbbbbbbbbbbb';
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

function makeEvent(
  overrides: Readonly<Record<string, unknown>>,
): Readonly<Record<string, unknown>> {
  const index = nextIndex;
  nextIndex += 1;
  return {
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(BASE_TIME + index * 1000).toISOString(),
    machine: 'laptop',
    session: SESSION,
    parent_session: null,
    harness: 'claude-code',
    kind: 'session.start',
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  };
}

class FakeChannel implements TerminalChannel {
  readonly session = SESSION;

  private currentState: TerminalState = 'open';
  private readonly outputListeners = new Set<(data: string | Uint8Array) => void>();
  private readonly stateListeners = new Set<(state: TerminalState) => void>();
  private readonly exitListeners = new Set<(exit: TerminalExit) => void>();
  private readonly viewListeners = new Set<(views: number) => void>();
  readonly writes: string[] = [];
  readonly resizes: { cols: number; rows: number }[] = [];

  state(): TerminalState {
    return this.currentState;
  }

  error(): string | null {
    return null;
  }

  onOutput(listener: (data: string | Uint8Array) => void): Unsubscribe {
    this.outputListeners.add(listener);
    return () => {
      this.outputListeners.delete(listener);
    };
  }

  onState(listener: (state: TerminalState) => void): Unsubscribe {
    this.stateListeners.add(listener);
    return () => {
      this.stateListeners.delete(listener);
    };
  }

  onExit(listener: (exit: TerminalExit) => void): Unsubscribe {
    this.exitListeners.add(listener);
    return () => {
      this.exitListeners.delete(listener);
    };
  }

  onViews(listener: (views: number) => void): Unsubscribe {
    this.viewListeners.add(listener);
    return () => {
      this.viewListeners.delete(listener);
    };
  }

  views(): number {
    return 1;
  }

  write(data: string): void {
    this.writes.push(data);
  }

  resize(cols: number, rows: number): void {
    this.resizes.push({ cols, rows });
  }

  close(): void {
    if (this.currentState === 'closed') {
      return;
    }
    this.currentState = 'closed';
    for (const listener of [...this.stateListeners]) {
      listener('closed');
    }
  }

  emitOutput(data: string): void {
    for (const listener of [...this.outputListeners]) {
      listener(data);
    }
  }

  outputListenerCount(): number {
    return this.outputListeners.size;
  }
}

class FakeTerminal implements TerminalLike {
  readonly written: (string | Uint8Array)[] = [];
  opened: HTMLElement | null = null;
  disposed = false;
  focused = false;
  fitSize: { cols: number; rows: number } | null = { cols: 80, rows: 24 };

  private dataCallback: ((data: string) => void) | null = null;

  open(el: HTMLElement): void {
    this.opened = el;
  }

  write(data: string | Uint8Array): void {
    this.written.push(data);
  }

  onData(cb: (data: string) => void): { dispose(): void } {
    this.dataCallback = cb;
    return {
      dispose: () => {
        if (this.dataCallback === cb) {
          this.dataCallback = null;
        }
      },
    };
  }

  fit(): { cols: number; rows: number } | null {
    return this.fitSize;
  }

  focus(): void {
    this.focused = true;
  }

  dispose(): void {
    this.disposed = true;
  }

  type(data: string): void {
    this.dataCallback?.(data);
  }
}

interface FakeFactory {
  readonly factory: () => TerminalLike;
  readonly terminals: FakeTerminal[];
}

function fakeFactory(): FakeFactory {
  const terminals: FakeTerminal[] = [];
  return {
    terminals,
    factory: () => {
      const terminal = new FakeTerminal();
      terminals.push(terminal);
      return terminal;
    },
  };
}

class FakeResizeObserver {
  static readonly instances: FakeResizeObserver[] = [];

  readonly observed: Element[] = [];
  disconnected = false;

  private readonly callback: ResizeObserverCallback;

  constructor(callback: ResizeObserverCallback) {
    this.callback = callback;
    FakeResizeObserver.instances.push(this);
  }

  observe(target: Element): void {
    this.observed.push(target);
  }

  unobserve(target: Element): void {
    const index = this.observed.indexOf(target);
    if (index >= 0) {
      this.observed.splice(index, 1);
    }
  }

  disconnect(): void {
    this.observed.length = 0;
    this.disconnected = true;
  }

  trigger(): void {
    this.callback([], this);
  }
}

interface PanelRender {
  readonly terminals: FakeTerminal[];
  readonly unmount: () => void;
}

function renderPanel(hub: MockHub): PanelRender {
  const fake = fakeFactory();
  const { unmount } = render(
    <TerminalFactoryContext.Provider value={fake.factory}>
      <HubProvider client={hub}>
        <TerminalPanel />
      </HubProvider>
    </TerminalFactoryContext.Provider>,
  );
  return { terminals: fake.terminals, unmount };
}

async function injectEvents(hub: MockHub, raws: readonly unknown[]): Promise<void> {
  await act(async () => {
    for (const raw of raws) {
      hub.inject(raw);
    }
    await Promise.resolve();
  });
}

async function advanceTimers(ms: number): Promise<void> {
  await act(async () => {
    vi.advanceTimersByTime(ms);
    await Promise.resolve();
  });
}

describe('XtermView', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    FakeResizeObserver.instances.length = 0;
  });

  it('refits and reports the new size when the container grows or shrinks', () => {
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);
    const channel = new FakeChannel();
    const fake = fakeFactory();

    const { unmount } = render(
      <TerminalFactoryContext.Provider value={fake.factory}>
        <XtermView channel={channel} />
      </TerminalFactoryContext.Provider>,
    );

    const terminal = fake.terminals[0];
    expect(terminal).toBeDefined();
    if (terminal === undefined) {
      unmount();
      return;
    }

    // The initial fit happens once, before any container size change.
    expect(channel.resizes).toEqual([{ cols: 80, rows: 24 }]);

    const observer = FakeResizeObserver.instances[0];
    expect(observer).toBeDefined();
    if (observer === undefined) {
      unmount();
      return;
    }
    expect(observer.observed).toHaveLength(1);
    expect(observer.observed[0]).toBe(terminal.opened);

    terminal.fitSize = { cols: 120, rows: 50 };
    act(() => {
      observer.trigger();
    });
    expect(channel.resizes).toEqual([
      { cols: 80, rows: 24 },
      { cols: 120, rows: 50 },
    ]);

    terminal.fitSize = { cols: 40, rows: 10 };
    act(() => {
      observer.trigger();
    });
    expect(channel.resizes).toEqual([
      { cols: 80, rows: 24 },
      { cols: 120, rows: 50 },
      { cols: 40, rows: 10 },
    ]);

    unmount();
    expect(observer.disconnected).toBe(true);
    expect(channel.outputListenerCount()).toBe(0);
  });

  it('opens, writes output, forwards input, fits and resizes, then disposes', () => {
    const channel = new FakeChannel();
    const fake = fakeFactory();

    const { unmount } = render(
      <TerminalFactoryContext.Provider value={fake.factory}>
        <XtermView channel={channel} />
      </TerminalFactoryContext.Provider>,
    );

    const terminal = fake.terminals[0];
    expect(terminal).toBeDefined();
    if (terminal === undefined) {
      return;
    }

    expect(terminal.opened).not.toBeNull();

    channel.emitOutput('replay');
    expect(terminal.written).toContain('replay');

    terminal.type('typed');
    expect(channel.writes).toEqual(['typed']);

    expect(channel.resizes).toEqual([{ cols: 80, rows: 24 }]);

    unmount();
    expect(terminal.disposed).toBe(true);
    expect(channel.outputListenerCount()).toBe(0);
  });

  it('ends with exactly one live subscription under StrictMode', () => {
    const channel = new FakeChannel();
    const fake = fakeFactory();

    const { unmount } = render(
      <StrictMode>
        <TerminalFactoryContext.Provider value={fake.factory}>
          <XtermView channel={channel} />
        </TerminalFactoryContext.Provider>
      </StrictMode>,
    );

    expect(channel.outputListenerCount()).toBe(1);

    unmount();
    expect(channel.outputListenerCount()).toBe(0);
  });

  it('receives queued output when it mounts after the channel opened and output arrived', () => {
    vi.useFakeTimers();
    try {
      const hub = new MockHub({ loop: false });
      hub.inject(makeEvent({ session: SESSION }));
      const channel = hub.terminal(SESSION);

      vi.advanceTimersByTime(0);
      expect(channel.state()).toBe('open');
      hub.inject(makeEvent({ session: SESSION, kind: 'prompt', data: { prompt: 'After open.' } }));

      const fake = fakeFactory();
      render(
        <TerminalFactoryContext.Provider value={fake.factory}>
          <XtermView channel={channel} />
        </TerminalFactoryContext.Provider>,
      );

      const terminal = fake.terminals[0];
      expect(terminal).toBeDefined();
      if (terminal === undefined) {
        hub.close();
        return;
      }

      const written = terminal.written
        .map((data) => (typeof data === 'string' ? data : ''))
        .join('');
      expect(written).toContain('~/example-project $ claude');
      expect(written).toContain('After open.');

      hub.close();
    } finally {
      vi.clearAllTimers();
      vi.useRealTimers();
    }
  });

  it('skips creating a terminal when the factory throws', () => {
    const channel = new FakeChannel();
    const factory = (): TerminalLike => {
      throw new Error('xterm is not available');
    };

    const { unmount } = render(
      <TerminalFactoryContext.Provider value={factory}>
        <XtermView channel={channel} />
      </TerminalFactoryContext.Provider>,
    );

    expect(channel.resizes).toEqual([]);
    expect(channel.outputListenerCount()).toBe(0);

    unmount();
  });
});

describe('TerminalPanel', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE_TIME));
    nextIndex = 0;
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('shows the empty state with no sessions', () => {
    const hub = new MockHub({ loop: false });
    renderPanel(hub);

    expect(screen.getByText('No sessions yet.')).toBeInTheDocument();

    hub.close();
  });

  it('shows a tab per injected session.start and presses the first', async () => {
    const hub = new MockHub({ loop: false });
    renderPanel(hub);

    await injectEvents(hub, [
      makeEvent({ session: SESSION }),
      makeEvent({ session: OTHER_SESSION, machine: 'spark-01' }),
    ]);

    const terminals = screen.getByRole('region', { name: 'Agent terminals' });
    const tabs = within(terminals).getAllByRole('button', { name: /^Claude Code · / });

    expect(tabs).toHaveLength(2);
    expect(tabs[0]).toHaveTextContent('Claude Code · 0123');
    expect(tabs[1]).toHaveTextContent('Claude Code · bbbb');
    expect(tabs[0]).toHaveAttribute('aria-pressed', 'true');
    expect(tabs[1]).toHaveAttribute('aria-pressed', 'false');

    hub.close();
  });

  it('labels a tab with the project folder and short session id', async () => {
    const hub = new MockHub({ loop: false });
    renderPanel(hub);

    await injectEvents(hub, [
      makeEvent({
        session: SESSION,
        data: { cwd: '/home/avi/repos/forge/crucible' },
      }),
    ]);

    const terminals = screen.getByRole('region', { name: 'Agent terminals' });
    const tab = within(terminals).getByRole('button', { name: /^crucible · 0123/ });
    expect(tab).toHaveTextContent('crucible · 0123');

    hub.close();
  });

  it('shows a closed tab and a Machines link when terminal access is off', async () => {
    const hub = new MockHub({ loop: false });
    renderPanel(hub);

    await injectEvents(hub, [makeEvent({ session: SESSION, machine: 'spark-02' })]);
    await advanceTimers(3_000);

    const terminals = screen.getByRole('region', { name: 'Agent terminals' });
    const tab = within(terminals).getByRole('button', { name: /spark-02/ });
    expect(tab).toHaveTextContent('spark-02');
    expect(
      within(terminals).getByText(/Terminal access is off for spark-02\./),
    ).toBeInTheDocument();
    expect(within(terminals).getByRole('link', { name: 'Machines' })).toHaveAttribute(
      'href',
      '#/machines',
    );
    expect(screen.queryByPlaceholderText('Message the agent…')).not.toBeInTheDocument();

    hub.close();
  });

  it('closes the old channel and attaches the new one when switching tabs', async () => {
    const hub = new MockHub({ loop: false });
    const terminalSpy = vi.spyOn(hub, 'terminal');
    renderPanel(hub);

    await injectEvents(hub, [
      makeEvent({ session: SESSION }),
      makeEvent({ session: OTHER_SESSION }),
    ]);
    await advanceTimers(0);

    const terminals = screen.getByRole('region', { name: 'Agent terminals' });
    const tabs = within(terminals).getAllByRole('button', { name: /^Claude Code · / });
    const firstTab = tabs[0];
    const secondTab = tabs[1];
    expect(firstTab).toBeDefined();
    expect(secondTab).toBeDefined();
    if (firstTab === undefined || secondTab === undefined) {
      hub.close();
      return;
    }

    expect(terminalSpy).toHaveBeenCalledTimes(1);
    const firstResult = terminalSpy.mock.results[0];
    expect(firstResult?.type).toBe('return');

    fireEvent.click(secondTab);

    expect(terminalSpy).toHaveBeenCalledTimes(2);
    expect(terminalSpy.mock.calls[1]?.[0]).toBe(OTHER_SESSION);

    if (firstResult?.type === 'return') {
      expect(firstResult.value.state()).toBe('closed');
    }

    hub.close();
  });

  it('sends input on Enter, clears it, and sends nothing when empty', async () => {
    const hub = new MockHub({ loop: false });
    const terminalSpy = vi.spyOn(hub, 'terminal');
    renderPanel(hub);

    await injectEvents(hub, [makeEvent({ session: SESSION })]);

    const input = screen.getByPlaceholderText('Message the agent…');
    expect(input).toBeDisabled();

    await advanceTimers(0);
    expect(input).toBeEnabled();

    const channelResult = terminalSpy.mock.results[0];
    expect(channelResult?.type).toBe('return');
    if (channelResult?.type !== 'return') {
      hub.close();
      return;
    }
    const channel = channelResult.value;
    const output: string[] = [];
    channel.onOutput((data) => {
      if (typeof data === 'string') {
        output.push(data);
      }
    });

    fireEvent.change(input, { target: { value: 'hello' } });
    fireEvent.keyDown(input, { key: 'Enter' });

    expect(input).toHaveValue('');
    expect(output.join('')).toContain('(mock) sent to the agent: hello');

    const count = output.length;
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(output.length).toBe(count);

    hub.close();
  });

  it('does not render a views count', async () => {
    const hub = new MockHub({ loop: false });
    renderPanel(hub);

    await injectEvents(hub, [
      makeEvent({ session: SESSION }),
      makeEvent({ session: OTHER_SESSION }),
    ]);
    await advanceTimers(0);

    const terminals = screen.getByRole('region', { name: 'Agent terminals' });
    expect(terminals).not.toHaveTextContent(/\bviews?\b/i);

    hub.close();
  });

  it('shows the ended footer, disables Resume and closes the tab', async () => {
    const hub = new MockHub({ loop: false });
    const endTs = '2026-11-24T14:03:00.000Z';
    renderPanel(hub);

    await injectEvents(hub, [makeEvent({ session: SESSION, ts: '2026-11-24T14:00:00.000Z' })]);
    await advanceTimers(0);

    await injectEvents(hub, [makeEvent({ session: SESSION, kind: 'session.end', ts: endTs })]);

    const expectedTime = formatClock(endTs).slice(0, 5);
    const terminals = screen.getByRole('region', { name: 'Agent terminals' });

    expect(within(terminals).getByText(/Session ended/)).toHaveTextContent(
      `Session ended (exit 0, ${expectedTime})`,
    );

    const resume = within(terminals).getByRole('button', { name: 'Resume' });
    expect(resume).toBeDisabled();
    expect(resume).toHaveAttribute('title', 'Not available yet');

    fireEvent.click(within(terminals).getByRole('button', { name: 'Close tab' }));

    expect(screen.getByText('No sessions yet.')).toBeInTheDocument();
    expect(within(terminals).queryByRole('button', { name: 'Resume' })).not.toBeInTheDocument();

    hub.close();
  });

  it('shows the running footer again when a session restarts with the same id', async () => {
    const hub = new MockHub({ loop: false });
    const endTs = '2026-11-24T14:03:00.000Z';
    renderPanel(hub);

    await injectEvents(hub, [makeEvent({ session: SESSION, ts: '2026-11-24T14:00:00.000Z' })]);
    await advanceTimers(0);

    await injectEvents(hub, [makeEvent({ session: SESSION, kind: 'session.end', ts: endTs })]);
    expect(screen.getByText(/Session ended/)).toBeInTheDocument();

    await injectEvents(hub, [
      makeEvent({
        session: SESSION,
        kind: 'session.start',
        ts: '2026-11-24T14:05:00.000Z',
        data: { model: 'claude-opus-5-5' },
      }),
    ]);
    await advanceTimers(0);

    expect(screen.queryByText(/Session ended/)).not.toBeInTheDocument();
    const input = screen.getByPlaceholderText('Message the agent…');
    expect(input).toBeEnabled();

    hub.close();
  });

  it('keeps the new-session chip disabled', () => {
    const hub = new MockHub({ loop: false });
    renderPanel(hub);

    const button = screen.getByRole('button', { name: '+ New ▾' });
    expect(button).toBeDisabled();
    expect(button).toHaveAttribute('title', 'Not available yet');

    hub.close();
  });
});
