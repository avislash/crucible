import { act, fireEvent, render, screen, within } from '@testing-library/react';
import type { ReactElement } from 'react';
import { describe, expect, it } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import { EventStore } from '../state/eventStore';
import { HubProvider } from '../state/hub';
import { nodeKey, type NodeRef } from '../state/nodes';
import { SelectionProvider } from '../state/SelectionProvider';
import { useSelection } from '../state/selection';
import { FeedPanel } from './FeedPanel';
import { PickerMenu, type PickerOption } from './PickerMenu';
import pickerStyles from './PickerMenu.module.css';

const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const ROOT_TWO = 'cs_bbbbbbbbbbbbbbbb';
const ROOT_THREE = 'cs_cccccccccccccccc';
const ROOT_FOUR = 'cs_dddddddddddddddd';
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
    ts: new Date(Date.now() - 60_000 + index).toISOString(),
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
  const { selected, select } = useSelection();
  const targets: readonly [string, NodeRef][] = [
    ['select shell', { kind: 'station', session: ROOT, station: 'shell' }],
    ['select files', { kind: 'station', session: ROOT, station: 'files' }],
    ['select agent', { kind: 'agent', session: ROOT }],
  ];
  return (
    <div>
      <span data-testid="selected">{selected === null ? 'none' : nodeKey(selected)}</span>
      {targets.map(([label, node]) => (
        <button
          key={label}
          type="button"
          onClick={() => {
            select(node);
          }}
        >
          {label}
        </button>
      ))}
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

function toolFailure(session: string, tool: string, id: string, offsetMs = 0): readonly unknown[] {
  return [
    makeEvent({
      session,
      kind: 'tool.start',
      target: tool,
      ts: new Date(Date.now() - 10_000 + offsetMs).toISOString(),
      data: { tool, tool_use_id: id, input: { command: 'false' } },
    }),
    makeEvent({
      session,
      kind: 'tool.end',
      target: tool,
      ts: new Date(Date.now() - 9_000 + offsetMs).toISOString(),
      data: { tool, tool_use_id: id, error: 'exit 1' },
    }),
  ];
}

function renderPanel(client: TestClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <SelectionProvider>
        <Probe />
        <FeedPanel />
      </SelectionProvider>
    </HubProvider>,
  );
}

describe('scoped failures', () => {
  it('shows only the selected node failures, labels the chip and keeps Hide', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      makeEvent({ session: ROOT_TWO, data: { cwd: '/work/beta', model: 'claude-opus-5-5' } }),
      ...toolFailure(ROOT, 'Bash', 'f1', 0),
      ...toolFailure(ROOT_TWO, 'Read', 'f2', 1),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    fireEvent.click(screen.getByRole('button', { name: /^Failures/ }));

    expect(screen.getByRole('button', { name: 'Failures · Shell' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    expect(screen.getByRole('button', { name: 'Hide failures on Shell' })).toBeInTheDocument();
    expect(screen.getByText('false')).toBeInTheDocument();
    expect(screen.getAllByText('failed')).toHaveLength(1);
  });

  it('shows every node failures read-only when nothing is selected', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      makeEvent({ session: ROOT_TWO, data: { cwd: '/work/beta', model: 'claude-opus-5-5' } }),
      ...toolFailure(ROOT, 'Bash', 'f1', 0),
      ...toolFailure(ROOT_TWO, 'Read', 'f2', 1),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'Failures' }));

    expect(screen.getByRole('button', { name: 'Failures' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    expect(
      screen.queryByRole('button', { name: 'Hide failures on Shell' }),
    ).not.toBeInTheDocument();
    expect(screen.getAllByText('failed')).toHaveLength(2);
  });

  it('turns the failures chip off again to show the node events', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'ok', input: { command: 'go test' } },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'ok' },
      }),
      ...toolFailure(ROOT, 'Bash', 'f1', 0),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    expect(screen.getByText('go test')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));
    expect(screen.queryByText('go test')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));
    expect(screen.getByText('go test')).toBeInTheDocument();
  });
});

describe('back navigation', () => {
  it('walks back from node failures to node events to all agents', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      ...toolFailure(ROOT, 'Bash', 'f1', 0),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));
    expect(screen.getByTestId('selected')).toHaveTextContent(`station:${ROOT}:shell`);

    fireEvent.click(screen.getByRole('button', { name: /^Back to / }));
    expect(screen.getByRole('button', { name: 'Failures · Shell' })).toHaveAttribute(
      'aria-pressed',
      'false',
    );
    expect(screen.getByRole('button', { name: 'Back to all agents' })).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Back to all agents' }));
    expect(screen.getByTestId('selected')).toHaveTextContent('none');
    expect(screen.getByText('all agents · last 1')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /^Back to / })).not.toBeInTheDocument();
  });
});

describe('session and node pickers', () => {
  it('lists root sessions and hidden sessions most recent first', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({
        session: ROOT,
        ts: new Date(Date.now() - 4000).toISOString(),
        data: { cwd: '/work/alpha' },
      }),
      makeEvent({
        session: ROOT_TWO,
        ts: new Date(Date.now() - 3000).toISOString(),
        data: { cwd: '/work/beta' },
      }),
      makeEvent({
        session: ROOT_THREE,
        ts: new Date(Date.now() - 2000).toISOString(),
        data: { cwd: '/work/gamma' },
      }),
      makeEvent({
        session: ROOT_FOUR,
        ts: new Date(Date.now() - 1000).toISOString(),
        data: { cwd: '/work/delta' },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    const trigger = screen.getByRole('button', { name: /^Session:/ });
    fireEvent.click(trigger);

    const listbox = screen.getByRole('listbox', { name: 'Sessions' });
    const options = within(listbox)
      .getAllByRole('option')
      .map((option) => option.textContent.replace(' ✓', '').trim());
    expect(options).toEqual([
      'delta · dddd now',
      'gamma · cccc now',
      'beta · bbbb now',
      'alpha · aaaa now',
    ]);
  });

  it('draws picker carets as SVG icons, including the Older group chevron', async () => {
    const client = new TestClient();
    renderPanel(client);
    const now = Date.now();
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha' } }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        ts: new Date(now - 31 * 60_000).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        ts: new Date(now - 31 * 60_000 + 100).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    const sessionTrigger = screen.getByRole('button', { name: 'Session: alpha · aaaa' });
    expect(sessionTrigger.querySelector('svg')).not.toBeNull();
    expect(sessionTrigger).not.toHaveTextContent('▾');

    const nodeTrigger = screen.getByRole('button', { name: 'Node: All nodes' });
    expect(nodeTrigger.querySelector('svg')).not.toBeNull();
    expect(nodeTrigger).not.toHaveTextContent('▾');
    fireEvent.click(nodeTrigger);

    const older = within(screen.getByRole('listbox', { name: 'Nodes' })).getByRole('button', {
      name: 'Older (1)',
    });
    expect(older.querySelector('svg')).not.toBeNull();
    expect(older).toHaveAttribute('aria-expanded', 'false');
    fireEvent.click(older);
    expect(older).toHaveAttribute('aria-expanded', 'true');
  });

  it('groups nodes by map kind in a fixed group order', async () => {
    const client = new TestClient();
    renderPanel(client);
    const now = Date.now();
    await emitAll(client, [
      makeEvent({
        session: ROOT,
        ts: new Date(now - 6000).toISOString(),
        data: { cwd: '/work/alpha' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'model.request',
        ts: new Date(now - 5000).toISOString(),
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          prompt_id: 'p1',
        },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        ts: new Date(now - 4000).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        ts: new Date(now - 3500).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Read',
        ts: new Date(now - 3000).toISOString(),
        data: { tool: 'Read', tool_use_id: 'r1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Read',
        ts: new Date(now - 2500).toISOString(),
        data: { tool: 'Read', tool_use_id: 'r1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'mcp__github__issue',
        ts: new Date(now - 2000).toISOString(),
        data: { tool: 'mcp__github__issue', tool_use_id: 'm1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'mcp__github__issue',
        ts: new Date(now - 1500).toISOString(),
        data: { tool: 'mcp__github__issue', tool_use_id: 'm1' },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    fireEvent.click(screen.getByRole('button', { name: 'Node: All nodes' }));
    const listbox = screen.getByRole('listbox', { name: 'Nodes' });

    expect(
      within(listbox)
        .getAllByRole('option')
        .map((option) => option.textContent.replace(' ✓', '').trim()),
    ).toEqual(['All nodes', 'Anthropic', 'Files', 'Shell', 'github']);

    const models = within(listbox).getByText('Models');
    const local = within(listbox).getByText('Local tools');
    const mcp = within(listbox).getByText('MCP servers');
    expect(models.compareDocumentPosition(local) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(local.compareDocumentPosition(mcp) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('shows red uncleared failure counts on nodes outside failures mode', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha' } }),
      ...toolFailure(ROOT, 'Bash', 'f1', 0),
      ...toolFailure(ROOT, 'Read', 'f2', 1),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    fireEvent.click(screen.getByRole('button', { name: 'Node: All nodes' }));
    const listbox = screen.getByRole('listbox', { name: 'Nodes' });

    const allNodes = within(listbox).getByRole('option', { name: 'All nodes 2' });
    expect(within(allNodes).getByText('2').className).toContain(pickerStyles.failureCount ?? '');
    const shell = within(listbox).getByRole('option', { name: 'Shell 1' });
    expect(within(shell).getByText('1').className).toContain(pickerStyles.failureCount ?? '');
  });

  it('matches failure counts to the list for one node and for the whole session', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha' } }),
      ...toolFailure(ROOT, 'Bash', 'f1', 0),
      ...toolFailure(ROOT, 'Bash', 'f2', 1),
      makeEvent({
        session: ROOT,
        kind: 'gap',
        ts: new Date(Date.now() - 5000).toISOString(),
        data: {
          reason: 'unrecorded',
          cause: 'missing_token',
          model: 'claude-opus-5-5',
          class: 'turn',
          request_bytes: 1234,
          count: 1,
        },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));
    expect(screen.getAllByRole('listitem')).toHaveLength(2);

    fireEvent.click(screen.getByRole('button', { name: 'Node: Shell' }));
    let listbox = screen.getByRole('listbox', { name: 'Nodes' });
    expect(within(listbox).getByRole('option', { name: /^Shell 2$/ })).toBeInTheDocument();
    expect(within(listbox).getByRole('option', { name: /^All nodes 3$/ })).toBeInTheDocument();

    fireEvent.click(within(listbox).getByRole('option', { name: /^All nodes 3$/ }));
    expect(screen.getAllByRole('listitem')).toHaveLength(3);
    fireEvent.click(screen.getByRole('button', { name: 'Node: All nodes' }));
    listbox = screen.getByRole('listbox', { name: 'Nodes' });
    expect(within(listbox).getByRole('option', { name: /^All nodes 3$/ })).toBeInTheDocument();
  });

  it('says there are no failures in this session when the failure list is empty', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [makeEvent({ session: ROOT, data: { cwd: '/work/alpha' } })]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · All nodes' }));
    fireEvent.click(screen.getByRole('button', { name: 'Node: All nodes' }));

    expect(screen.getByText('No failures in this session')).toBeInTheDocument();
    expect(screen.queryByText('No matches')).not.toBeInTheDocument();
  });

  it('shows session activity and uncleared failure counts in the session picker', async () => {
    const client = new TestClient();
    renderPanel(client);
    const now = Date.now();
    await emitAll(client, [
      makeEvent({
        session: ROOT,
        ts: new Date(now - 1000).toISOString(),
        data: { cwd: '/work/alpha' },
      }),
      makeEvent({
        session: ROOT_TWO,
        ts: new Date(now - 5 * 60_000).toISOString(),
        data: { cwd: '/work/beta' },
      }),
      makeEvent({
        session: ROOT_TWO,
        kind: 'tool.start',
        target: 'Bash',
        ts: new Date(now - 5 * 60_000 + 1000).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'b1', input: { command: 'false' } },
      }),
      makeEvent({
        session: ROOT_TWO,
        kind: 'tool.end',
        target: 'Bash',
        ts: new Date(now - 5 * 60_000 + 2000).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'b1', error: 'exit 1' },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    fireEvent.click(screen.getByRole('button', { name: 'Session: alpha · aaaa' }));
    const listbox = screen.getByRole('listbox', { name: 'Sessions' });

    const alpha = within(listbox).getByRole('option', { name: /alpha · aaaa/ });
    expect(within(alpha).getByText('now')).toBeInTheDocument();
    expect(alpha.querySelector('[style*="background"]')).not.toBeNull();

    const beta = within(listbox).getByRole('option', { name: /beta · bbbb/ });
    expect(within(beta).getByText('4 min ago')).toBeInTheDocument();
    expect(within(beta).getByText('1')).toBeInTheDocument();
  });

  it('labels feed rows with the same session label as the map', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/crucible' } }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'b1', input: { command: 'go test' } },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
    ]);

    const row = screen.getByText('go test').closest('li');
    expect(row).not.toBeNull();
    if (row !== null) {
      expect(within(row).getByText('crucible · aaaa')).toBeInTheDocument();
    }

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    expect(screen.getByRole('button', { name: 'Session: crucible · aaaa' })).toBeInTheDocument();
  });

  it('keeps the folder label after session.start leaves the raw event window', async () => {
    const client = new TestClient();
    const store = new EventStore({ capacity: 2 });
    render(
      <HubProvider client={client} store={store}>
        <SelectionProvider>
          <Probe />
          <FeedPanel />
        </SelectionProvider>
      </HubProvider>,
    );
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/crucible' } }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'b1', input: { command: 'go test' } },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
    ]);

    const row = screen.getByText('go test').closest('li');
    expect(row).not.toBeNull();
    if (row !== null) {
      expect(within(row).getByText('crucible · aaaa')).toBeInTheDocument();
    }
    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    expect(screen.getByRole('button', { name: 'Session: crucible · aaaa' })).toBeInTheDocument();
  });

  it('orders nodes by recent use and puts faded nodes in a collapsed Older group', async () => {
    const client = new TestClient();
    renderPanel(client);
    const now = Date.now();
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha' } }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Read',
        ts: new Date(now - 2000).toISOString(),
        data: { tool: 'Read', tool_use_id: 'r1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Read',
        ts: new Date(now - 1500).toISOString(),
        data: { tool: 'Read', tool_use_id: 'r1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        ts: new Date(now - 31 * 60_000).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        ts: new Date(now - 31 * 60_000 + 100).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    fireEvent.click(screen.getByRole('button', { name: 'Node: All nodes' }));

    const listbox = screen.getByRole('listbox', { name: 'Nodes' });
    expect(
      within(listbox)
        .getAllByRole('option')
        .map((option) => option.textContent.replace(' ✓', '').trim()),
    ).toEqual(['All nodes', 'Files']);
    expect(within(listbox).queryByRole('option', { name: /Shell/ })).not.toBeInTheDocument();
    const older = within(listbox).getByRole('button', { name: 'Older (1)' });
    expect(older).toHaveAttribute('aria-expanded', 'false');
    fireEvent.click(older);
    expect(within(listbox).getByRole('option', { name: 'Shell' })).toBeInTheDocument();
  });

  it('lists only nodes with uncleared failures and their counts in failures mode', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha' } }),
      ...toolFailure(ROOT, 'Bash', 'f1', 0),
      ...toolFailure(ROOT, 'Bash', 'f2', 1),
      ...toolFailure(ROOT, 'Read', 'f3', 2),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        ts: new Date(Date.now() - 5000).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'ok' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        ts: new Date(Date.now() - 4000).toISOString(),
        data: { tool: 'Bash', tool_use_id: 'ok' },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));
    fireEvent.click(screen.getByRole('button', { name: 'Node: Shell' }));

    const listbox = screen.getByRole('listbox', { name: 'Nodes' });
    const options = within(listbox)
      .getAllByRole('option')
      .map((option) => option.textContent.replace(' ✓', '').trim());
    expect(options).toContain('Shell 2');
    expect(options).toContain('Files 1');
    expect(options).not.toContain('All nodes');
  });

  it('picking a node pushes onto the back history', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha' } }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    fireEvent.click(screen.getByRole('button', { name: 'Node: All nodes' }));
    fireEvent.click(screen.getByRole('option', { name: 'Shell' }));

    expect(screen.getByTestId('selected')).toHaveTextContent(`station:${ROOT}:shell`);
    fireEvent.click(screen.getByRole('button', { name: /^Back to / }));
    expect(screen.getByTestId('selected')).toHaveTextContent(`agent:${ROOT}`);
  });

  it('supports keyboard navigation and returns focus to the trigger on Escape', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha' } }),
      makeEvent({
        session: ROOT,
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
      makeEvent({
        session: ROOT,
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'b1' },
      }),
    ]);

    fireEvent.click(screen.getByRole('button', { name: 'select agent' }));
    const trigger = screen.getByRole('button', { name: 'Node: All nodes' });
    fireEvent.click(trigger);
    const listbox = screen.getByRole('listbox', { name: 'Nodes' });
    expect(listbox).toBeInTheDocument();

    fireEvent.keyDown(listbox, { key: 'ArrowDown' });
    fireEvent.keyDown(listbox, { key: 'ArrowDown' });
    fireEvent.keyDown(listbox, { key: 'Enter' });
    expect(screen.getByTestId('selected')).toHaveTextContent(`station:${ROOT}:shell`);

    const nodeTrigger = screen.getByRole('button', { name: 'Node: Shell' });
    fireEvent.click(nodeTrigger);
    const openList = screen.getByRole('listbox', { name: 'Nodes' });
    fireEvent.keyDown(openList, { key: 'Escape' });
    expect(screen.queryByRole('listbox', { name: 'Nodes' })).not.toBeInTheDocument();
    expect(nodeTrigger).toHaveFocus();
  });

  it('shows the filter box only when a list has more than eight entries', () => {
    const options = (count: number): PickerOption[] =>
      Array.from({ length: count }, (_, index) => ({
        key: `k${index}`,
        label: `Option ${index}`,
        onSelect: () => {
          // no-op
        },
      }));
    const { rerender } = render(
      <PickerMenu triggerLabel="List" ariaLabel="List" listLabel="List" options={options(8)} />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'List' }));
    expect(screen.queryByRole('searchbox')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'List' }));

    rerender(
      <PickerMenu triggerLabel="List" ariaLabel="List" listLabel="List" options={options(9)} />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'List' }));
    expect(screen.getByRole('searchbox')).toBeInTheDocument();
  });

  it('says No matches only when a filter returns nothing', () => {
    const options: PickerOption[] = Array.from({ length: 9 }, (_, index) => ({
      key: `k${index}`,
      label: `Option ${index}`,
      onSelect: () => {
        // no-op
      },
    }));
    render(<PickerMenu triggerLabel="List" ariaLabel="List" listLabel="List" options={options} />);
    fireEvent.click(screen.getByRole('button', { name: 'List' }));
    fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'missing' } });
    expect(screen.getByText('No matches')).toBeInTheDocument();
  });
});
