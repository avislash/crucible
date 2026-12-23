/// <reference types="node" />
import { readFileSync } from 'node:fs';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  HubClient,
  HubStatus,
  TerminalChannel,
  TerminalExit,
  TerminalState,
  Unsubscribe,
} from '../api/client';
import { App } from '../App';
import { HubProvider } from '../state/hub';
import { TerminalFactoryContext, type TerminalLike } from '../terminal/terminalFactory';
import { setMediaQueryMatches } from '../test/setup';
import panelStyles from '../components/Panel.module.css';
import terminalStyles from '../terminal/TerminalPanel.module.css';
import xtermStyles from '../terminal/XtermView.module.css';
import { BottomNav } from './BottomNav';
import { DesktopShell } from './DesktopShell';
import desktopStyles from './DesktopShell.module.css';
import { PhoneShell } from './PhoneShell';

function readCss(relativePath: string): string {
  return readFileSync(new URL(relativePath, import.meta.url), 'utf8');
}

const desktopCss = readCss('./DesktopShell.module.css');
const panelCss = readCss('../components/Panel.module.css');
const terminalCss = readCss('../terminal/TerminalPanel.module.css');
const xtermCss = readCss('../terminal/XtermView.module.css');

const PHONE_QUERY = '(max-width: 767.98px)';
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
let nextEventIndex = 0;

function makeEvent(
  overrides: Readonly<Record<string, unknown>>,
): Readonly<Record<string, unknown>> {
  const index = nextEventIndex % ID_CHARS.length;
  nextEventIndex += 1;
  return {
    v: 1,
    id: `evt_01JD6R2V5Q8Z4N7K3M9X2B1C0${ID_CHARS[index] ?? '0'}`,
    ts: new Date().toISOString(),
    machine: 'laptop',
    session: 'cs_0123456789abcdef',
    parent_session: null,
    harness: 'claude-code',
    kind: 'session.start',
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  };
}

class StubChannel implements TerminalChannel {
  readonly session: string;

  private currentState: TerminalState = 'open';
  private readonly outputListeners = new Set<(data: string | Uint8Array) => void>();
  private readonly stateListeners = new Set<(state: TerminalState) => void>();
  private readonly exitListeners = new Set<(exit: TerminalExit) => void>();
  private readonly viewListeners = new Set<(views: number) => void>();
  readonly writes: string[] = [];
  readonly sizes: { cols: number; rows: number }[] = [];

  constructor(session: string) {
    this.session = session;
  }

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
    this.sizes.push({ cols, rows });
  }

  close(): void {
    this.currentState = 'closed';
  }
}

class TestClient implements HubClient {
  readonly name = 'test';
  private readonly statusValue: HubStatus = 'live';
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly statusListeners = new Set<(status: HubStatus) => void>();
  private readonly backfill: readonly unknown[];

  constructor(backfill: readonly unknown[] = []) {
    this.backfill = backfill;
  }

  status(): HubStatus {
    return this.statusValue;
  }

  onStatus(listener: (status: HubStatus) => void): Unsubscribe {
    this.statusListeners.add(listener);
    return () => {
      this.statusListeners.delete(listener);
    };
  }

  recent(limit: number): Promise<readonly unknown[]> {
    return Promise.resolve(this.backfill.slice(-Math.max(0, Math.floor(limit))));
  }

  subscribe(listener: (raw: unknown) => void): Unsubscribe {
    this.eventListeners.add(listener);
    return () => {
      this.eventListeners.delete(listener);
    };
  }

  terminal(session: string): TerminalChannel {
    return new StubChannel(session);
  }

  setMachineTerminalAllowed(): Promise<void> {
    return Promise.resolve();
  }

  terminals(): Promise<never[]> {
    return Promise.resolve([]);
  }

  decide(): Promise<void> {
    return Promise.resolve();
  }

  reconnect(): void {
    // The test client is always live.
  }

  catchingUp(): boolean {
    return false;
  }

  onCatchingUp(): Unsubscribe {
    return () => {
      // The test client never catches up.
    };
  }

  authRequired(): boolean {
    return false;
  }

  onAuthRequired(): Unsubscribe {
    return () => {
      // The test client is always signed in.
    };
  }

  me(): Promise<{ username: string }> {
    return Promise.resolve({ username: 'admin' });
  }

  login(): Promise<void> {
    return Promise.resolve();
  }

  logout(): Promise<void> {
    return Promise.resolve();
  }

  pairRequests(): Promise<never[]> {
    return Promise.resolve([]);
  }

  approvePair(): Promise<void> {
    return Promise.resolve();
  }

  denyPair(): Promise<void> {
    return Promise.resolve();
  }

  machines(): Promise<never[]> {
    return Promise.resolve([]);
  }

  revokeMachine(): Promise<void> {
    return Promise.resolve();
  }

  removeMachine(): Promise<void> {
    return Promise.resolve();
  }

  close(): void {
    this.eventListeners.clear();
    this.statusListeners.clear();
  }

  emit(raw: unknown): void {
    for (const listener of [...this.eventListeners]) {
      listener(raw);
    }
  }
}

async function emitAll(client: TestClient, raws: readonly unknown[]): Promise<void> {
  await act(async () => {
    for (const raw of raws) {
      client.emit(raw);
    }
    await Promise.resolve();
  });
}

function ruleDeclarations(css: string, selector: string): Readonly<Record<string, string>> {
  const match = new RegExp(`\\.${selector}\\s*\\{([^}]*)\\}`).exec(css);
  if (match === null) {
    throw new Error(`Missing .${selector} rule`);
  }
  const body = (match[1] ?? '').replace(/\/\*[\s\S]*?\*\//g, '');
  const declarations: Record<string, string> = {};
  for (const part of body.split(';')) {
    const separator = part.indexOf(':');
    if (separator === -1) {
      continue;
    }
    declarations[part.slice(0, separator).trim()] = part.slice(separator + 1).trim();
  }
  return declarations;
}

const terminalFactory = (): TerminalLike => {
  throw new Error('xterm is disabled in layout tests');
};

function renderDesktopShell(client: TestClient): ReturnType<typeof render> {
  return render(
    <TerminalFactoryContext.Provider value={terminalFactory}>
      <HubProvider client={client}>
        <DesktopShell />
      </HubProvider>
    </TerminalFactoryContext.Provider>,
  );
}

describe('shell selection', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders the desktop shell when the phone media query does not match', () => {
    setMediaQueryMatches(PHONE_QUERY, false);
    const { unmount } = render(<App />);

    expect(screen.getByRole('region', { name: 'Hardware' })).toBeInTheDocument();
    expect(screen.getByRole('region', { name: 'Live map' })).toBeInTheDocument();
    expect(screen.getByRole('region', { name: 'Inspector and command feed' })).toBeInTheDocument();
    expect(screen.getByRole('region', { name: 'Agent terminals' })).toBeInTheDocument();

    unmount();
  });

  it('renders the phone shell when the phone media query matches', () => {
    setMediaQueryMatches(PHONE_QUERY, true);
    const { unmount } = render(<App />);

    expect(screen.getByRole('navigation', { name: 'Main' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'crucible' })).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: 'Hardware' })).not.toBeInTheDocument();

    unmount();
  });
});

describe('desktop shell', () => {
  it('grows the terminals panel to fill the window with a 400px minimum', () => {
    const client = new TestClient();
    const { unmount } = renderDesktopShell(client);

    const fillClass = panelStyles.fill ?? '';
    const slotClass = desktopStyles.terminalsSlot ?? '';
    expect(fillClass).not.toBe('');
    expect(slotClass).not.toBe('');

    const terminals = screen.getByRole('region', { name: 'Agent terminals' });
    expect(terminals.style.minHeight).toBe('400px');
    expect(terminals.style.height).toBe('');
    expect(terminals.className).toContain(fillClass);

    const slot = terminals.parentElement;
    expect(slot).not.toBeNull();
    expect(slot?.className).toContain(slotClass);

    const fixedPanels = [
      screen.getByRole('region', { name: 'Hardware' }),
      screen.getByRole('region', { name: 'Live map' }),
      screen.getByRole('region', { name: 'Inspector and command feed' }),
    ];
    for (const panel of fixedPanels) {
      expect(panel.style.height).toBe('540px');
      expect(panel.className).not.toContain(fillClass);
    }

    unmount();
  });

  it('keeps the terminal size chain independent of xterm content', async () => {
    const client = new TestClient();
    const { unmount } = renderDesktopShell(client);

    await emitAll(client, [makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' })]);

    const terminals = screen.getByRole('region', { name: 'Agent terminals' });
    expect(terminals.style.minHeight).toBe('400px');
    expect(terminals.className).toContain(panelStyles.fill ?? '');

    const slot = terminals.parentElement;
    expect(slot).not.toBeNull();
    expect(slot?.className).toContain(desktopStyles.terminalsSlot ?? '');

    const panelBody = terminals.lastElementChild;
    expect(panelBody).not.toBeNull();
    expect(panelBody?.className).toContain(panelStyles.body ?? '');

    const terminalBody = panelBody?.firstElementChild;
    expect(terminalBody).not.toBeNull();
    expect(terminalBody?.className).toContain(terminalStyles.body ?? '');

    const terminalArea = terminalBody?.firstElementChild;
    expect(terminalArea).not.toBeNull();
    expect(terminalArea?.className).toContain(terminalStyles.terminalArea ?? '');

    const xtermContainer = terminalArea?.firstElementChild;
    expect(xtermContainer).not.toBeNull();
    expect(xtermContainer?.className).toContain(xtermStyles.container ?? '');

    unmount();
  });

  it('declares a clipped zero-basis flex chain from the page to the xterm container', () => {
    const page = ruleDeclarations(desktopCss, 'page');
    expect(page['min-height']).toBe('100vh');

    const slot = ruleDeclarations(desktopCss, 'terminalsSlot');
    expect(slot['--terminals-min-height']).toBe('400px');
    expect(slot.flex).toBe('1 1 0');
    expect(slot['min-height']).toBe('var(--terminals-min-height)');
    expect(slot.overflow).toBe('hidden');

    const fill = ruleDeclarations(panelCss, 'fill');
    expect(fill.flex).toBe('1 1 0');
    expect(fill['min-height']).toBe('0');

    const panelBody = ruleDeclarations(panelCss, 'body');
    expect(panelBody['flex-direction']).toBe('column');
    expect(panelBody.flex).toBe('1 1 0');
    expect(panelBody['min-height']).toBe('0');

    const terminalBody = ruleDeclarations(terminalCss, 'body');
    expect(terminalBody['flex-direction']).toBe('column');
    expect(terminalBody.flex).toBe('1 1 0');
    expect(terminalBody['min-height']).toBe('0');

    const terminalArea = ruleDeclarations(terminalCss, 'terminalArea');
    expect(terminalArea.position).toBe('relative');
    expect(terminalArea.flex).toBe('1 1 0');
    expect(terminalArea['min-height']).toBe('0');
    expect(terminalArea.overflow).toBe('hidden');

    const xtermContainer = ruleDeclarations(xtermCss, 'container');
    expect(xtermContainer.position).toBe('absolute');
    expect(xtermContainer.inset).toBe('0');
    expect(xtermContainer.overflow).toBe('hidden');
  });

  it('updates the Agents stat after session.start events', async () => {
    const client = new TestClient();
    renderDesktopShell(client);

    expect(screen.getByText('0 active')).toBeInTheDocument();

    await emitAll(client, [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' }),
      makeEvent({ session: 'cs_bbbbbbbbbbbbbbbb', machine: 'spark-01' }),
    ]);

    await waitFor(() => {
      expect(screen.getByText('2 active')).toBeInTheDocument();
    });
  });

  it('switches the pressed terminal tab', async () => {
    const client = new TestClient();
    renderDesktopShell(client);

    await emitAll(client, [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' }),
      makeEvent({ session: 'cs_bbbbbbbbbbbbbbbb', machine: 'spark-01' }),
    ]);

    const terminals = screen.getByRole('region', { name: 'Agent terminals' });
    await waitFor(() => {
      expect(within(terminals).getAllByRole('button', { name: /^Claude Code · / })).toHaveLength(2);
    });

    const tabs = within(terminals).getAllByRole('button', { name: /^Claude Code · / });
    const first = tabs[0];
    const second = tabs[1];
    expect(first).toBeDefined();
    expect(second).toBeDefined();
    if (first === undefined || second === undefined) {
      return;
    }

    expect(first).toHaveTextContent('Claude Code · aaaa');
    expect(second).toHaveTextContent('Claude Code · bbbb');
    expect(first).toHaveAttribute('aria-pressed', 'true');
    expect(second).toHaveAttribute('aria-pressed', 'false');

    await userEvent.click(second);

    expect(first).toHaveAttribute('aria-pressed', 'false');
    expect(second).toHaveAttribute('aria-pressed', 'true');
  });

  it('shows the feed empty state and then rows after tool events', async () => {
    const client = new TestClient();
    renderDesktopShell(client);

    expect(screen.getByText('Commands appear here as agents run them.')).toBeInTheDocument();

    await emitAll(client, [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 'toolu_layout_1',
          prompt_id: 'prompt_layout_1',
        },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.end',
        target: 'Bash',
        data: {
          tool: 'Bash',
          tool_use_id: 'toolu_layout_1',
          duration_ms: 1400,
          prompt_id: 'prompt_layout_1',
        },
      }),
    ]);

    await waitFor(() => {
      expect(screen.getByText('go test ./...')).toBeInTheDocument();
    });
    expect(screen.getByText('all agents · last 1')).toBeInTheDocument();
  });

  it('shows the empty map and terminal messages with no sessions', () => {
    const client = new TestClient();
    renderDesktopShell(client);

    expect(screen.getByText('No agents running yet')).toBeInTheDocument();
    expect(screen.getByText('No sessions yet.')).toBeInTheDocument();
  });

  it('picking an agent switches to the inspector pane and shows its title', async () => {
    const client = new TestClient();
    const { container } = renderDesktopShell(client);

    await emitAll(client, [makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' })]);

    const map = screen.getByRole('region', { name: 'Live map' });
    await waitFor(() => {
      expect(
        within(map).getByRole('button', { name: /Claude Code · aaaa agent/ }),
      ).toBeInTheDocument();
    });
    await userEvent.click(within(map).getByRole('button', { name: /Claude Code · aaaa agent/ }));

    const inspector = screen.getByRole('region', { name: 'Inspector and command feed' });
    expect(within(inspector).getByText('Agent · Claude Code · laptop')).toBeInTheDocument();

    const focus = container.querySelector(`.${desktopStyles.focusTitle}`);
    expect(focus).not.toBeNull();
    expect(focus).toHaveTextContent('Claude Code · aaaa');
  });

  it('clears focus from the map header and returns to the command feed', async () => {
    const client = new TestClient();
    renderDesktopShell(client);

    await emitAll(client, [makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' })]);

    const map = screen.getByRole('region', { name: 'Live map' });
    await waitFor(() => {
      expect(
        within(map).getByRole('button', { name: /Claude Code · aaaa agent/ }),
      ).toBeInTheDocument();
    });
    await userEvent.click(within(map).getByRole('button', { name: /Claude Code · aaaa agent/ }));

    const clear = screen.getByRole('button', { name: 'Clear focus: Claude Code · aaaa' });
    expect(clear).toHaveTextContent('✕');
    await userEvent.click(clear);

    expect(
      screen.queryByRole('button', { name: 'Clear focus: Claude Code · aaaa' }),
    ).not.toBeInTheDocument();
    expect(screen.getByText('all agents · last 0')).toBeInTheDocument();
  });

  it('goes back on Escape from the map and feed, but not while typing', async () => {
    const client = new TestClient();
    renderDesktopShell(client);

    await emitAll(client, [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'toolu_escape_1' },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'toolu_escape_1' },
      }),
    ]);

    const map = screen.getByRole('region', { name: 'Live map' });
    const shell = await within(map).findByRole('button', {
      name: /Shell \(Claude Code · aaaa\)/,
    });
    await userEvent.click(shell);
    expect(
      screen.getByRole('button', { name: 'Clear focus: Shell (Claude Code · aaaa)' }),
    ).toBeInTheDocument();

    fireEvent.keyDown(shell, { key: 'Escape' });
    expect(screen.queryByRole('button', { name: /Clear focus/ })).not.toBeInTheDocument();

    await userEvent.click(shell);
    await userEvent.click(screen.getByRole('button', { name: 'Command feed' }));
    const input = screen.getByPlaceholderText('Message the agent…');
    input.focus();
    fireEvent.keyDown(input, { key: 'Escape' });
    expect(screen.getByRole('button', { name: /Clear focus/ })).toBeInTheDocument();

    const chip = screen.getByRole('button', { name: 'Failures · Shell' });
    chip.focus();
    fireEvent.keyDown(chip, { key: 'Escape' });
    expect(screen.queryByRole('button', { name: /Clear focus/ })).not.toBeInTheDocument();
  });

  it('returns to the command feed after a manual inspector view is cleared', async () => {
    const client = new TestClient();
    renderDesktopShell(client);

    await emitAll(client, [makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' })]);

    await userEvent.click(screen.getByRole('button', { name: 'Inspector' }));
    expect(screen.getByText(/Click an agent, a station or the hub band/)).toBeInTheDocument();

    const map = screen.getByRole('region', { name: 'Live map' });
    await waitFor(() => {
      expect(
        within(map).getByRole('button', { name: /Claude Code · aaaa agent/ }),
      ).toBeInTheDocument();
    });
    await userEvent.click(within(map).getByRole('button', { name: /Claude Code · aaaa agent/ }));
    await userEvent.click(screen.getByRole('button', { name: 'Clear focus: Claude Code · aaaa' }));

    expect(screen.getByText('all agents · last 0')).toBeInTheDocument();
    expect(screen.queryByText(/Click an agent, a station or the hub band/)).not.toBeInTheDocument();
  });

  it('filters the command feed to a selected station', async () => {
    const client = new TestClient();
    renderDesktopShell(client);

    await emitAll(client, [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 'toolu_layout_2',
          prompt_id: 'prompt_layout_2',
        },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.end',
        target: 'Bash',
        data: {
          tool: 'Bash',
          tool_use_id: 'toolu_layout_2',
          duration_ms: 1400,
          prompt_id: 'prompt_layout_2',
        },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.start',
        target: 'Read',
        data: {
          tool: 'Read',
          input: { file_path: 'web/src/App.tsx' },
          tool_use_id: 'toolu_layout_3',
          prompt_id: 'prompt_layout_3',
        },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.end',
        target: 'Read',
        data: {
          tool: 'Read',
          tool_use_id: 'toolu_layout_3',
          duration_ms: 90,
          prompt_id: 'prompt_layout_3',
        },
      }),
    ]);

    const map = screen.getByRole('region', { name: 'Live map' });
    await waitFor(() => {
      expect(
        within(map).getByRole('button', { name: /Shell \(Claude Code · aaaa\)/ }),
      ).toBeInTheDocument();
    });
    await userEvent.click(
      within(map).getByRole('button', { name: /Shell \(Claude Code · aaaa\)/ }),
    );
    await userEvent.click(screen.getByRole('button', { name: 'Command feed' }));

    expect(screen.getByRole('button', { name: 'Node: Shell' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Session: Claude Code · aaaa' })).toBeInTheDocument();
    expect(screen.getByText('go test ./...')).toBeInTheDocument();
    expect(screen.queryByText('Read web/src/App.tsx')).not.toBeInTheDocument();
  });

  it('draws the back button arrow as an SVG icon with the same accessible name', async () => {
    const client = new TestClient();
    renderDesktopShell(client);
    await emitAll(client, [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'toolu_back_1' },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'toolu_back_1' },
      }),
    ]);

    const map = screen.getByRole('region', { name: 'Live map' });
    const shell = await within(map).findByRole('button', {
      name: /Shell \(Claude Code · aaaa\)/,
    });
    await userEvent.click(shell);
    await userEvent.click(screen.getByRole('button', { name: 'Command feed' }));

    const back = screen.getByRole('button', { name: /^Back to / });
    expect(back.querySelector('svg')).not.toBeNull();
    expect(back).not.toHaveTextContent('←');
  });

  it('uses the same folder label for focus chip, inspector title, breadcrumb and feed rows', async () => {
    const client = new TestClient();
    const { container } = renderDesktopShell(client);
    await emitAll(client, [
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        data: { cwd: '/work/crucible' },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 'toolu_label_1',
        },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'toolu_label_1', duration_ms: 1200 },
      }),
    ]);

    const map = screen.getByRole('region', { name: 'Live map' });
    const shell = await within(map).findByRole('button', {
      name: /Shell \(crucible · aaaa\)/,
    });
    await userEvent.click(shell);
    await userEvent.click(screen.getByRole('button', { name: 'Command feed' }));

    const inspector = screen.getByRole('region', { name: 'Inspector and command feed' });
    expect(
      within(inspector).getByRole('button', { name: 'Session: crucible · aaaa' }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('button', { name: 'Clear focus: Shell (crucible · aaaa)' }),
    ).toBeInTheDocument();
    const focus = container.querySelector(`.${desktopStyles.focusTitle}`);
    expect(focus).toHaveTextContent('Shell (crucible · aaaa)');

    const row = screen.getByText('go test ./...').closest('li');
    expect(row).not.toBeNull();
    if (row !== null) {
      expect(within(row).getByText('crucible · aaaa')).toBeInTheDocument();
    }
  });

  it('shows a +N more chip when more than three root agents are active', async () => {
    const client = new TestClient();
    renderDesktopShell(client);

    await emitAll(client, [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa' }),
      makeEvent({ session: 'cs_bbbbbbbbbbbbbbbb' }),
      makeEvent({ session: 'cs_cccccccccccccccc' }),
      makeEvent({ session: 'cs_dddddddddddddddd' }),
    ]);

    await waitFor(() => {
      expect(screen.getByText('+1 more')).toBeInTheDocument();
    });
  });

  it('pins a hidden session onto the map and unpins it', async () => {
    localStorage.clear();
    const client = new TestClient();
    renderDesktopShell(client);
    const baseNow = Date.now();
    const at = (offsetMs: number): string => new Date(baseNow + offsetMs).toISOString();

    await emitAll(client, [
      makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', ts: at(-4000) }),
      makeEvent({ session: 'cs_bbbbbbbbbbbbbbbb', ts: at(-3000) }),
      makeEvent({ session: 'cs_cccccccccccccccc', ts: at(-2000) }),
      makeEvent({ session: 'cs_dddddddddddddddd', ts: at(-1000) }),
    ]);

    const map = screen.getByRole('region', { name: 'Live map' });
    await waitFor(() => {
      expect(within(map).getByRole('button', { name: '+1 more' })).toBeInTheDocument();
    });

    await userEvent.click(within(map).getByRole('button', { name: '+1 more' }));
    const dialog = screen.getByRole('dialog', { name: 'Hidden agents' });
    expect(within(dialog).getByText('Claude Code · aaaa')).toBeInTheDocument();
    expect(within(dialog).getByText(/laptop/)).toBeInTheDocument();
    expect(
      within(map).queryByRole('button', { name: /Claude Code · aaaa agent/ }),
    ).not.toBeInTheDocument();

    await userEvent.click(within(dialog).getByRole('button', { name: 'Pin Claude Code · aaaa' }));

    expect(
      await within(dialog).findByRole('button', { name: 'Unpin Claude Code · aaaa' }),
    ).toBeInTheDocument();
    expect(within(dialog).getByText('Claude Code · bbbb')).toBeInTheDocument();
    expect(
      within(map).getByRole('button', { name: /Claude Code · aaaa agent/ }),
    ).toBeInTheDocument();
    expect(
      within(map).queryByRole('button', { name: /Claude Code · bbbb agent/ }),
    ).not.toBeInTheDocument();
    expect(localStorage.getItem('crucible.pinnedAgents.v1')).toContain('cs_aaaaaaaaaaaaaaaa');

    await userEvent.click(within(dialog).getByRole('button', { name: 'Unpin Claude Code · aaaa' }));

    expect(
      await within(dialog).findByRole('button', { name: 'Pin Claude Code · aaaa' }),
    ).toBeInTheDocument();
    expect(
      within(map).queryByRole('button', { name: /Claude Code · aaaa agent/ }),
    ).not.toBeInTheDocument();
    localStorage.clear();
  });

  it('filters failed calls, opens one in the inspector and clears failures persistently', async () => {
    localStorage.clear();
    const client = new TestClient();
    const failureEvents = [
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'session.start',
        ts: new Date().toISOString(),
        data: { model: 'claude-opus-5-5' },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.start',
        target: 'Bash',
        ts: new Date().toISOString(),
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 'toolu_fail_1',
        },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        machine: 'laptop',
        kind: 'tool.end',
        target: 'Bash',
        ts: new Date(Date.now() + 1).toISOString(),
        data: {
          tool: 'Bash',
          tool_use_id: 'toolu_fail_1',
          error: 'exit status 1',
        },
      }),
    ];
    const view = renderDesktopShell(client);
    await emitAll(client, failureEvents);

    const badge = await screen.findByRole('button', { name: '1 failure on Shell' });
    await userEvent.click(badge);

    expect(screen.getByRole('button', { name: /Failures · Shell/ })).toBeInTheDocument();
    const popover = screen.getByRole('dialog', { name: 'Failures on Shell' });
    await userEvent.click(within(popover).getByRole('button', { name: 'Hide' }));

    await waitFor(() => {
      expect(screen.queryByRole('button', { name: '1 failure on Shell' })).not.toBeInTheDocument();
    });
    expect(screen.getByRole('button', { name: /Failures · Shell/ })).toBeInTheDocument();
    const hiddenButton = screen.getByRole('button', { name: 'Show 1 hidden failures' });
    await userEvent.click(hiddenButton);

    const failedRow = await screen.findByRole('button', { name: /go test \.\/\.\.\., failed/ });
    await userEvent.click(failedRow);
    expect(screen.getByText('Input')).toBeInTheDocument();
    expect(screen.getByText('Output')).toBeInTheDocument();
    expect(
      within(screen.getByRole('region', { name: 'Input' })).getByText(/go test \.\/\.\.\./),
    ).toBeInTheDocument();
    expect(
      within(screen.getByRole('region', { name: 'Output' })).getByText(/exit status 1/),
    ).toBeInTheDocument();

    view.unmount();
    const secondClient = new TestClient();
    renderDesktopShell(secondClient);
    await emitAll(secondClient, failureEvents);
    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'Shell (Claude Code · aaaa), 1 command' }),
      ).toBeInTheDocument();
    });
    expect(screen.queryByRole('button', { name: /failure on Shell/ })).not.toBeInTheDocument();
    localStorage.clear();
  });
});

describe('header chips', () => {
  const BASE_TIME = new Date(2026, 11, 15, 14, 0, 0).getTime();

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE_TIME));
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    localStorage.clear();
  });

  it('computes agents, live tok/s, tokens today, MCP calls and client tooltip', async () => {
    const client = new TestClient();
    renderDesktopShell(client);
    const tsAt = (offsetMs: number): string => new Date(BASE_TIME + offsetMs).toISOString();

    await emitAll(client, [
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'session.start',
        ts: tsAt(-10 * 60_000),
        data: { model: 'claude-opus-5-5' },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'model.response',
        ts: tsAt(-5000),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 50,
          cache_write: 20,
          cache_read: 30,
          tokens_per_s: 40,
          context_tokens: 1000,
          context_window: 200000,
        },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'tool.start',
        ts: tsAt(-4000),
        target: 'mcp__github__issue',
        data: { tool: 'mcp__github__issue', tool_use_id: 'm1' },
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'tool.start',
        ts: tsAt(-3000),
        target: 'mcp__search__query',
        data: { tool: 'mcp__search__query', tool_use_id: 'm2' },
      }),
      makeEvent({
        session: 'cs_bbbbbbbbbbbbbbbb',
        kind: 'session.start',
        ts: tsAt(-15 * 60_000),
        data: {},
      }),
      makeEvent({
        session: 'cs_bbbbbbbbbbbbbbbb',
        kind: 'session.end',
        ts: tsAt(-30_000),
        data: {},
      }),
      makeEvent({
        session: 'cs_cccccccccccccccc',
        kind: 'session.start',
        ts: tsAt(-40 * 60_000),
        data: {},
      }),
      makeEvent({
        session: 'cs_dddddddddddddddd',
        kind: 'session.start',
        ts: tsAt(-5 * 60_000),
        data: {},
      }),
      makeEvent({
        session: 'cs_dddddddddddddddd',
        kind: 'model.response',
        ts: tsAt(-20_000),
        data: { provider: 'anthropic', class: 'turn', tokens_per_s: 120 },
      }),
      makeEvent({
        session: 'cs_eeeeeeeeeeeeeeee',
        kind: 'session.start',
        ts: tsAt(-2 * 60_000),
        data: {},
      }),
      makeEvent({
        session: 'cs_eeeeeeeeeeeeeeee',
        kind: 'model.response',
        ts: tsAt(-5000),
        data: {
          provider: 'deepseek',
          class: 'turn',
          tokens_in: 10,
          tokens_out: 5,
          tokens_per_s: 20,
        },
      }),
      makeEvent({
        session: 'cs_eeeeeeeeeeeeeeee',
        kind: 'model.request',
        ts: tsAt(-1000),
        data: { provider: 'deepseek', class: 'turn' },
      }),
      makeEvent({
        session: 'cs_eeeeeeeeeeeeeeee',
        kind: 'model.response',
        ts: tsAt(-24 * 60 * 60_000),
        data: {
          provider: 'deepseek',
          class: 'turn',
          tokens_in: 999,
          tokens_out: 1,
        },
      }),
    ]);

    expect(screen.getByText('3 active')).toBeInTheDocument();
    expect(screen.getByText('60 tok/s')).toBeInTheDocument();
    expect(screen.getByText('Tokens today').parentElement).toHaveTextContent(
      'Tokens today165 · 50 cached',
    );
    expect(screen.getByText('MCP calls').parentElement).toHaveTextContent('MCP calls2');
    expect(screen.getByTitle('not reported yet')).toBeInTheDocument();
    expect(screen.getByTitle(/^Tokens today since page load/)).toBeInTheDocument();
    expect(screen.getByTitle('MCP calls since page load')).toBeInTheDocument();
  });

  it('counts a hosted hook and gateway session once in the Agents header', async () => {
    const client = new TestClient();
    renderDesktopShell(client);
    const tsAt = (offsetMs: number): string => new Date(BASE_TIME + offsetMs).toISOString();
    const hookSession = 'cs_579c7c71a0beef01';
    const gatewaySession = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const claudeSession = 'c356162f-d0e1-4f6a-9b2c-123456789abc';

    await emitAll(client, [
      makeEvent({
        session: hookSession,
        kind: 'session.start',
        ts: tsAt(-2_000),
        data: {
          claude_session_id: claudeSession,
          cwd: '/home/avi/repos/forge/crucible',
          model: 'claude-opus-5-5',
        },
      }),
      makeEvent({
        session: gatewaySession,
        kind: 'model.response',
        source: 'gateway',
        ts: tsAt(-1_000),
        data: {
          claude_session_id: claudeSession,
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          context_tokens: 780076,
          context_window: 1000000,
          tokens_per_s: 55,
        },
      }),
    ]);

    expect(screen.getByText('1 active')).toBeInTheDocument();
  });

  it('splits gateway model.response tokens into work and cached, excluding yesterday', async () => {
    const client = new TestClient();
    renderDesktopShell(client);
    const tsAt = (offsetMs: number): string => new Date(BASE_TIME + offsetMs).toISOString();
    const gatewayData = {
      provider: 'anthropic',
      model: 'claude-opus-5-5',
      model_family: 'opus',
      class: 'turn',
      context_tokens: 50_000,
      context_window: 200_000,
      input_tokens: 1_800_000,
      output_tokens: 600_000,
      cache_read_input_tokens: 730_000_000,
      cache_creation_input_tokens: 1_000_000,
      ttft_ms: 640,
      tokens_per_s: 55.2,
    };

    await emitAll(client, [
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'model.response',
        ts: tsAt(-5_000),
        data: gatewayData,
      }),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'model.response',
        ts: tsAt(-24 * 60 * 60_000),
        data: {
          ...gatewayData,
          input_tokens: 9_999_999,
          output_tokens: 9_999_999,
          cache_read_input_tokens: 9_999_999,
          cache_creation_input_tokens: 9_999_999,
        },
      }),
    ]);

    const chip = screen.getByText('Tokens today').parentElement;
    expect(chip).toHaveTextContent('Tokens today2.4M · 731M cached');
    expect(chip).toHaveAttribute('title', expect.stringContaining('since page load'));
    const title = chip?.getAttribute('title') ?? '';
    expect(title).toContain('input 1800000');
    expect(title).toContain('output 600000');
    expect(title).toContain('cache write 1000000');
    expect(title).toContain('cache read 730000000');
  });

  it('lists all four token counts in the tooltip', async () => {
    const client = new TestClient();
    renderDesktopShell(client);
    const tsAt = (offsetMs: number): string => new Date(BASE_TIME + offsetMs).toISOString();

    await emitAll(client, [
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'model.response',
        ts: tsAt(-5_000),
        data: {
          provider: 'anthropic',
          class: 'turn',
          input_tokens: 1200,
          output_tokens: 150,
          cache_read_input_tokens: 3000,
          cache_creation_input_tokens: 400,
        },
      }),
    ]);

    const title = screen.getByText('Tokens today').parentElement?.getAttribute('title') ?? '';
    expect(title).toContain('Tokens today since page load');
    expect(title).toContain('input 1200');
    expect(title).toContain('output 150');
    expect(title).toContain('cache write 400');
    expect(title).toContain('cache read 3000');
  });

  it('adds unrecorded calls today to the Tokens today tooltip', async () => {
    const client = new TestClient();
    renderDesktopShell(client);
    const tsAt = (offsetMs: number): string => new Date(BASE_TIME + offsetMs).toISOString();

    await emitAll(client, [
      makeEvent({
        session: null,
        kind: 'gap',
        source: 'gateway',
        machine: 'laptop|unknown',
        ts: tsAt(-5000),
        data: {
          reason: 'unrecorded',
          cause: 'missing_token',
          model: 'claude-opus-5-5',
          class: 'turn',
          claude_session_id: 'c356162f-d0e1-4f6a-9b2c-123456789abc',
          request_bytes: 12345,
          count: 50,
        },
      }),
      makeEvent({
        session: null,
        kind: 'gap',
        source: 'gateway',
        machine: 'laptop|unknown',
        ts: tsAt(-24 * 60 * 60_000),
        data: { reason: 'unrecorded', cause: 'invalid_token', count: 7 },
      }),
    ]);

    const chip = screen.getByText('Tokens today').parentElement;
    const title = chip?.getAttribute('title') ?? '';
    expect(title).toContain('Tokens today since page load');
    expect(title).toContain('(+50 not recorded)');
    expect(title).not.toContain('57');
    expect(chip).not.toHaveTextContent('not recorded');
  });

  it('shows only the work number when there are no cached tokens', async () => {
    const client = new TestClient();
    renderDesktopShell(client);
    const tsAt = (offsetMs: number): string => new Date(BASE_TIME + offsetMs).toISOString();

    await emitAll(client, [
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'model.response',
        ts: tsAt(-5_000),
        data: {
          provider: 'deepseek',
          class: 'turn',
          tokens_in: 120,
          tokens_out: 45,
        },
      }),
    ]);

    const chip = screen.getByText('Tokens today').parentElement;
    expect(chip).toHaveTextContent('Tokens today165');
    expect(chip).not.toHaveTextContent('cached');
  });
});

describe('phone shell', () => {
  afterEach(() => {
    window.location.hash = '';
  });

  it('sets aria-current on the nav item matching the hash', async () => {
    window.location.hash = '#/approvals';
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <PhoneShell />
      </HubProvider>,
    );

    expect(screen.getByRole('link', { name: 'Approvals' })).toHaveAttribute('aria-current', 'page');

    act(() => {
      window.location.hash = '#/sessions';
      window.dispatchEvent(new HashChangeEvent('hashchange'));
    });

    await waitFor(() => {
      expect(screen.getByRole('link', { name: 'Sessions' })).toHaveAttribute(
        'aria-current',
        'page',
      );
    });
    expect(screen.getByRole('link', { name: 'Approvals' })).not.toHaveAttribute('aria-current');
  });

  it('renders the session list and the session detail placeholder', async () => {
    window.location.hash = '#/sessions';
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <PhoneShell />
      </HubProvider>,
    );

    expect(screen.getByText('No sessions yet.')).toBeInTheDocument();

    await emitAll(client, [makeEvent({ session: 'cs_aaaaaaaaaaaaaaaa', machine: 'laptop' })]);

    const link = await screen.findByRole('link', { name: /claude-code.*laptop/ });
    expect(link).toHaveAttribute('href', '#/sessions/cs_aaaaaaaaaaaaaaaa');
  });
});

describe('BottomNav', () => {
  it('hides the approvals badge at zero', () => {
    render(<BottomNav count={0} />);
    const nav = screen.getByRole('navigation', { name: 'Main' });
    expect(within(nav).queryByRole('status')).not.toBeInTheDocument();
    expect(nav).not.toHaveTextContent(/waiting/);
  });

  it('shows the approvals badge count when waiting', () => {
    render(<BottomNav count={3} />);
    expect(screen.getByLabelText('3 waiting')).toHaveTextContent('3');
  });
});
