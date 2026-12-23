import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  HubError,
  type ApprovalDecisionAction,
  type HubClient,
  type HubFailure,
  type HubStatus,
  type PairedMachine,
  type TerminalChannel,
  type TerminalInfo,
  type TerminalState,
  type Unsubscribe,
} from '../api/client';
import type { CrucibleEvent } from '../api/event';
import { approvalFields } from '../api/mock/provisional';
import { parseEvent } from '../api/validate';
import { PhoneShell } from '../layout/PhoneShell';
import { HubProvider } from '../state/hub';
import { TerminalFactoryContext } from '../terminal/terminalFactory';
import { setMediaQueryMatches } from '../test/setup';
import { PhoneApprovals } from './PhoneApprovals';
import { PhoneHome } from './PhoneHome';
import { PhoneMachines } from './PhoneMachines';
import { PhoneSession } from './PhoneSession';
import { PhoneSessions } from './PhoneSessions';
import machinesStyles from './PhoneMachines.module.css';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const CHILD = 'cc_00000000-0000-4000-8000-000000000001';
const PAST = 'cs_bbbbbbbbbbbbbbbb';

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
  options: {
    readonly machine?: string;
    readonly model?: string;
    readonly parent?: string | null;
    readonly harness?: string;
    readonly ts?: string;
  } = {},
): CrucibleEvent {
  const data: Record<string, unknown> = {
    claude_session_id: session,
    cwd: '/work/example-project',
  };
  if (options.model !== undefined) {
    data.model = options.model;
  }
  return makeEvent({
    kind: 'session.start',
    session,
    parent_session: options.parent ?? null,
    machine: options.machine ?? 'laptop',
    harness: options.harness ?? 'claude-code',
    data,
    ...(options.ts === undefined ? {} : { ts: options.ts }),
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
    data: { prompt: text, origin: 'user', prompt_id: 'p1' },
  });
}

function turnEnd(session: string, message: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'turn.end',
    session,
    ts: ts(offsetMs),
    data: { last_assistant_message: message, prompt_id: 'p1' },
  });
}

function toolStart(
  session: string,
  tool: string,
  input: unknown,
  toolUseId: string,
  offsetMs: number,
): CrucibleEvent {
  return makeEvent({
    kind: 'tool.start',
    session,
    target: tool,
    ts: ts(offsetMs),
    data: { tool, input, tool_use_id: toolUseId, prompt_id: 'p1' },
  });
}

function toolEnd(
  session: string,
  tool: string,
  toolUseId: string,
  offsetMs: number,
  output: unknown,
): CrucibleEvent {
  return makeEvent({
    kind: 'tool.end',
    session,
    target: tool,
    ts: ts(offsetMs),
    data: { tool, output, tool_use_id: toolUseId, prompt_id: 'p1', duration_ms: 1000 },
  });
}

function modelResponse(
  session: string,
  options: {
    readonly provider?: 'anthropic' | 'deepseek';
    readonly model?: string;
    readonly tokensIn?: number;
    readonly tokensOut?: number;
    readonly tokensPerS?: number;
    readonly contextTokens?: number;
    readonly contextWindow?: number;
    readonly offsetMs?: number;
  } = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'model.response',
    session,
    ts: ts(options.offsetMs ?? 2000),
    data: {
      model: options.model ?? 'claude-opus-5-5',
      provider: options.provider ?? 'anthropic',
      class: 'turn',
      tokens_in: options.tokensIn ?? 0,
      tokens_out: options.tokensOut ?? 0,
      context_tokens: options.contextTokens ?? 0,
      context_window: options.contextWindow ?? 0,
      tokens_per_s: options.tokensPerS ?? 0,
    },
  });
}

function contextEvent(
  session: string,
  tokensUsed: number,
  window: number,
  offsetMs: number,
): CrucibleEvent {
  return makeEvent({
    kind: 'context',
    session,
    ts: ts(offsetMs),
    data: { tokens_used: tokensUsed, window },
  });
}

function approvalRequest(session: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'approval.request',
    session,
    ts: ts(offsetMs),
    target: 'Bash',
    data: {
      approval_id: 'a1',
      action: 'push-to-github',
      rule: 'bash',
      tool: 'Bash',
    },
  });
}

function richApprovalRequest(
  session: string,
  approvalId: string,
  offsetMs: number,
  overrides: Readonly<Record<string, unknown>> = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'approval.request',
    session,
    ts: ts(offsetMs),
    target: 'github.push',
    data: {
      approval_id: approvalId,
      action: 'push-branch',
      rule: 'GitHub write actions',
      tool: 'github.push',
      repository: 'example/crucible',
      branch: 'bump-vllm',
      changes: '1 file · +12 −3',
      diff: 'recipes/deepseek.yaml\n-  tag: 0.17.0\n+  tag: 0.18.1\n+  context: 524288',
      reason: 'Branch is ready.',
      ...overrides,
    },
  });
}

function metric(
  host: string,
  name: string,
  value: number,
  unit: string,
  offsetMs = 0,
): CrucibleEvent {
  return makeEvent({
    kind: 'metric',
    machine: host,
    session: ROOT,
    ts: ts(offsetMs),
    data: { host, name, value, unit },
  });
}

class StubChannel implements TerminalChannel {
  readonly session: string;
  private currentState: TerminalState;
  readonly writes: string[] = [];

  constructor(session: string, state: TerminalState) {
    this.session = session;
    this.currentState = state;
  }

  state(): TerminalState {
    return this.currentState;
  }

  error(): string | null {
    return null;
  }

  onOutput(): Unsubscribe {
    return () => {
      // No output in these tests.
    };
  }

  onState(): Unsubscribe {
    return () => {
      // The state does not change in these tests.
    };
  }

  onExit(): Unsubscribe {
    return () => {
      // No exit in these tests.
    };
  }

  onViews(): Unsubscribe {
    return () => {
      // No view updates in these tests.
    };
  }

  views(): number {
    return 1;
  }

  write(data: string): void {
    this.writes.push(data);
  }

  resize(): void {
    // Not needed.
  }

  close(): void {
    this.currentState = 'closed';
  }
}

class TestClient implements HubClient {
  readonly name = 'test';
  private readonly statusValue: HubStatus;
  private readonly channelState: TerminalState;
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly statusListeners = new Set<(status: HubStatus) => void>();
  private readonly approvalRequests = new Map<string, CrucibleEvent>();
  readonly channels: StubChannel[] = [];
  readonly decideCalls: { requestId: string; decision: ApprovalDecisionAction }[] = [];
  readonly revokeCalls: string[] = [];
  readonly removeCalls: number[] = [];
  readonly terminalCalls: { name: string; allowed: boolean }[] = [];
  machineList: PairedMachine[] = [];
  machineCalls = 0;
  pairRequestCalls = 0;
  revokeFailure: HubFailure | null = null;
  removeFailure: HubFailure | null = null;
  terminalFailure: HubFailure | null = null;
  terminalAccessAllowed = true;
  decideError: string | null = null;
  holdDecide = false;
  reconnectCalls = 0;
  private finishDecide: (() => void) | null = null;

  constructor(status: HubStatus = 'live', channelState: TerminalState = 'open') {
    this.statusValue = status;
    this.channelState = channelState;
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
    const channel = new StubChannel(session, this.channelState);
    this.channels.push(channel);
    return channel;
  }

  setMachineTerminalAllowed(name: string, allowed: boolean): Promise<void> {
    this.terminalCalls.push({ name, allowed });
    if (this.terminalFailure !== null) {
      return Promise.reject(new HubError(this.terminalFailure));
    }
    this.machineList = this.machineList.map((machine) =>
      machine.name === name ? { ...machine, allowedTerminal: allowed } : machine,
    );
    this.terminalAccessAllowed = allowed;
    return Promise.resolve();
  }

  terminals(): Promise<readonly TerminalInfo[]> {
    return Promise.resolve([
      {
        machine: 'laptop',
        session: ROOT,
        name: 'claude',
        harness: 'claude-code',
        cwd: '/work/example-project',
        startedAt: ts(0),
        views: 1,
        allowed: this.terminalAccessAllowed,
      },
    ]);
  }

  decide(requestId: string, decision: ApprovalDecisionAction): Promise<void> {
    this.decideCalls.push({ requestId, decision });
    if (this.decideError !== null) {
      return Promise.reject(new Error(this.decideError));
    }

    const request = this.approvalRequests.get(requestId);
    const emitDecision = (): void => {
      const fields = request === undefined ? undefined : approvalFields(request);
      this.emit(
        makeEvent({
          kind: 'approval.decision',
          session: request?.session ?? ROOT,
          machine: request?.machine ?? 'laptop',
          harness: request?.harness ?? 'claude-code',
          target: request?.target ?? '',
          data: {
            approval_id: requestId,
            action: fields?.action ?? 'run-bash',
            rule: fields?.rule ?? 'bash',
            tool: fields?.tool ?? 'Bash',
            decision: decision === 'approve' ? 'approved' : 'denied',
            decided_by: 'you',
          },
        }),
      );
    };

    if (this.holdDecide) {
      return new Promise<void>((resolve) => {
        this.finishDecide = () => {
          this.finishDecide = null;
          emitDecision();
          resolve();
        };
      });
    }

    emitDecision();
    return Promise.resolve();
  }

  resolveDecide(): void {
    this.finishDecide?.();
  }

  reconnect(): void {
    this.reconnectCalls += 1;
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
    this.pairRequestCalls += 1;
    return Promise.resolve([]);
  }

  approvePair(): Promise<void> {
    return Promise.resolve();
  }

  denyPair(): Promise<void> {
    return Promise.resolve();
  }

  machines(): Promise<readonly PairedMachine[]> {
    this.machineCalls += 1;
    return Promise.resolve(this.machineList.map((machine) => ({ ...machine })));
  }

  revokeMachine(name: string): Promise<void> {
    this.revokeCalls.push(name);
    if (this.revokeFailure !== null) {
      return Promise.reject(new HubError(this.revokeFailure));
    }
    this.machineList = this.machineList.map((machine) =>
      machine.name === name ? { ...machine, revoked: true } : machine,
    );
    return Promise.resolve();
  }

  removeMachine(id: number): Promise<void> {
    this.removeCalls.push(id);
    if (this.removeFailure !== null) {
      const failure = this.removeFailure;
      this.removeFailure = null;
      return Promise.reject(new HubError(failure));
    }
    const machine = this.machineList.find((entry) => entry.id === id);
    if (machine === undefined) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }
    if (machine.internal) {
      return Promise.reject(new HubError({ kind: 'forbidden' }));
    }
    if (!machine.revoked) {
      return Promise.reject(new HubError({ kind: 'conflict' }));
    }
    this.machineList = this.machineList.filter((entry) => entry.id !== id);
    return Promise.resolve();
  }

  close(): void {
    this.eventListeners.clear();
    this.statusListeners.clear();
  }

  emit(raw: unknown): void {
    const parsed = parseEvent(raw);
    if (parsed.ok && parsed.event.kind === 'approval.request') {
      const approvalId = approvalFields(parsed.event).approval_id;
      const requestId =
        approvalId !== undefined && approvalId !== '' ? approvalId : parsed.event.id;
      this.approvalRequests.set(requestId, parsed.event);
    }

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

function setPhoneViewport(): void {
  Object.defineProperty(window, 'innerWidth', { configurable: true, value: 390 });
  Object.defineProperty(window, 'innerHeight', { configurable: true, value: 844 });
  setMediaQueryMatches('(max-width: 767.98px)', true);
}

function pairedMachine(overrides: Partial<PairedMachine> = {}): PairedMachine {
  return {
    id: 1,
    name: 'laptop',
    machine: 'laptop',
    pairedAt: ts(-30 * 86_400_000),
    lastSeenAt: ts(-10_000),
    revoked: false,
    internal: false,
    allowedTerminal: true,
    ...overrides,
  };
}

function pairedMachines(): PairedMachine[] {
  return [
    pairedMachine(),
    pairedMachine({
      id: 2,
      name: 'spark-02',
      machine: 'spark-02',
      lastSeenAt: ts(-4 * 60_000),
      allowedTerminal: false,
    }),
    pairedMachine({ id: 3, name: 'hub', machine: 'hub', lastSeenAt: ts(0), internal: true }),
    pairedMachine({
      id: 4,
      name: 'old-desktop',
      machine: 'old-desktop',
      lastSeenAt: ts(-12 * 86_400_000),
      revoked: true,
      allowedTerminal: false,
    }),
  ];
}

async function settle(): Promise<void> {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  });
}

const terminalFactory = (): never => {
  throw new Error('xterm is disabled in phone tests');
};

function renderHome(client: TestClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <PhoneHome />
    </HubProvider>,
  );
}

function renderApprovals(client: TestClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <PhoneApprovals />
    </HubProvider>,
  );
}

function renderSessions(client: TestClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <PhoneSessions />
    </HubProvider>,
  );
}

function renderMachines(client: TestClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <PhoneMachines />
    </HubProvider>,
  );
}

function renderSession(client: TestClient, id: string): ReturnType<typeof render> {
  return render(
    <TerminalFactoryContext.Provider value={terminalFactory}>
      <HubProvider client={client}>
        <PhoneSession id={id} />
      </HubProvider>
    </TerminalFactoryContext.Provider>,
  );
}

function homeEvents(): readonly CrucibleEvent[] {
  return [
    metric('laptop', 'cpu_percent', 30, '%'),
    metric('laptop', 'temperature_c', 61, '°C'),
    metric('spark-01', 'cpu_percent', 20, '%'),
    metric('spark-01', 'temperature_c', 76, '°C'),
    sessionStart(ROOT, { model: 'claude-opus-5-5' }),
    contextEvent(ROOT, 62, 100, 1000),
    modelResponse(ROOT, {
      provider: 'anthropic',
      tokensPerS: 84,
      contextTokens: 62,
      contextWindow: 100,
      offsetMs: 2000,
    }),
    toolStart(ROOT, 'Bash', { command: 'pytest tests/test_events.py' }, 't1', 3000),
    sessionStart(CHILD, { parent: ROOT, model: 'deepseek-v3', ts: ts(4000) }),
    contextEvent(CHILD, 18, 100, 5000),
    modelResponse(CHILD, {
      provider: 'deepseek',
      model: 'deepseek-v3',
      tokensPerS: 41,
      offsetMs: 6000,
    }),
    toolStart(CHILD, 'Bash', { command: 'write docs' }, 'c1', 6500),
    sessionStart(PAST, {
      harness: 'hermes',
      model: 'deepseek-v3',
      ts: ts(6500),
    }),
    approvalRequest(PAST, 7000),
  ];
}

describe('PhoneHome', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    setPhoneViewport();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders the hub chip, approval banner, agents, models and machines row', async () => {
    const client = new TestClient();
    renderHome(client);
    await emitAll(client, homeEvents());

    expect(screen.getByRole('heading', { name: 'crucible' })).toBeInTheDocument();
    expect(screen.getByText('hub · 2 machines')).toBeInTheDocument();

    const banner = screen.getByRole('link', { name: /Approval needed/ });
    expect(banner).toHaveAttribute('href', '#/approvals');
    expect(
      within(banner).getByText('example-project · bbbb wants to push-to-github'),
    ).toBeInTheDocument();

    expect(screen.getByRole('heading', { name: 'Agents' })).toBeInTheDocument();
    expect(screen.getByText('125 tok/s')).toBeInTheDocument();
    expect(screen.getByText('example-project · aaaa')).toBeInTheDocument();
    expect(screen.getAllByText('Claude Code').length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText('Running pytest tests/test_events.py')).toBeInTheDocument();
    expect(screen.getByText('claude-opus-5-5 · laptop · 84 tok/s')).toBeInTheDocument();
    expect(screen.getByText('example-project · 0000')).toBeInTheDocument();
    expect(screen.getByText('↳ Running write docs')).toBeInTheDocument();
    expect(
      screen.getByText('deepseek-v3 · from example-project · aaaa · 41 tok/s'),
    ).toBeInTheDocument();

    expect(
      screen.getByRole('img', { name: 'example-project · aaaa: 62% of context used' }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('img', { name: 'example-project · 0000: 18% of context used' }),
    ).toBeInTheDocument();

    const agentLink = screen.getByRole('link', { name: /claude-opus-5-5/ });
    expect(agentLink).toHaveAttribute('href', `#/sessions/${ROOT}`);

    expect(screen.getByRole('heading', { name: 'Models' })).toBeInTheDocument();
    expect(screen.getByText('Anthropic')).toBeInTheDocument();
    expect(screen.getByText('DeepSeek · Sparks')).toBeInTheDocument();
    expect(screen.getByText('Anthropic').parentElement).toHaveTextContent('84 tok/s');
    expect(screen.getByText('DeepSeek · Sparks').parentElement).toHaveTextContent('41 tok/s');

    const machines = screen.getByRole('link', { name: /spark-01 warm/ });
    expect(machines).toHaveAttribute('href', '#/machines');
  });

  it('shows — on agent rings without a context window and a percentage with one', async () => {
    const client = new TestClient();
    renderHome(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(1000),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_per_s: 42,
          context_tokens: 1200,
        },
      }),
    ]);

    expect(
      screen.getByRole('img', { name: 'example-project · aaaa: —% of context used' }),
    ).toBeInTheDocument();
    expect(screen.queryByText('0%')).not.toBeInTheDocument();

    await emitAll(client, [
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(2000),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_per_s: 42,
          context_tokens: 50000,
          context_window: 200000,
        },
      }),
    ]);

    expect(
      screen.getByRole('img', { name: 'example-project · aaaa: 25% of context used' }),
    ).toBeInTheDocument();
  });

  it('shows only the providers seen in model data, Anthropic first then alphabetical', async () => {
    const client = new TestClient();
    renderHome(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'deepseek-v3' }),
      modelResponse(ROOT, {
        provider: 'deepseek',
        model: 'deepseek-v3',
        tokensPerS: 41,
        offsetMs: 1000,
      }),
    ]);

    expect(screen.getByText('DeepSeek · Sparks')).toBeInTheDocument();
    expect(screen.queryByText('Anthropic')).not.toBeInTheDocument();
    expect(screen.queryByText('No model calls yet.')).not.toBeInTheDocument();

    await emitAll(client, [
      modelResponse(ROOT, {
        provider: 'anthropic',
        model: 'claude-opus-5-5',
        tokensPerS: 84,
        offsetMs: 2000,
      }),
    ]);

    const labels = screen
      .getAllByText(/^(Anthropic|DeepSeek · Sparks)$/)
      .map((element) => element.textContent);
    expect(labels).toEqual(['Anthropic', 'DeepSeek · Sparks']);
  });

  it('shows "No model calls yet." when there is no model traffic', async () => {
    const client = new TestClient();
    renderHome(client);
    await emitAll(client, [sessionStart(ROOT, { model: 'claude-opus-5-5' })]);

    expect(screen.getByRole('heading', { name: 'Models' })).toBeInTheDocument();
    expect(screen.getByText('No model calls yet.')).toBeInTheDocument();
    expect(screen.queryByText('Anthropic')).not.toBeInTheDocument();
    expect(screen.queryByText('DeepSeek · Sparks')).not.toBeInTheDocument();
  });

  it('shows — tok/s when a provider has no reported rate', async () => {
    const client = new TestClient();
    renderHome(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(1000),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 20,
        },
      }),
    ]);

    expect(screen.getByText('Anthropic').parentElement).toHaveTextContent('— tok/s');
  });

  it('shows the offline banner and dimmed last-known agents', async () => {
    const client = new TestClient('offline');
    renderHome(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      toolStart(ROOT, 'Bash', { command: 'pytest' }, 't1', 1000),
    ]);

    expect(screen.getByRole('status')).toHaveTextContent("Can't reach the hub");
    expect(screen.getByText(/Retrying automatically/)).toBeInTheDocument();
    const retry = screen.getByRole('button', { name: 'Retry now' });
    fireEvent.click(retry);
    expect(client.reconnectCalls).toBe(1);
    expect(screen.getByText(/Last known state · 14:00 · read-only/)).toBeInTheDocument();
    expect(screen.getByText('example-project · aaaa')).toBeInTheDocument();
    expect(screen.getByText('was running pytest')).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: /Approval needed/ })).not.toBeInTheDocument();
  });

  it('shows the first-run state when the hub is live and no agents are running', async () => {
    const client = new TestClient('live');
    renderHome(client);
    await emitAll(client, [metric('laptop', 'cpu_percent', 10, '%')]);

    expect(screen.getByText('No agents running')).toBeInTheDocument();
    expect(screen.getByText(/Start/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Resume a past session' })).toHaveAttribute(
      'href',
      '#/sessions',
    );
    expect(screen.getByText('Setup')).toBeInTheDocument();
    expect(screen.getByText('Hub running')).toBeInTheDocument();
    expect(screen.getByText('laptop seen')).toBeInTheDocument();
  });
});

describe('PhoneApprovals', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    setPhoneViewport();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders a pending card with the rule, meta, details, preview, reason and session link', async () => {
    const client = new TestClient();
    renderApprovals(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      richApprovalRequest(ROOT, 'a1', 1000),
    ]);

    expect(screen.getByRole('heading', { name: 'Approvals' })).toBeInTheDocument();
    expect(screen.getByText('1 waiting')).toBeInTheDocument();

    const card = screen.getByRole('region', { name: 'Pending approval' });
    expect(within(card).getByText('Held by rule: GitHub write actions')).toBeInTheDocument();
    expect(
      within(card).getByText('example-project · aaaa · laptop · claude-opus-5-5'),
    ).toBeInTheDocument();
    expect(within(card).getByText('push-branch')).toBeInTheDocument();
    expect(within(card).getByText('github.push')).toBeInTheDocument();
    expect(within(card).getByText('example/crucible')).toBeInTheDocument();
    expect(within(card).getByText('bump-vllm')).toBeInTheDocument();
    expect(within(card).getByText('1 file · +12 −3')).toBeInTheDocument();
    expect(within(card).getByText(/tag: 0\.18\.1/)).toBeInTheDocument();
    expect(within(card).getByText(/Branch is ready\./)).toBeInTheDocument();
    expect(within(card).getByRole('link', { name: 'View the full session' })).toHaveAttribute(
      'href',
      `#/sessions/${ROOT}`,
    );
    expect(within(card).getByRole('button', { name: 'Deny' })).toBeEnabled();
    expect(within(card).getByRole('button', { name: 'Approve' })).toBeEnabled();

    expect(screen.queryByRole('region', { name: 'Decision' })).not.toBeInTheDocument();
    expect(client.decideCalls).toHaveLength(0);
  });

  it('approves, shows the decision panel and records the decision', async () => {
    const client = new TestClient();
    renderApprovals(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      richApprovalRequest(ROOT, 'a1', 1000),
    ]);

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Approve' }));
      await Promise.resolve();
    });

    expect(client.decideCalls).toEqual([{ requestId: 'a1', decision: 'approve' }]);
    expect(screen.getByText('nothing waiting')).toBeInTheDocument();

    const decision = screen.getByRole('region', { name: 'Decision' });
    expect(within(decision).getByText('Approved')).toBeInTheDocument();
    expect(
      within(decision).getByText(
        /example-project · aaaa continues\. The decision is recorded in the feed\./,
      ),
    ).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: 'Pending approval' })).not.toBeInTheDocument();

    expect(screen.getByText('push-branch')).toBeInTheDocument();
    expect(screen.getByText('example-project · aaaa · by you')).toBeInTheDocument();
  });

  it('denies and shows the red decision panel', async () => {
    const client = new TestClient();
    renderApprovals(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      richApprovalRequest(ROOT, 'a1', 1000),
    ]);

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Deny' }));
      await Promise.resolve();
    });

    expect(client.decideCalls).toEqual([{ requestId: 'a1', decision: 'deny' }]);
    const decision = screen.getByRole('region', { name: 'Decision' });
    expect(within(decision).getByText('Denied')).toBeInTheDocument();
    expect(
      within(decision).getByText(
        /example-project · aaaa is told it was refused and why\. The decision is recorded in the feed\./,
      ),
    ).toBeInTheDocument();
    expect(screen.getByText('example-project · aaaa · by you')).toBeInTheDocument();
  });

  it('shows one card per pending request, oldest first', async () => {
    const client = new TestClient();
    renderApprovals(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      richApprovalRequest(ROOT, 'a2', 2000, { action: 'second-action' }),
      richApprovalRequest(ROOT, 'a1', 1000, { action: 'first-action' }),
    ]);

    expect(screen.getByText('2 waiting')).toBeInTheDocument();
    const cards = screen.getAllByRole('region', { name: 'Pending approval' });
    expect(cards).toHaveLength(2);
    expect(within(cards[0] ?? document.body).getByText('first-action')).toBeInTheDocument();
    expect(within(cards[1] ?? document.body).getByText('second-action')).toBeInTheDocument();

    await act(async () => {
      fireEvent.click(within(cards[0] ?? document.body).getByRole('button', { name: 'Approve' }));
      await Promise.resolve();
    });

    expect(screen.getByText('1 waiting')).toBeInTheDocument();
    const regions = screen.getAllByRole('region');
    expect(regions[0]).toHaveAccessibleName('Decision');
    expect(regions[1]).toHaveAccessibleName('Pending approval');
    expect(within(regions[1] ?? document.body).getByText('second-action')).toBeInTheDocument();
  });

  it('shows a busy state and cannot press the same card twice', async () => {
    const client = new TestClient();
    client.holdDecide = true;
    renderApprovals(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      richApprovalRequest(ROOT, 'a1', 1000),
    ]);

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Approve' }));
      await Promise.resolve();
    });

    expect(client.decideCalls).toHaveLength(1);
    const approving = screen.getByRole('button', { name: 'Approving…' });
    expect(approving).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Deny' })).toBeDisabled();
    fireEvent.click(approving);
    expect(client.decideCalls).toHaveLength(1);

    await act(async () => {
      client.resolveDecide();
      await Promise.resolve();
    });

    expect(screen.getByRole('region', { name: 'Decision' })).toBeInTheDocument();
  });

  it('shows the hub error inline and keeps the buttons enabled', async () => {
    const client = new TestClient();
    client.decideError = "Can't send decisions yet: the hub doesn't support approvals";
    renderApprovals(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      richApprovalRequest(ROOT, 'a1', 1000),
    ]);

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Deny' }));
      await Promise.resolve();
    });

    expect(screen.getByRole('alert')).toHaveTextContent(
      "Can't send decisions yet: the hub doesn't support approvals",
    );
    expect(screen.getByRole('button', { name: 'Deny' })).toBeEnabled();
    expect(screen.getByRole('button', { name: 'Approve' })).toBeEnabled();
    expect(screen.queryByRole('region', { name: 'Decision' })).not.toBeInTheDocument();
  });

  it('shows nothing waiting and an empty history before any approval', () => {
    const client = new TestClient();
    renderApprovals(client);

    expect(screen.getByRole('heading', { name: 'Approvals' })).toBeInTheDocument();
    expect(screen.getByText('nothing waiting')).toBeInTheDocument();
    expect(screen.getByText('Nothing decided yet.')).toBeInTheDocument();
  });

  it('omits an unknown model instead of showing a placeholder value', async () => {
    const client = new TestClient();
    renderApprovals(client);
    await emitAll(client, [sessionStart(ROOT), richApprovalRequest(ROOT, 'a1', 1000)]);

    const card = screen.getByRole('region', { name: 'Pending approval' });
    expect(within(card).getByText('example-project · aaaa · laptop')).toBeInTheDocument();
    expect(within(card).queryByText(/· 0/)).not.toBeInTheDocument();
  });
});

describe('PhoneSession', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    setPhoneViewport();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders the header, chat transcript and expandable tool output', async () => {
    const client = new TestClient();
    renderSession(client, ROOT);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      contextEvent(ROOT, 62, 100, 1000),
      prompt(ROOT, 'Add a collector endpoint', 2000),
      toolStart(ROOT, 'Bash', { command: 'pytest tests/test_events.py -q' }, 't1', 3000),
      modelResponse(ROOT, { tokensPerS: 84, offsetMs: 3500 }),
      toolEnd(ROOT, 'Bash', 't1', 4000, { stdout: '14 passed' }),
      turnEnd(ROOT, 'The collector accepts spans.', 5000),
      sessionStart('cc_11111111-1111-4111-8111-111111111111', {
        parent: ROOT,
        ts: ts(5500),
      }),
      prompt('cc_11111111-1111-4111-8111-111111111111', 'Start the child check.', 5600),
      turnEnd('cc_11111111-1111-4111-8111-111111111111', 'Started.', 5700),
      sessionStart(CHILD, {
        parent: 'cc_11111111-1111-4111-8111-111111111111',
        ts: ts(6000),
      }),
      prompt(CHILD, 'Run the child check.', 7000),
      turnEnd(CHILD, 'Child check passed.', 8000),
      toolStart(ROOT, 'Read', { file_path: 'src/collector/api.py' }, 't2', 9000),
    ]);

    expect(screen.getByText('example-project · aaaa')).toBeInTheDocument();
    expect(
      screen.getByText('Claude Code · /work/example-project · laptop · claude-opus-5-5'),
    ).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Back to Home' })).toHaveAttribute('href', '#/');
    expect(
      screen.getByRole('img', { name: 'example-project · aaaa: 62% of context used' }),
    ).toBeInTheDocument();

    expect(screen.getByRole('button', { name: 'Chat' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('button', { name: 'Terminal' })).toHaveAttribute(
      'aria-pressed',
      'false',
    );

    expect(screen.getByText('Add a collector endpoint')).toBeInTheDocument();
    expect(screen.getByText('The collector accepts spans.')).toBeInTheDocument();

    const tool = screen.getByRole('button', { name: /Bash.*pytest/ });
    expect(tool).toHaveAttribute('aria-expanded', 'false');
    fireEvent.click(tool);
    expect(tool).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByText(/14 passed/)).toBeInTheDocument();

    const delegated = screen.getByRole('button', { name: /Delegated/ });
    expect(delegated).toBeInTheDocument();
    fireEvent.click(delegated);
    expect(screen.getByText(/Child check passed/)).toBeInTheDocument();

    expect(screen.getByText('Running Read src/collector/api.py · 84 tok/s')).toBeInTheDocument();
  });

  it('filters the transcript to failed tool calls', async () => {
    const client = new TestClient();
    renderSession(client, ROOT);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      prompt(ROOT, 'Run checks', 1000),
      toolStart(ROOT, 'Bash', { command: 'false' }, 't-fail', 2000),
      makeEvent({
        kind: 'tool.end',
        session: ROOT,
        ts: ts(3000),
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't-fail', error: 'exit 1' },
      }),
      toolStart(ROOT, 'Read', { file_path: 'ok.ts' }, 't-ok', 4000),
      toolEnd(ROOT, 'Read', 't-ok', 5000, { stdout: 'ok' }),
    ]);

    expect(screen.getByRole('button', { name: /Bash.*false/ })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /Read.*ok\.ts/ })).toBeInTheDocument();

    const failures = screen.getByRole('button', { name: 'Failures' });
    fireEvent.click(failures);
    expect(failures).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('button', { name: /Bash.*false/ })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Read.*ok\.ts/ })).not.toBeInTheDocument();

    fireEvent.click(failures);
    expect(screen.getByRole('button', { name: /Read.*ok\.ts/ })).toBeInTheDocument();
  });

  it('sends composer text to the terminal channel and clears it', async () => {
    const client = new TestClient();
    renderSession(client, ROOT);
    await emitAll(client, [sessionStart(ROOT, { model: 'claude-opus-5-5' })]);

    const textarea = screen.getByPlaceholderText('Message example-project · aaaa…');
    expect(textarea).not.toBeDisabled();

    fireEvent.change(textarea, { target: { value: 'hello' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send' }));

    expect(client.channels).toHaveLength(1);
    expect(client.channels[0]?.writes).toEqual(['hello\r']);
    expect(textarea).toHaveValue('');
  });

  it('disables the composer while the channel is not open', async () => {
    const client = new TestClient('live', 'exited');
    renderSession(client, ROOT);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      sessionEnd(ROOT, 1000),
    ]);

    const textarea = screen.getByPlaceholderText('Message example-project · aaaa…');
    expect(textarea).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Send' })).toBeDisabled();
  });

  it('shows the terminal view with the hint text', async () => {
    const client = new TestClient();
    renderSession(client, ROOT);
    await emitAll(client, [sessionStart(ROOT, { model: 'claude-opus-5-5' })]);

    fireEvent.click(screen.getByRole('button', { name: 'Terminal' }));

    expect(screen.getByRole('button', { name: 'Terminal' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    expect(
      screen.getByText('Read-mostly on a phone. Rotate or use a hardware keyboard to type here.'),
    ).toBeInTheDocument();
  });

  it('renders a not-available message for an unknown session', () => {
    const client = new TestClient();
    renderSession(client, 'cs_ffffffffffffffff');
    expect(screen.getByText('Not available yet.')).toBeInTheDocument();
  });

  it('shows — on the header ring without a context window and a percentage with one', async () => {
    const client = new TestClient();
    renderSession(client, ROOT);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(1000),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_per_s: 42,
          context_tokens: 1200,
        },
      }),
    ]);

    expect(
      screen.getByRole('img', { name: 'example-project · aaaa: —% of context used' }),
    ).toBeInTheDocument();
    expect(screen.queryByText('0%')).not.toBeInTheDocument();

    await emitAll(client, [
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(2000),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_per_s: 42,
          context_tokens: 50000,
          context_window: 200000,
        },
      }),
    ]);
    expect(
      screen.getByRole('img', { name: 'example-project · aaaa: 25% of context used' }),
    ).toBeInTheDocument();
  });

  it('opens the session and node pickers in a bottom sheet', async () => {
    const client = new TestClient();
    renderSession(client, ROOT);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      toolStart(ROOT, 'Bash', { command: 'pytest' }, 't1', 1000),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'Sessions and nodes' }));
    const sheet = screen.getByRole('dialog', { name: 'Sessions and nodes' });
    expect(within(sheet).getByRole('button', { name: /^Session:/ })).toBeInTheDocument();
    expect(within(sheet).getByRole('button', { name: /^Node:/ })).toBeInTheDocument();
  });

  it('shows — tok/s in the running line when no model rate is reported', async () => {
    const client = new TestClient();
    renderSession(client, ROOT);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      toolStart(ROOT, 'Bash', { command: 'pytest' }, 't1', 1000),
    ]);

    expect(screen.getByText('Running pytest · — tok/s')).toBeInTheDocument();
  });
});

describe('PhoneSessions', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    setPhoneViewport();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders running and past tabs with expandable rows and actions', async () => {
    const client = new TestClient();
    renderSessions(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      prompt(ROOT, 'Fix the build', 1000),
      modelResponse(ROOT, {
        tokensIn: 100,
        tokensOut: 50,
        contextTokens: 62,
        contextWindow: 100,
        offsetMs: 2000,
      }),
      turnEnd(ROOT, 'The build is clean.', 3000),
      sessionStart(PAST, { harness: 'hermes', model: 'deepseek-v3', ts: ts(4000) }),
      prompt(PAST, 'Bump vLLM', 5000),
      turnEnd(PAST, 'Bumped.', 6000),
      sessionEnd(PAST, 7000),
    ]);

    expect(screen.getByRole('button', { name: 'Running · 1' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    expect(screen.getByRole('button', { name: 'Past' })).toHaveAttribute('aria-pressed', 'false');

    expect(screen.getByText('Fix the build')).toBeInTheDocument();
    expect(screen.getByText('laptop · /work/example-project')).toBeInTheDocument();
    expect(screen.getByText('running')).toBeInTheDocument();
    expect(screen.getByText('The build is clean.')).toBeInTheDocument();
    expect(screen.getByText('1 turn · 150 tokens · 62% context')).toBeInTheDocument();

    const transcript = screen.getByRole('link', { name: /Transcript for Fix the build/ });
    expect(transcript).toHaveAttribute('href', `#/sessions/${ROOT}`);
    expect(screen.getByRole('link', { name: 'Open' })).toHaveAttribute(
      'href',
      `#/sessions/${ROOT}`,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Past' }));
    expect(screen.getByRole('button', { name: 'Running · 1' })).toHaveAttribute(
      'aria-pressed',
      'false',
    );
    expect(screen.getByRole('button', { name: 'Past' })).toHaveAttribute('aria-pressed', 'true');

    expect(screen.getByText('Bump vLLM')).toBeInTheDocument();
    expect(screen.getByText('HE')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: /Bump vLLM/ }));
    expect(screen.getByText('Bumped.')).toBeInTheDocument();

    const resume = screen.getByRole('button', { name: 'Resume' });
    expect(resume).toBeDisabled();
    expect(resume).toHaveAttribute('aria-disabled', 'true');
    expect(screen.getByRole('link', { name: /Transcript for Bump vLLM/ })).toHaveAttribute(
      'href',
      `#/sessions/${PAST}`,
    );
  });

  it('shows the empty state before sessions arrive', () => {
    const client = new TestClient();
    renderSessions(client);
    expect(screen.getByText('No sessions yet.')).toBeInTheDocument();
  });

  it('omits missing token and context stats instead of showing zeros', async () => {
    const client = new TestClient();
    renderSessions(client);
    await emitAll(client, [
      sessionStart(ROOT, { model: 'claude-opus-5-5' }),
      prompt(ROOT, 'Say hi', 1000),
      makeEvent({
        kind: 'model.response',
        session: ROOT,
        ts: ts(2000),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_in: 0,
          tokens_out: 0,
          context_tokens: 0,
          context_window: 0,
        },
      }),
      turnEnd(ROOT, 'Hi.', 3000),
    ]);

    expect(screen.getByText('1 turn')).toBeInTheDocument();
    expect(screen.queryByText(/0 tokens/)).not.toBeInTheDocument();
    expect(screen.queryByText(/0% context/)).not.toBeInTheDocument();
  });
});

describe('PhoneMachines', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    setPhoneViewport();
    localStorage.clear();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    localStorage.clear();
  });

  it('renders the warning banner and machine cards with phone temperature colours', async () => {
    const client = new TestClient();
    renderMachines(client);
    await emitAll(client, [
      metric('laptop', 'cpu_percent', 30, '%'),
      metric('laptop', 'memory_gb', 12, 'GB'),
      metric('laptop', 'gpu_percent', 4, '%'),
      metric('laptop', 'temperature_c', 74, '°C'),
      metric('laptop', 'power_w', 38, 'W'),
      metric('spark-01', 'cpu_percent', 20, '%'),
      metric('spark-01', 'memory_gb', 40, 'GB'),
      metric('spark-01', 'gpu_percent', 60, '%'),
      metric('spark-01', 'temperature_c', 82, '°C'),
      metric('spark-01', 'power_w', 90, 'W'),
      sessionStart(ROOT),
      sessionStart(CHILD, { parent: ROOT, ts: ts(1000) }),
    ]);

    expect(screen.getByRole('heading', { name: 'Machines' })).toBeInTheDocument();
    expect(screen.getByText('updated every 5 s')).toBeInTheDocument();

    expect(screen.getByRole('status')).toHaveTextContent(
      'spark-01 GPU at 82°C under load. Fine, but warmer than usual.',
    );

    const laptop = screen.getByRole('region', { name: 'laptop' });
    expect(laptop).toHaveTextContent('38 W · 74°C');
    expect(laptop).toHaveTextContent('12 / 32 GB');
    expect(laptop).toHaveTextContent('2 sessions · 1 delegated job');
    const warm = laptop.querySelector(`.${machinesStyles.tempWarm ?? ''}`);
    expect(warm).not.toBeNull();

    const spark = screen.getByRole('region', { name: 'spark-01' });
    expect(spark).toHaveTextContent('90 W · 82°C');
    expect(spark).toHaveTextContent('40 / 128 GB');
    const hot = spark.querySelector(`.${machinesStyles.tempHot ?? ''}`);
    expect(hot).not.toBeNull();
  });

  it('shows dashes for missing power and temperature instead of zeros', async () => {
    const client = new TestClient();
    renderMachines(client);
    await emitAll(client, [metric('laptop', 'cpu_percent', 10, '%')]);

    const laptop = screen.getByRole('region', { name: 'laptop' });
    expect(laptop).toHaveTextContent('— · —');
    expect(laptop).not.toHaveTextContent('0 W');
    expect(laptop).not.toHaveTextContent('0°C');
    expect(screen.queryByText(/updated every 2 s/)).not.toBeInTheDocument();
  });
});

describe('PhoneMachines paired machines', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    setPhoneViewport();
    localStorage.clear();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    localStorage.clear();
  });

  it('lists paired machines below the hardware cards with last seen and controls', async () => {
    const client = new TestClient();
    client.machineList = pairedMachines();
    renderMachines(client);
    await emitAll(client, [
      metric('laptop', 'cpu_percent', 30, '%'),
      metric('laptop', 'temperature_c', 61, '°C'),
    ]);

    expect(screen.getByRole('heading', { name: 'Paired machines' })).toBeInTheDocument();
    const paired = screen.getByRole('region', { name: 'Paired machines' });
    expect(within(paired).getByText('laptop')).toBeInTheDocument();
    expect(within(paired).getByText('spark-02')).toBeInTheDocument();
    expect(within(paired).getByText('hub')).toBeInTheDocument();
    expect(within(paired).getByText('4 min ago')).toBeInTheDocument();
    expect(within(paired).getAllByText('paired 2026-10-25').length).toBeGreaterThanOrEqual(1);

    // Revoked machines are hidden by default; the toggle reveals them.
    expect(within(paired).queryByText('old-desktop')).not.toBeInTheDocument();
    const showRevoked = within(paired).getByRole('button', { name: 'Show revoked (1)' });
    expect(showRevoked).toHaveAttribute('aria-pressed', 'false');
    fireEvent.click(showRevoked);
    expect(within(paired).getByText('old-desktop')).toBeInTheDocument();
    expect(within(paired).getByText('12 days ago')).toBeInTheDocument();
    expect(within(paired).getByRole('button', { name: 'Revoke old-desktop' })).toBeDisabled();
    expect(within(paired).getByRole('button', { name: 'Revoke old-desktop' })).toHaveTextContent(
      'Revoked',
    );
    expect(within(paired).getByRole('button', { name: 'Remove old-desktop' })).toBeInTheDocument();
    expect(showRevoked).toHaveTextContent('Hide revoked');
    expect(
      within(paired).queryByRole('switch', { name: 'Terminal access for old-desktop' }),
    ).not.toBeInTheDocument();

    expect(
      within(paired).getByRole('switch', { name: 'Terminal access for laptop' }),
    ).toHaveAttribute('aria-checked', 'true');
    expect(
      within(paired).getByRole('switch', { name: 'Terminal access for spark-02' }),
    ).toHaveAttribute('aria-checked', 'false');
    expect(
      within(paired).queryByRole('switch', { name: 'Terminal access for hub' }),
    ).not.toBeInTheDocument();

    expect(within(paired).queryByRole('button', { name: 'Revoke hub' })).not.toBeInTheDocument();
    expect(within(paired).getAllByText('internal service')).toHaveLength(1);
  });

  it('toggles terminal access and revokes a machine with a confirm step', async () => {
    const client = new TestClient();
    client.machineList = pairedMachines();
    renderMachines(client);
    await settle();

    await act(async () => {
      fireEvent.click(screen.getByRole('switch', { name: 'Terminal access for spark-02' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.terminalCalls).toEqual([{ name: 'spark-02', allowed: true }]);
    await settle();
    expect(screen.getByRole('switch', { name: 'Terminal access for spark-02' })).toHaveAttribute(
      'aria-checked',
      'true',
    );

    fireEvent.click(screen.getByRole('button', { name: 'Revoke laptop' }));
    expect(screen.getByText('Revoke laptop?')).toBeInTheDocument();

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Confirm revoking laptop' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.revokeCalls).toEqual(['laptop']);
    await settle();
    expect(screen.queryByText('laptop')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Show revoked (2)' })).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Show revoked (2)' }));
    expect(screen.getByRole('button', { name: 'Revoke laptop' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Revoke laptop' })).toHaveTextContent('Revoked');
  });

  it('shows revoke failures inline', async () => {
    const cases: readonly (readonly [HubFailure, string])[] = [
      [{ kind: 'unauthorized' }, 'Your session expired. Sign in again.'],
      [{ kind: 'not_found' }, 'This machine is no longer paired.'],
      [{ kind: 'conflict' }, "Internal machines can't be revoked here."],
      [{ kind: 'network' }, "Couldn't revoke the machine. Check the connection and try again."],
    ];

    for (const [failure, message] of cases) {
      const client = new TestClient();
      client.machineList = pairedMachines();
      client.revokeFailure = failure;
      const view = renderMachines(client);
      await settle();

      fireEvent.click(screen.getByRole('button', { name: 'Revoke laptop' }));
      await act(async () => {
        fireEvent.click(screen.getByRole('button', { name: 'Confirm revoking laptop' }));
        await Promise.resolve();
        await Promise.resolve();
      });

      expect(screen.getByRole('alert')).toHaveTextContent(message);
      view.unmount();
    }
  });

  it('shows a terminal toggle failure inline', async () => {
    const client = new TestClient();
    client.machineList = pairedMachines();
    client.terminalFailure = { kind: 'network' };
    renderMachines(client);
    await settle();

    await act(async () => {
      fireEvent.click(screen.getByRole('switch', { name: 'Terminal access for spark-02' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(screen.getByRole('alert')).toHaveTextContent(
      "Couldn't change terminal access. Check the connection and try again.",
    );
  });

  it('polls pair requests every five seconds and machines every fifteen seconds while visible, and pauses while hidden', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get');
    visibility.mockReturnValue('visible');
    const client = new TestClient();
    client.machineList = pairedMachines();
    renderMachines(client);
    await settle();

    expect(client.pairRequestCalls).toBe(1);
    expect(client.machineCalls).toBe(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(client.pairRequestCalls).toBe(2);
    expect(client.machineCalls).toBe(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(client.pairRequestCalls).toBe(4);
    expect(client.machineCalls).toBe(2);

    visibility.mockReturnValue('hidden');
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'));
      await Promise.resolve();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(client.pairRequestCalls).toBe(4);
    expect(client.machineCalls).toBe(2);

    visibility.mockReturnValue('visible');
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'));
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(client.pairRequestCalls).toBe(5);
    expect(client.machineCalls).toBe(3);
  });
});

describe('PhoneSession terminal access', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    setPhoneViewport();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('offers to turn terminal access on and opens the channel after confirming', async () => {
    const client = new TestClient();
    client.terminalAccessAllowed = false;
    renderSession(client, ROOT);
    await emitAll(client, [sessionStart(ROOT, { model: 'claude-opus-5-5' })]);

    fireEvent.click(screen.getByRole('button', { name: 'Terminal' }));
    expect(screen.getByText(/Terminal access is off for laptop\./)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Turn on' }));
    expect(
      screen.getByText("Allow typing into laptop's sessions from the browser?"),
    ).toBeInTheDocument();

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Allow' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.terminalCalls).toEqual([{ name: 'laptop', allowed: true }]);
    await settle();
    expect(screen.queryByText(/Terminal access is off for laptop\./)).not.toBeInTheDocument();
    expect(client.channels.length).toBeGreaterThanOrEqual(1);
    expect(client.channels[client.channels.length - 1]?.state()).toBe('open');
  });

  it('shows a failed turn-on inline and keeps the confirm step', async () => {
    const client = new TestClient();
    client.terminalAccessAllowed = false;
    client.terminalFailure = { kind: 'network' };
    renderSession(client, ROOT);
    await emitAll(client, [sessionStart(ROOT, { model: 'claude-opus-5-5' })]);

    fireEvent.click(screen.getByRole('button', { name: 'Terminal' }));
    fireEvent.click(screen.getByRole('button', { name: 'Turn on' }));

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Allow' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(screen.getByRole('alert')).toHaveTextContent(
      "Couldn't change terminal access. Check the connection and try again.",
    );
    expect(
      screen.getByText("Allow typing into laptop's sessions from the browser?"),
    ).toBeInTheDocument();
  });
});

describe('PhoneShell', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextIndex = 0;
    setPhoneViewport();
    window.location.hash = '#/';
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    window.location.hash = '';
  });

  it('passes the pending approval count to the bottom navigation', async () => {
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <PhoneShell />
      </HubProvider>,
    );
    await emitAll(client, [sessionStart(ROOT), approvalRequest(ROOT, 1000)]);

    const nav = screen.getByRole('navigation', { name: 'Main' });
    expect(within(nav).getByLabelText('1 waiting')).toHaveTextContent('1');
  });

  it('renders the approvals screen at #/approvals', async () => {
    window.location.hash = '#/approvals';
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <PhoneShell />
      </HubProvider>,
    );
    await emitAll(client, [sessionStart(ROOT), richApprovalRequest(ROOT, 'a1', 1000)]);

    expect(screen.getByRole('heading', { name: 'Approvals' })).toBeInTheDocument();
    expect(screen.getByText('1 waiting')).toBeInTheDocument();
    expect(screen.getByRole('region', { name: 'Pending approval' })).toBeInTheDocument();
  });
});
