import { act, fireEvent, render, screen, within } from '@testing-library/react';
import type { ReactElement } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  HubClient,
  HubStatus,
  TerminalChannel,
  TerminalState,
  Unsubscribe,
} from '../api/client';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import { DesktopShell } from '../layout/DesktopShell';
import desktopStyles from '../layout/DesktopShell.module.css';
import { HubProvider } from '../state/hub';
import { nodeKey } from '../state/nodes';
import { SelectionProvider } from '../state/SelectionProvider';
import { useSelection } from '../state/selection';
import { TerminalFactoryContext } from '../terminal/terminalFactory';
import { SessionsPage } from './SessionsPage';
import { TranscriptPanel } from './TranscriptPanel';

const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const DAY_MS = 86_400_000;
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const TODAY = 'cs_bbbbbbbbbbbbbbbb';
const HERMES = 'cs_cccccccccccccccc';
const CHILD = 'cc_00000000-0000-4000-8000-000000000001';
const CHILD_PARENT = 'cc_00000000-0000-4000-8000-000000000099';
const WEEK = 'cs_dddddddddddddddd';
const OLD = 'cs_eeeeeeeeeeeeeeee';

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
    ts: ts(0),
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
  options: {
    readonly machine?: string;
    readonly harness?: string;
    readonly parent?: string | null;
    readonly cwd?: string;
    readonly model?: string;
    readonly offsetMs?: number;
  } = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'session.start',
    session,
    parent_session: options.parent ?? null,
    machine: options.machine ?? 'laptop',
    harness: options.harness ?? 'claude-code',
    ts: ts(options.offsetMs ?? 0),
    data: {
      claude_session_id: session,
      cwd: options.cwd ?? '/work/example-project',
      model: options.model ?? 'claude-opus-5-5',
    },
  });
}

function sessionEnd(session: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'session.end',
    session,
    ts: ts(offsetMs),
    data: { claude_session_id: session },
  });
}

function prompt(session: string, text: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'prompt',
    session,
    ts: ts(offsetMs),
    data: { prompt: text, origin: 'user', prompt_id: `p-${session}` },
  });
}

function turnEnd(session: string, message: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'turn.end',
    session,
    ts: ts(offsetMs),
    data: { last_assistant_message: message, prompt_id: `p-${session}` },
  });
}

function toolStart(session: string, tool: string, input: unknown, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'tool.start',
    session,
    target: tool,
    ts: ts(offsetMs),
    data: {
      tool,
      input,
      tool_use_id: `tool-${session}`,
      prompt_id: `p-${session}`,
    },
  });
}

function toolEnd(session: string, tool: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'tool.end',
    session,
    target: tool,
    ts: ts(offsetMs),
    data: { tool, output: 'ok', tool_use_id: `tool-${session}`, prompt_id: `p-${session}` },
  });
}

function modelResponse(
  session: string,
  tokensIn: number,
  tokensOut: number,
  offsetMs: number,
): CrucibleEvent {
  return makeEvent({
    kind: 'model.response',
    session,
    ts: ts(offsetMs),
    data: {
      model: 'claude-opus-5-5',
      provider: 'anthropic',
      class: 'turn',
      tokens_in: tokensIn,
      tokens_out: tokensOut,
      context_tokens: 0,
      context_window: 0,
      tokens_per_s: 42,
    },
  });
}

function metric(host: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'metric',
    machine: host,
    ts: ts(offsetMs),
    data: { host, name: 'cpu_percent', value: 10, unit: '%' },
  });
}

function sampleEvents(): readonly CrucibleEvent[] {
  nextIndex = 0;
  return [
    sessionStart(ROOT, { offsetMs: -5000 }),
    prompt(ROOT, 'Fix the build', -4000),
    toolStart(ROOT, 'Bash', { command: 'pytest tests' }, -3000),
    toolEnd(ROOT, 'Bash', -2500),
    modelResponse(ROOT, 100, 50, -2000),
    turnEnd(ROOT, 'The build is clean.', -1000),

    sessionStart(TODAY, { offsetMs: -3500 }),
    prompt(TODAY, 'Summarize open PRs', -3200),
    turnEnd(TODAY, '3 stale PRs.', -600),
    sessionEnd(TODAY, -500),

    sessionStart(HERMES, {
      harness: 'hermes',
      model: 'deepseek-v3',
      offsetMs: -DAY_MS - 3000,
    }),
    prompt(HERMES, 'Bump vLLM', -DAY_MS - 2000),
    turnEnd(HERMES, 'Bumped.', -DAY_MS - 1000),
    sessionEnd(HERMES, -DAY_MS),

    sessionStart(CHILD, { parent: CHILD_PARENT, offsetMs: -4500 }),
    prompt(CHILD, 'Write docs for /v1/traces', -4400),
    turnEnd(CHILD, 'Wrote docs.', -700),
    sessionEnd(CHILD, -650),

    sessionStart(WEEK, { machine: 'spark-01', offsetMs: -3 * DAY_MS - 2000 }),
    prompt(WEEK, 'Nightly build failure', -3 * DAY_MS - 1000),
    turnEnd(WEEK, 'Cache key fixed.', -3 * DAY_MS),
    sessionEnd(WEEK, -3 * DAY_MS + 500),
    metric('spark-01', -1000),

    sessionStart(OLD, { machine: 'old-desktop', offsetMs: -30 * DAY_MS }),
    prompt(OLD, 'Why does the nightly build fail?', -30 * DAY_MS + 500),
    turnEnd(OLD, 'Fixed and re-ran.', -30 * DAY_MS + 1000),
    sessionEnd(OLD, -30 * DAY_MS + 1200),
  ];
}

class ClosedChannel implements TerminalChannel {
  readonly session: string;

  constructor(session: string) {
    this.session = session;
  }

  state(): TerminalState {
    return 'closed';
  }

  error(): string | null {
    return null;
  }

  onOutput(): Unsubscribe {
    return () => {
      // No output.
    };
  }

  onState(): Unsubscribe {
    return () => {
      // No state changes.
    };
  }

  onExit(): Unsubscribe {
    return () => {
      // No exit.
    };
  }

  onViews(): Unsubscribe {
    return () => {
      // No view changes.
    };
  }

  views(): number {
    return 0;
  }

  write(): void {
    // Closed channel.
  }

  resize(): void {
    // Closed channel.
  }

  close(): void {
    // Already closed.
  }
}

class TestClient implements HubClient {
  readonly name = 'test';
  private readonly statusValue: HubStatus;
  private readonly catchingValue: boolean;
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly statusListeners = new Set<(status: HubStatus) => void>();
  private readonly catchingListeners = new Set<(catching: boolean) => void>();
  reconnectCalls = 0;

  constructor(status: HubStatus = 'live', catching = false) {
    this.statusValue = status;
    this.catchingValue = catching;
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

  recent(): Promise<readonly unknown[]> {
    return Promise.resolve([]);
  }

  subscribe(listener: (raw: unknown) => void): Unsubscribe {
    this.eventListeners.add(listener);
    return () => {
      this.eventListeners.delete(listener);
    };
  }

  terminal(session: string): TerminalChannel {
    return new ClosedChannel(session);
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
    this.reconnectCalls += 1;
  }

  catchingUp(): boolean {
    return this.catchingValue;
  }

  onCatchingUp(listener: (catching: boolean) => void): Unsubscribe {
    this.catchingListeners.add(listener);
    return () => {
      this.catchingListeners.delete(listener);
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
    this.catchingListeners.clear();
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

function SelectionProbe(): ReactElement {
  const { selected } = useSelection();
  return <span data-testid="selection">{selected === null ? 'none' : nodeKey(selected)}</span>;
}

function renderSessions(client: TestClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <SelectionProvider>
        <SelectionProbe />
        <SessionsPage />
      </SelectionProvider>
    </HubProvider>,
  );
}

function renderTranscript(client: TestClient, id: string): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <TranscriptPanel id={id} />
    </HubProvider>,
  );
}

const terminalFactory = (): never => {
  throw new Error('xterm is disabled in session tests');
};

function renderDesktop(client: TestClient): ReturnType<typeof render> {
  return render(
    <TerminalFactoryContext.Provider value={terminalFactory}>
      <HubProvider client={client}>
        <DesktopShell />
      </HubProvider>
    </TerminalFactoryContext.Provider>,
  );
}

describe('SessionsPage', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    window.location.hash = '';
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    window.location.hash = '';
  });

  it('renders grouped rows and the selected session detail', async () => {
    const client = new TestClient();
    renderSessions(client);
    await emitAll(client, sampleEvents());

    expect(screen.getByRole('heading', { name: 'Sessions' })).toBeInTheDocument();
    expect(screen.getByPlaceholderText('Search prompts, folders, tools…')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'All' })).toHaveAttribute('aria-pressed', 'true');

    for (const label of ['Running now', 'Earlier today', 'Yesterday', 'Last week', 'Older']) {
      expect(screen.getByRole('heading', { name: label })).toBeInTheDocument();
    }

    const list = screen.getByRole('region', { name: 'Session list' });
    const rootRow = within(list).getByRole('button', { name: /Fix the build/ });
    expect(within(rootRow).getByText('Fix the build')).toBeInTheDocument();
    expect(within(rootRow).getByText('laptop · /work/example-project')).toBeInTheDocument();
    expect(within(rootRow).getByText('running')).toBeInTheDocument();
    expect(within(rootRow).getByText('1 turn · 150 tok')).toBeInTheDocument();

    const detail = screen.getByRole('complementary', { name: 'Selected session' });
    expect(within(detail).getByText('example-project · aaaa')).toBeInTheDocument();
    expect(within(detail).getByText('Claude Code')).toBeInTheDocument();
    expect(within(detail).getByText('laptop · /work/example-project')).toBeInTheDocument();
    expect(within(detail).getAllByText('Fix the build')).toHaveLength(2);
    expect(within(detail).getByText('1 turn · 1 tool call')).toBeInTheDocument();
    expect(within(detail).getByText('100 in / 50 out')).toBeInTheDocument();
    expect(within(detail).getByText('The build is clean.')).toBeInTheDocument();
    expect(within(detail).getByRole('link', { name: 'Open live session' })).toHaveAttribute(
      'href',
      '#/',
    );
    expect(within(detail).getByRole('link', { name: 'View transcript' })).toHaveAttribute(
      'href',
      `#/sessions/${ROOT}`,
    );
  });

  it('selects a row and shows the disabled resume box for an ended session', async () => {
    const client = new TestClient();
    renderSessions(client);
    await emitAll(client, sampleEvents());

    fireEvent.click(screen.getByRole('button', { name: /Summarize open PRs/ }));

    const detail = screen.getByRole('complementary', { name: 'Selected session' });
    expect(within(detail).getByText('Runs on')).toBeInTheDocument();
    expect(within(detail).getByText('laptop')).toBeInTheDocument();
    expect(within(detail).getByText('(the name it paired with)')).toBeInTheDocument();

    const resume = within(detail).getByRole('button', { name: 'Resume' });
    expect(resume).toBeDisabled();
    expect(resume).toHaveAttribute('aria-disabled', 'true');
    expect(within(detail).getByText('Resume arrives in a later version.')).toBeInTheDocument();
    expect(
      within(detail).queryByRole('link', { name: 'Open live session' }),
    ).not.toBeInTheDocument();
  });

  it('shows the offline note instead of resume for an offline machine', async () => {
    const client = new TestClient();
    renderSessions(client);
    await emitAll(client, sampleEvents());

    fireEvent.click(screen.getByRole('button', { name: /Why does the nightly build fail/ }));

    const detail = screen.getByRole('complementary', { name: 'Selected session' });
    expect(
      within(detail).getByText(
        'old-desktop is offline. The transcript is readable here; resuming needs the machine online.',
      ),
    ).toBeInTheDocument();
    expect(within(detail).queryByRole('button', { name: 'Resume' })).not.toBeInTheDocument();
  });

  it('filters by the search box and the filter chips', async () => {
    const client = new TestClient();
    renderSessions(client);
    await emitAll(client, sampleEvents());

    const search = screen.getByPlaceholderText('Search prompts, folders, tools…');
    fireEvent.change(search, { target: { value: 'OLD-DESKTOP' } });

    const list = screen.getByRole('region', { name: 'Session list' });
    expect(within(list).getByText('Why does the nightly build fail?')).toBeInTheDocument();
    expect(within(list).queryByText('Fix the build')).not.toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Older' })).toBeInTheDocument();
    expect(screen.queryByRole('heading', { name: 'Running now' })).not.toBeInTheDocument();

    fireEvent.change(search, { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Delegated' }));

    expect(screen.getByRole('button', { name: 'Delegated' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    expect(within(list).getByText('↳ Write docs for /v1/traces')).toBeInTheDocument();
    expect(within(list).queryByText('Fix the build')).not.toBeInTheDocument();
  });

  it('selects the agent when Open live session is followed', async () => {
    const client = new TestClient();
    renderSessions(client);
    await emitAll(client, sampleEvents());

    fireEvent.click(screen.getByRole('link', { name: 'Open live session' }));

    expect(screen.getByTestId('selection')).toHaveTextContent(`agent:${ROOT}`);
  });
});

describe('TranscriptPanel', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders a read-only transcript with expandable tool output and an ended note', async () => {
    const client = new TestClient();
    renderTranscript(client, TODAY);
    await emitAll(client, sampleEvents());

    expect(screen.getByRole('region', { name: 'Session transcript' })).toBeInTheDocument();
    expect(screen.getByText('example-project · bbbb')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /Sessions/ })).toHaveAttribute('href', '#/sessions');
    expect(screen.getByRole('note')).toHaveTextContent('Session ended');
    expect(screen.getByText('Summarize open PRs')).toBeInTheDocument();
    expect(screen.getByText('3 stale PRs.')).toBeInTheDocument();

    expect(screen.queryByRole('textbox')).not.toBeInTheDocument();
    expect(screen.queryByPlaceholderText(/Message/)).not.toBeInTheDocument();
  });

  it('shows the tool card and its output on demand', async () => {
    const client = new TestClient();
    renderTranscript(client, ROOT);
    await emitAll(client, sampleEvents());

    const tool = screen.getByRole('button', { name: /Bash.*pytest/ });
    expect(tool).toHaveAttribute('aria-expanded', 'false');

    fireEvent.click(tool);

    expect(tool).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByText('ok')).toBeInTheDocument();
  });

  it('shows a placeholder for an unknown session', () => {
    const client = new TestClient();
    renderTranscript(client, 'cs_ffffffffffffffff');

    expect(screen.getByText('Not available yet.')).toBeInTheDocument();
  });
});

describe('desktop connection states', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    window.location.hash = '#/';
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    window.location.hash = '';
  });

  it('shows the offline banner, dims the page and retries on demand', async () => {
    const client = new TestClient('offline');
    const { container } = renderDesktop(client);
    await emitAll(client, [metric('laptop', -1000)]);

    const status = screen.getByRole('status');
    expect(status).toHaveTextContent('Lost connection to the hub. Retrying automatically.');
    expect(
      screen.getByText(/Showing data from 13:59 · read-only until reconnected/),
    ).toBeInTheDocument();

    const retry = screen.getByRole('button', { name: 'Retry now' });
    fireEvent.click(retry);
    expect(client.reconnectCalls).toBe(1);

    const dimmed = container.querySelector('[inert]');
    expect(dimmed).not.toBeNull();
    expect(dimmed?.className).toContain(desktopStyles.routeContentDimmed ?? '');
  });

  it('shows the catching-up banner while the stream replays', () => {
    const client = new TestClient('live', true);
    renderDesktop(client);

    expect(screen.getByRole('status')).toHaveTextContent(
      'Client catching up · replaying buffered events.',
    );
    expect(screen.queryByText(/Lost connection to the hub/)).not.toBeInTheDocument();
  });

  it('renders the read-only transcript route at #/sessions/<id>', async () => {
    window.location.hash = `#/sessions/${ROOT}`;
    const client = new TestClient();
    renderDesktop(client);
    await emitAll(client, sampleEvents());

    const transcript = screen.getByRole('region', { name: 'Session transcript' });
    expect(transcript).toBeInTheDocument();
    expect(within(transcript).getByRole('link', { name: /Sessions/ })).toHaveAttribute(
      'href',
      '#/sessions',
    );
    expect(within(transcript).getByText('Fix the build')).toBeInTheDocument();
    expect(screen.queryByRole('textbox')).not.toBeInTheDocument();
  });

  it('renders the Sessions route with the top-bar nav', async () => {
    window.location.hash = '#/sessions';
    const client = new TestClient();
    renderDesktop(client);
    await emitAll(client, sampleEvents());

    const nav = screen.getByRole('navigation', { name: 'Main' });
    expect(within(nav).getByRole('link', { name: 'Sessions' })).toHaveAttribute(
      'aria-current',
      'page',
    );
    expect(within(nav).getByRole('link', { name: 'Live' })).toHaveAttribute('href', '#/');

    expect(screen.getByRole('heading', { name: 'Sessions' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Running now' })).toBeInTheDocument();
  });
});
