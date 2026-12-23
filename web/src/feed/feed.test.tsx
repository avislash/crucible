import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import { MockHub } from '../api/mock/mockHub';
import { Inspector } from '../inspector/Inspector';
import { EventStore } from '../state/eventStore';
import { HubProvider } from '../state/hub';
import { SelectionProvider } from '../state/SelectionProvider';
import { FEED_LIMIT, type FeedGapItem, type FeedRowItem } from './derive';
import { FeedPanel } from './FeedPanel';
import { FeedRow } from './FeedRow';
import rowStyles from './FeedRow.module.css';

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
    session: 'cs_0123456789abcdef',
    parent_session: null,
    harness: 'claude-code',
    kind: 'tool.start',
    source: 'claude',
    target: 'Bash',
    data: {},
    ...overrides,
  };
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

const baseRow: FeedRowItem = {
  kind: 'row',
  key: 'evt_row_1',
  at: '2026-11-24T14:02:12.000Z',
  session: 'cs_0123456789abcdef',
  agent: 'Claude Code · 0123',
  type: { label: 'bash', tone: 'bash' },
  command: 'go test ./...',
  route: 'laptop',
  result: { text: 'ok', color: 'ok' },
  turnId: 'p1',
  nodes: [],
  approvalKey: null,
};

describe('FeedRow', () => {
  it('renders the badge label, agent, command, route and result', () => {
    render(
      <ol>
        <FeedRow item={baseRow} />
      </ol>,
    );

    expect(screen.getByText('bash')).toBeInTheDocument();
    expect(screen.getByText('Claude Code · 0123')).toBeInTheDocument();

    const command = screen.getByText('go test ./...');
    expect(command).toHaveAttribute('title', 'go test ./...');
    expect(screen.getByText('laptop')).toBeInTheDocument();
    expect(screen.getByText('ok')).toBeInTheDocument();
  });

  it('uses the ok result color class', () => {
    render(
      <ol>
        <FeedRow item={baseRow} />
      </ol>,
    );

    const resultClass = rowStyles.resultOk ?? '';
    expect(resultClass).not.toBe('');
    expect(screen.getByText('ok').className).toContain(resultClass);
  });

  it('uses the danger result color class', () => {
    const item: FeedRowItem = {
      ...baseRow,
      key: 'evt_row_2',
      result: { text: 'failed', color: 'danger' },
    };
    render(
      <ol>
        <FeedRow item={item} />
      </ol>,
    );

    const resultClass = rowStyles.resultDanger ?? '';
    expect(resultClass).not.toBe('');
    expect(screen.getByText('failed').className).toContain(resultClass);
  });

  it('uses the muted result color class', () => {
    const item: FeedRowItem = {
      ...baseRow,
      key: 'evt_row_3',
      result: { text: 'interrupted', color: 'muted' },
    };
    render(
      <ol>
        <FeedRow item={item} />
      </ol>,
    );

    const resultClass = rowStyles.resultMuted ?? '';
    expect(resultClass).not.toBe('');
    expect(screen.getByText('interrupted').className).toContain(resultClass);
  });

  it('renders a gap row with its detail', () => {
    const item: FeedGapItem = {
      kind: 'gap',
      key: 'evt_gap',
      at: '2026-11-24T14:02:12.000Z',
      text: '~3 min of events lost',
      detail: '12 events · queue',
    };

    render(
      <ol>
        <FeedRow item={item} />
      </ol>,
    );

    expect(screen.getByText('~3 min of events lost')).toBeInTheDocument();
    expect(screen.getByText('12 events · queue')).toBeInTheDocument();
  });

  it('renders an unrecorded gap warning in amber and opens it in the inspector', () => {
    const onInspect = vi.fn();
    const item: FeedGapItem = {
      kind: 'gap',
      key: 'evt_gap_warning',
      at: '2026-11-24T14:02:12.000Z',
      text: 'model call not recorded · machine token not accepted · ×3',
      detail: 'claude-opus-5-5 · turn · 12345 bytes',
      warning: true,
      agent: 'Claude Code · 0123',
      nodes: ['hub'],
      failureId: 'evt_gap_warning',
    };

    render(
      <ol>
        <FeedRow item={item} onInspect={onInspect} />
      </ol>,
    );

    const button = screen.getByRole('button', {
      name: 'model call not recorded · machine token not accepted · ×3',
    });
    expect(button.closest('li')).toHaveAttribute('data-tone', 'warn');
    expect(screen.getByText(item.text).className).toContain(rowStyles.gapText ?? '');
    expect(screen.getByText('Claude Code · 0123')).toBeInTheDocument();

    fireEvent.click(button);
    expect(onInspect).toHaveBeenCalledWith(item.key);
  });

  it('renders markup in a command as text', () => {
    const item: FeedRowItem = {
      ...baseRow,
      key: 'evt_html',
      command: '<b>x</b>',
    };

    const { container } = render(
      <ol>
        <FeedRow item={item} />
      </ol>,
    );

    expect(screen.getByText('<b>x</b>')).toBeInTheDocument();
    expect(container.querySelector('b')).toBeNull();
  });
});

describe('FeedPanel approvals', () => {
  it('selects a held feed row and decides it from the inspector', async () => {
    vi.useFakeTimers();
    const hub = new MockHub({ loop: false });

    render(
      <HubProvider client={hub}>
        <SelectionProvider>
          <FeedPanel />
          <Inspector />
        </SelectionProvider>
      </HubProvider>,
    );

    await act(async () => {
      hub.inject(makeEvent({ kind: 'session.start', data: { model: 'claude-opus-5-5' } }));
      hub.inject(
        makeEvent({
          kind: 'approval.request',
          target: 'Bash',
          data: {
            approval_id: 'a1',
            action: 'run-bash',
            rule: 'bash-allowlist',
            tool: 'Bash',
            repository: 'example/crucible',
            branch: 'bump-vllm',
            reason: 'Branch is ready.',
          },
        }),
      );
      await Promise.resolve();
    });

    expect(screen.getByText('held · needs approval')).toBeInTheDocument();

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: /held · needs approval/ }));
      await Promise.resolve();
    });

    const card = screen.getByRole('region', { name: 'Pending approval' });
    expect(within(card).getByText('Held by rule: bash-allowlist')).toBeInTheDocument();
    expect(within(card).getByText('run-bash')).toBeInTheDocument();
    expect(within(card).getByText('example/crucible')).toBeInTheDocument();
    expect(within(card).getByText(/Branch is ready\./)).toBeInTheDocument();
    expect(within(card).getByRole('button', { name: 'Deny' })).toBeEnabled();
    expect(within(card).getByRole('button', { name: 'Approve' })).toBeEnabled();

    await act(async () => {
      fireEvent.click(within(card).getByRole('button', { name: 'Approve' }));
      await Promise.resolve();
    });

    const decidedCard = screen.getByRole('region', { name: 'Approval' });
    expect(within(decidedCard).getByText('Approved')).toBeInTheDocument();
    expect(within(decidedCard).getByText('Claude Code · 0123 · by you')).toBeInTheDocument();
    expect(screen.getByText('approved')).toBeInTheDocument();

    hub.close();
  });
});

describe('FeedPanel', () => {
  it('includes an unrecorded warning in Failures and opens its details in the inspector', async () => {
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <SelectionProvider>
          <FeedPanel />
          <Inspector />
        </SelectionProvider>
      </HubProvider>,
    );

    const warningText =
      'model call not recorded · crucible service on laptop needs a restart or update · ×50';
    await act(async () => {
      client.emit(
        makeEvent({
          kind: 'gap',
          session: null,
          source: 'gateway',
          machine: 'laptop|unknown',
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
      );
      await Promise.resolve();
    });

    const warning = await screen.findByText(warningText);
    expect(warning.closest('li')).toHaveAttribute('data-tone', 'warn');

    fireEvent.click(screen.getByRole('button', { name: 'Failures' }));
    expect(await screen.findByText(warningText)).toBeInTheDocument();
    expect(screen.getByText('failed calls · 1 of 1')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: warningText }));
    expect(await screen.findByText('model call not recorded')).toBeInTheDocument();
    expect(screen.getByText('missing_token')).toBeInTheDocument();
    expect(screen.getByText('claude-opus-5-5')).toBeInTheDocument();
    expect(screen.getByText('50')).toBeInTheDocument();
    expect(screen.getByText('12345')).toBeInTheDocument();
  });

  it('shows the empty card before any events', () => {
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <SelectionProvider>
          <FeedPanel />
        </SelectionProvider>
      </HubProvider>,
    );

    expect(screen.getByText('all agents · last 0')).toBeInTheDocument();
    expect(screen.getByText('Feed')).toBeInTheDocument();
    expect(screen.getByText('Commands appear here as agents run them.')).toBeInTheDocument();
  });

  it('shows the older-events note when the store evicts', async () => {
    const client = new TestClient();
    const store = new EventStore({ capacity: 2 });
    render(
      <HubProvider client={client} store={store}>
        <SelectionProvider>
          <FeedPanel />
        </SelectionProvider>
      </HubProvider>,
    );

    await act(async () => {
      for (let index = 0; index < 3; index += 1) {
        client.emit(
          makeEvent({
            data: {
              tool: 'Bash',
              input: { command: `go test ${index}` },
              prompt_id: 'p1',
            },
          }),
        );
      }
      await Promise.resolve();
    });

    expect(await screen.findByText('Older events not shown (1 dropped)')).toBeInTheDocument();
  });

  it('renders at most FEED_LIMIT items and reports the count', async () => {
    const client = new TestClient();
    render(
      <HubProvider client={client}>
        <SelectionProvider>
          <FeedPanel />
        </SelectionProvider>
      </HubProvider>,
    );

    await act(async () => {
      for (let index = 0; index < FEED_LIMIT + 1; index += 1) {
        client.emit(
          makeEvent({
            data: {
              tool: 'Bash',
              input: { command: `go test ${index}` },
              prompt_id: 'p1',
            },
          }),
        );
      }
      await Promise.resolve();
    });

    await waitFor(() => {
      expect(screen.getByText(`all agents · last ${FEED_LIMIT}`)).toBeInTheDocument();
    });
    expect(screen.getAllByRole('listitem')).toHaveLength(FEED_LIMIT);
    expect(screen.getByText(`go test ${FEED_LIMIT}`)).toBeInTheDocument();
  });
});

afterEach(() => {
  vi.clearAllTimers();
  vi.useRealTimers();
});
