import { act, fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import type { ReactElement } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import { LiveMap } from '../map/LiveMap';
import {
  CLEARED_FAILURES_STORAGE_KEY,
  clearAllClearedFailuresForTests,
  reloadClearedFailuresForTests,
} from '../state/clearedFailures';
import { HubProvider } from '../state/hub';
import { SelectionProvider } from '../state/SelectionProvider';
import { useSelection } from '../state/selection';
import { FeedPanel } from './FeedPanel';
import { FeedRow } from './FeedRow';
import rowStyles from './FeedRow.module.css';
import type { FeedRowItem } from './derive';

const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const OTHER = 'cs_bbbbbbbbbbbbbbbb';
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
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
    ts: new Date(Date.now() - 1000 + index).toISOString(),
    machine: 'laptop',
    session: ROOT,
    parent_session: null,
    harness: 'claude-code',
    kind: 'session.start',
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  };
}

function failurePair(
  session: string,
  toolUseId: string,
  command: string,
): { readonly events: readonly unknown[]; readonly endId: string } {
  const start = makeEvent({
    session,
    kind: 'tool.start',
    target: 'Bash',
    data: { tool: 'Bash', tool_use_id: toolUseId, input: { command } },
  });
  const end = makeEvent({
    session,
    kind: 'tool.end',
    target: 'Bash',
    data: { tool: 'Bash', tool_use_id: toolUseId, error: 'exit 1' },
  });
  return { events: [start, end], endId: String(end.id) };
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
    throw new Error(`terminal ${session} is not used`);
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
    // always live
  }

  catchingUp(): boolean {
    return false;
  }

  onCatchingUp(): Unsubscribe {
    return () => {
      // never catches up
    };
  }

  authRequired(): boolean {
    return false;
  }

  onAuthRequired(): Unsubscribe {
    return () => {
      // always signed in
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

function Probe(): ReactElement {
  const { select, showAllFailures } = useSelection();
  return (
    <div>
      <button
        type="button"
        onClick={() => {
          select({ kind: 'station', session: ROOT, station: 'shell' });
        }}
      >
        select shell
      </button>
      <button
        type="button"
        onClick={() => {
          select({ kind: 'agent', session: ROOT });
        }}
      >
        select agent
      </button>
      <button type="button" onClick={showAllFailures}>
        show all failures
      </button>
    </div>
  );
}

async function emitAll(client: TestClient, raws: readonly unknown[]): Promise<void> {
  await act(async () => {
    for (const raw of raws) {
      client.emit(raw);
    }
    await Promise.resolve();
  });
}

function renderView(client: TestClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <SelectionProvider>
        <Probe />
        <LiveMap />
        <FeedPanel />
      </SelectionProvider>
    </HubProvider>,
  );
}

async function openShellFailures(client: TestClient, events: readonly unknown[]): Promise<void> {
  renderView(client);
  await emitAll(client, events);
  fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
  fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));
}

beforeEach(() => {
  localStorage.clear();
  clearAllClearedFailuresForTests();
});

afterEach(() => {
  localStorage.clear();
  clearAllClearedFailuresForTests();
});

describe('dismiss one failure with ×', () => {
  it('hides exactly one failure, updates the badge, picker and hidden count, and undo restores it', async () => {
    const first = failurePair(ROOT, 'f1', 'false');
    const second = failurePair(ROOT, 'f2', 'make build');
    const client = new TestClient();
    await openShellFailures(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      ...first.events,
      ...second.events,
    ]);

    expect(screen.getByRole('button', { name: '2 failures on Shell' })).toBeInTheDocument();
    expect(screen.getAllByRole('listitem')).toHaveLength(2);

    const dismiss = screen.getByRole('button', { name: 'Hide failure: false' });
    expect(dismiss.querySelector('svg')).not.toBeNull();
    fireEvent.click(dismiss);

    expect(screen.queryByText('false')).not.toBeInTheDocument();
    expect(screen.getByText('make build')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '1 failure on Shell' })).toBeInTheDocument();
    const toggle = screen.getByRole('button', { name: 'Show 1 hidden failures' });
    expect(toggle).toHaveTextContent('1 hidden');

    fireEvent.click(screen.getByRole('button', { name: 'Node: Shell' }));
    const listbox = screen.getByRole('listbox', { name: 'Nodes' });
    expect(within(listbox).getByRole('option', { name: /^Shell 1$/ })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Node: Shell' }));

    fireEvent.click(toggle);
    expect(screen.getByRole('button', { name: 'Hide 1 hidden failures' })).toBeInTheDocument();
    const restoredRow = screen.getByText('false').closest('li');
    expect(restoredRow).not.toBeNull();
    expect(restoredRow?.className).toContain(rowStyles.rowDimmed ?? '');

    fireEvent.click(screen.getByRole('button', { name: 'Undo hide: false' }));
    expect(screen.queryByRole('button', { name: 'Undo hide: false' })).not.toBeInTheDocument();
    const undimmedRow = screen.getByText('false').closest('li');
    expect(undimmedRow?.className).not.toContain(rowStyles.rowDimmed ?? '');
    expect(screen.getByRole('button', { name: '2 failures on Shell' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /hidden/ })).not.toBeInTheDocument();
  });

  it('persists a hidden failure across a reload', async () => {
    const first = failurePair(ROOT, 'f1', 'false');
    const second = failurePair(ROOT, 'f2', 'make build');
    const events = [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      ...first.events,
      ...second.events,
    ];
    const client = new TestClient();
    const view = renderView(client);
    await emitAll(client, events);
    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));

    fireEvent.click(screen.getByRole('button', { name: 'Hide failure: false' }));
    expect(localStorage.getItem(CLEARED_FAILURES_STORAGE_KEY)).toContain(first.endId);
    expect(screen.queryByText('false')).not.toBeInTheDocument();

    view.unmount();
    reloadClearedFailuresForTests();
    const secondClient = new TestClient();
    renderView(secondClient);
    await emitAll(secondClient, events);
    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));

    expect(screen.queryByText('false')).not.toBeInTheDocument();
    expect(screen.getByText('make build')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /1 hidden/ })).toBeInTheDocument();
  });

  it('uses the accessible name and works from the keyboard', async () => {
    const first = failurePair(ROOT, 'f1', 'false');
    const client = new TestClient();
    renderView(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      ...first.events,
    ]);
    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));

    const dismiss = screen.getByRole('button', { name: 'Hide failure: false' });
    const user = userEvent.setup();
    dismiss.focus();
    expect(dismiss).toHaveFocus();
    await user.keyboard('{Enter}');

    expect(screen.queryByText('false')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: /1 hidden/ })).toBeInTheDocument();
  });

  it('shows × only on failure rows, including in the all-nodes failures view', async () => {
    const shell = failurePair(ROOT, 'f1', 'false');
    const files = failurePair(OTHER, 'f2', 'make build');
    const client = new TestClient();
    renderView(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      makeEvent({ session: OTHER, data: { cwd: '/work/beta', model: 'claude-opus-5-5' } }),
      ...shell.events,
      ...files.events,
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'show all failures' }));
    expect(screen.queryByRole('button', { name: 'Hide' })).not.toBeInTheDocument();
    const dismissButtons = screen.getAllByRole('button', { name: /^Hide failure: / });
    expect(dismissButtons).toHaveLength(2);

    fireEvent.click(screen.getByRole('button', { name: 'Hide failure: false' }));
    expect(screen.queryByText('false')).not.toBeInTheDocument();
    expect(screen.getByText('make build')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /1 hidden/ })).toBeInTheDocument();
  });

  it('offers undo only for rows hidden with ×, not for a node-wide hide', async () => {
    const first = failurePair(ROOT, 'f1', 'false');
    const second = failurePair(ROOT, 'f2', 'make build');
    const client = new TestClient();
    await openShellFailures(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      ...first.events,
      ...second.events,
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'Hide failures on Shell' }));
    fireEvent.click(screen.getByRole('button', { name: /2 hidden/ }));

    expect(screen.getAllByRole('listitem')).toHaveLength(2);
    expect(screen.queryByRole('button', { name: /^Undo hide: / })).not.toBeInTheDocument();
    expect(screen.getByText('false').closest('li')?.className).toContain(rowStyles.rowDimmed ?? '');
  });

  it('uses hide wording with no visible clear text in the feed, map badge popup and dialog', async () => {
    const first = failurePair(ROOT, 'f1', 'false');
    const client = new TestClient();
    renderView(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      ...first.events,
    ]);

    fireEvent.click(screen.getByRole('button', { name: '1 failure on Shell' }));
    const popover = screen.getByRole('dialog', { name: 'Failures on Shell' });
    expect(popover).toHaveTextContent('Hide');
    expect(popover.textContent).not.toMatch(/clear/i);
    expect(screen.getByRole('button', { name: 'Hide failures on Shell' })).toBeInTheDocument();
    expect(document.body.textContent).not.toMatch(/clear/i);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · All nodes' }));
    fireEvent.click(screen.getByRole('button', { name: 'Hide all in alpha · aaaa' }));
    const dialog = screen.getByRole('alertdialog');
    expect(dialog.textContent).not.toMatch(/clear/i);
    expect(within(dialog).getByRole('button', { name: 'Hide all' })).toBeInTheDocument();
    expect(within(dialog).getByRole('button', { name: 'Cancel' })).toBeInTheDocument();
    expect(document.body.textContent).not.toMatch(/clear/i);
  });

  it('does not render × on a non-failure row', () => {
    const onDismiss = vi.fn();
    const okRow: FeedRowItem = {
      kind: 'row',
      key: 'evt_ok',
      at: '2026-11-24T14:02:12.000Z',
      session: ROOT,
      agent: 'Claude Code · aaaa',
      type: { label: 'bash', tone: 'bash' },
      command: 'go test ./...',
      route: 'laptop',
      result: { text: 'ok', color: 'ok' },
      turnId: 'p1',
      nodes: [],
      approvalKey: null,
    };
    const failedRow: FeedRowItem = {
      ...okRow,
      key: 'evt_failed',
      command: 'make build',
      result: { text: 'failed', color: 'danger' },
      failureId: 'evt_failed_end',
    };

    render(
      <ol>
        <FeedRow item={okRow} onDismiss={onDismiss} />
        <FeedRow item={failedRow} onDismiss={onDismiss} />
      </ol>,
    );

    expect(screen.getAllByRole('button', { name: /^Hide failure: / })).toHaveLength(1);
    expect(screen.getByRole('button', { name: 'Hide failure: make build' })).toBeInTheDocument();
  });
});
