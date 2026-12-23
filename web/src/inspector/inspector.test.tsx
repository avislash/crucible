import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import { HubProvider } from '../state/hub';
import type { NodeRef } from '../state/nodes';
import { InspectorDetail } from './InspectorDetail';
import { InspectorOverview } from './InspectorOverview';
import styles from './Inspector.module.css';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const SESSION = 'cs_0123456789abcdef';
const OTHER_SESSION = 'cs_1111111111111111';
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
    kind: 'prompt',
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  };
}

class TestClient implements HubClient {
  readonly name = 'test';
  private readonly statusValue: HubStatus = 'live';
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly statusListeners = new Set<(status: HubStatus) => void>();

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
    throw new Error(`terminal ${session} is not used in this test`);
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

const AGENT: NodeRef = { kind: 'agent', session: SESSION };
const OTHER_AGENT: NodeRef = { kind: 'agent', session: OTHER_SESSION };
const HUB: NodeRef = { kind: 'hub' };

describe('InspectorOverview', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE_TIME));
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders rates, calls and held approvals', async () => {
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <InspectorOverview />
      </HubProvider>,
    );

    await emitAll(client, [
      makeEvent({
        ts: new Date(BASE_TIME - 1000).toISOString(),
        kind: 'model.response',
        data: { provider: 'anthropic', tokens_per_s: 54.2 },
      }),
      makeEvent({
        ts: new Date(BASE_TIME - 2000).toISOString(),
        kind: 'model.request',
        data: {},
      }),
      makeEvent({
        ts: new Date(BASE_TIME - 3000).toISOString(),
        kind: 'approval.request',
        data: { approval_id: 'a1', action: 'run-bash', tool: 'Bash' },
      }),
    ]);

    const anthropic = screen.getByText('Anthropic').parentElement;
    const deepseek = screen.getByText('DeepSeek · Sparks').parentElement;
    const calls = screen.getByText('Model calls / min').parentElement;
    const held = screen.getByText('Held for approval').parentElement;
    expect(anthropic).not.toBeNull();
    expect(deepseek).not.toBeNull();
    expect(calls).not.toBeNull();
    expect(held).not.toBeNull();
    if (anthropic === null || deepseek === null || calls === null || held === null) {
      return;
    }

    expect(anthropic).toHaveTextContent('54 tok/s');
    expect(within(anthropic).getByText('tok/s')).toBeInTheDocument();
    expect(within(deepseek).getByText('—')).toBeInTheDocument();
    expect(within(calls).getByText('1')).toBeInTheDocument();
    expect(within(held).getByText('1')).toBeInTheDocument();
    expect(within(held).getByText('1').className).toContain(styles.dangerValue ?? '');
  });

  it('shows dashes and zeroes with no events', () => {
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <InspectorOverview />
      </HubProvider>,
    );

    const anthropic = screen.getByText('Anthropic').parentElement;
    const deepseek = screen.getByText('DeepSeek · Sparks').parentElement;
    const calls = screen.getByText('Model calls / min').parentElement;
    const held = screen.getByText('Held for approval').parentElement;
    expect(anthropic).not.toBeNull();
    expect(deepseek).not.toBeNull();
    expect(calls).not.toBeNull();
    expect(held).not.toBeNull();
    if (anthropic === null || deepseek === null || calls === null || held === null) {
      return;
    }

    expect(within(anthropic).getByText('—')).toBeInTheDocument();
    expect(within(deepseek).getByText('—')).toBeInTheDocument();
    expect(within(calls).getByText('0')).toBeInTheDocument();
    expect(within(held).getByText('0')).toBeInTheDocument();
    expect(within(held).getByText('0').className).not.toContain(styles.dangerValue ?? '');
  });
});

describe('InspectorDetail', () => {
  it('renders the title, kind line, rows and IO items', async () => {
    const client = new TestClient();
    const { container } = render(
      <HubProvider client={client}>
        <InspectorDetail node={AGENT} />
      </HubProvider>,
    );

    await emitAll(client, [
      makeEvent({ kind: 'session.start', data: { model: 'claude-opus-5-5' } }),
      makeEvent({ kind: 'prompt', data: { prompt: 'Fix the build.', origin: 'user' } }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 't1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: {
          tool: 'Bash',
          tool_use_id: 't1',
          output: 'ok',
          duration_ms: 1400,
          prompt_id: 'p1',
        },
      }),
    ]);

    expect(screen.getByText('Claude Code · 0123')).toBeInTheDocument();
    expect(screen.getByText('Agent · Claude Code · laptop')).toBeInTheDocument();
    expect(screen.getByText('Model')).toBeInTheDocument();
    expect(screen.getByText('claude-opus-5-5')).toBeInTheDocument();

    expect(screen.getByText('you')).toBeInTheDocument();
    expect(screen.getByText('→ Shell')).toBeInTheDocument();
    expect(screen.getByText('← Shell')).toBeInTheDocument();
    expect(screen.getAllByText('IN')).toHaveLength(2);
    expect(screen.getAllByText('OUT')).toHaveLength(1);

    const times = container.querySelectorAll('time');
    expect(times).toHaveLength(3);
    expect(times[0]?.getAttribute('datetime')).toBeDefined();
  });

  it('filters inputs and outputs and resets to All on node change', async () => {
    const client = new TestClient();
    const { rerender } = render(
      <HubProvider client={client}>
        <InspectorDetail node={AGENT} />
      </HubProvider>,
    );

    await emitAll(client, [
      makeEvent({ kind: 'prompt', data: { prompt: 'Fix the build.', origin: 'user' } }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: 't1',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        session: OTHER_SESSION,
        kind: 'prompt',
        data: { prompt: 'Other work.', origin: 'user' },
      }),
    ]);

    const all = screen.getByRole('button', { name: 'All' });
    const inputs = screen.getByRole('button', { name: 'Inputs' });
    const outputs = screen.getByRole('button', { name: 'Outputs' });

    expect(all).toHaveAttribute('aria-pressed', 'true');
    expect(inputs).toHaveAttribute('aria-pressed', 'false');
    expect(outputs).toHaveAttribute('aria-pressed', 'false');

    await userEvent.click(inputs);
    expect(inputs).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByText('Fix the build.')).toBeInTheDocument();
    expect(screen.queryByText('go test ./...')).not.toBeInTheDocument();

    await userEvent.click(outputs);
    expect(outputs).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByText('go test ./...')).toBeInTheDocument();
    expect(screen.queryByText('Fix the build.')).not.toBeInTheDocument();

    rerender(
      <HubProvider client={client}>
        <InspectorDetail node={OTHER_AGENT} />
      </HubProvider>,
    );

    expect(screen.getByRole('button', { name: 'All' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('button', { name: 'Outputs' })).toHaveAttribute(
      'aria-pressed',
      'false',
    );
    expect(screen.getByText('Other work.')).toBeInTheDocument();

    rerender(
      <HubProvider client={client}>
        <InspectorDetail node={AGENT} />
      </HubProvider>,
    );

    expect(screen.getByRole('button', { name: 'All' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('button', { name: 'Outputs' })).toHaveAttribute(
      'aria-pressed',
      'false',
    );
  });

  it('renders markup in IO text as text', async () => {
    const client = new TestClient();
    const { container } = render(
      <HubProvider client={client}>
        <InspectorDetail node={AGENT} />
      </HubProvider>,
    );

    await emitAll(client, [
      makeEvent({ kind: 'prompt', data: { prompt: '<b>x</b>', origin: 'user' } }),
    ]);

    expect(screen.getByText('<b>x</b>')).toBeInTheDocument();
    expect(container.querySelector('b')).toBeNull();
  });

  it('shows the empty IO message when there is nothing to show', () => {
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <InspectorDetail node={HUB} />
      </HubProvider>,
    );

    expect(screen.getByText('No inputs or outputs yet.')).toBeInTheDocument();
  });
});
