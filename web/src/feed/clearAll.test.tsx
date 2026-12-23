import { act, fireEvent, render, screen, within } from '@testing-library/react';
import type { ReactElement } from 'react';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import { clearAllClearedFailuresForTests, getClearedFailureState } from '../state/clearedFailures';
import { HubProvider } from '../state/hub';
import { SelectionProvider } from '../state/SelectionProvider';
import { useSelection } from '../state/selection';
import { FeedPanel } from './FeedPanel';
import panelStyles from './FeedPanel.module.css';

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
    ts: new Date(Date.now() - 10_000 + index).toISOString(),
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
  tool: 'Bash' | 'Read',
  toolUseId: string,
  argument: string,
): readonly unknown[] {
  const input = tool === 'Bash' ? { command: argument } : { file_path: argument };
  return [
    makeEvent({
      session,
      kind: 'tool.start',
      target: tool,
      data: { tool, tool_use_id: toolUseId, input },
    }),
    makeEvent({
      session,
      kind: 'tool.end',
      target: tool,
      data: { tool, tool_use_id: toolUseId, error: 'exit 1' },
    }),
  ];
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
          select({ kind: 'agent', session: ROOT });
        }}
      >
        select agent alpha
      </button>
      <button
        type="button"
        onClick={() => {
          select({ kind: 'agent', session: OTHER });
        }}
      >
        select agent beta
      </button>
      <button
        type="button"
        onClick={() => {
          select({ kind: 'station', session: ROOT, station: 'shell' });
        }}
      >
        select shell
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

async function openAlphaFailures(client: TestClient): Promise<void> {
  renderPanel(client);
  await emitAll(client, [
    makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
    makeEvent({ session: OTHER, data: { cwd: '/work/beta', model: 'claude-opus-5-5' } }),
    ...failurePair(ROOT, 'Bash', 'a1', 'false'),
    ...failurePair(ROOT, 'Read', 'a2', 'web/src/App.tsx'),
    ...failurePair(OTHER, 'Bash', 'b1', 'make beta'),
  ]);
  fireEvent.click(screen.getByRole('button', { name: 'select agent alpha' }));
  fireEvent.click(screen.getByRole('button', { name: 'Failures · All nodes' }));
}

beforeEach(() => {
  localStorage.clear();
  clearAllClearedFailuresForTests();
});

afterEach(() => {
  localStorage.clear();
  clearAllClearedFailuresForTests();
});

describe('session-wide Hide all', () => {
  it('labels the button with the session and exposes the full text', async () => {
    const client = new TestClient();
    await openAlphaFailures(client);

    const button = screen.getByRole('button', { name: 'Hide all in alpha · aaaa' });
    expect(button).toHaveTextContent('Hide all in alpha · aaaa');
    expect(button).toHaveAttribute('title', 'Hide all in alpha · aaaa');
    expect(button.className).toContain(panelStyles.clearAllButton ?? '');
  });

  it('cancels with Cancel and Escape without hiding anything, moving and restoring focus', async () => {
    const client = new TestClient();
    await openAlphaFailures(client);

    const trigger = screen.getByRole('button', { name: 'Hide all in alpha · aaaa' });
    fireEvent.click(trigger);

    const dialog = screen.getByRole('alertdialog', {
      name: 'Hide all 2 failures in alpha · aaaa?',
    });
    expect(dialog).toHaveAttribute('aria-modal', 'true');
    expect(
      within(dialog).getByText(
        'They stay in the history and can be shown again from the hidden list.',
      ),
    ).toBeInTheDocument();
    expect(dialog.contains(document.activeElement)).toBe(true);

    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();
    expect(screen.getByText('false')).toBeInTheDocument();
    expect(screen.getByText('Read web/src/App.tsx')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /hidden/ })).not.toBeInTheDocument();

    fireEvent.click(trigger);
    const secondDialog = screen.getByRole('alertdialog');
    fireEvent.keyDown(secondDialog, { key: 'Escape' });
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();
    expect(screen.getByText('false')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /hidden/ })).not.toBeInTheDocument();
  });

  it('hides every node in the selected session only after confirming', async () => {
    const client = new TestClient();
    await openAlphaFailures(client);

    fireEvent.click(screen.getByRole('button', { name: 'Hide all in alpha · aaaa' }));
    const dialog = screen.getByRole('alertdialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Hide all' }));

    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument();
    expect(screen.queryByText('false')).not.toBeInTheDocument();
    expect(screen.queryByText('Read web/src/App.tsx')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: /2 hidden/ })).toBeInTheDocument();

    const state = getClearedFailureState();
    expect(state.points[`agent:${ROOT}`]).toBeDefined();
    expect(state.points[`station:${ROOT}:shell`]).toBeDefined();
    expect(state.points[`station:${ROOT}:files`]).toBeDefined();
    expect(state.points[`station:${OTHER}:shell`]).toBeUndefined();

    fireEvent.click(screen.getByRole('button', { name: 'select agent beta' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · All nodes' }));
    expect(screen.getByText('make beta')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /hidden/ })).not.toBeInTheDocument();
  });

  it('keeps the node-scoped Hide immediate and without a confirmation', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      ...failurePair(ROOT, 'Bash', 'a1', 'false'),
    ]);
    fireEvent.click(screen.getByRole('button', { name: 'select shell' }));
    fireEvent.click(screen.getByRole('button', { name: 'Failures · Shell' }));

    expect(screen.queryByRole('button', { name: /Hide all in/ })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Hide failures on Shell' }));

    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument();
    expect(screen.queryByText('false')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: /1 hidden/ })).toBeInTheDocument();
  });

  it('keeps the all-nodes view with no session selected read-only', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [
      makeEvent({ session: ROOT, data: { cwd: '/work/alpha', model: 'claude-opus-5-5' } }),
      ...failurePair(ROOT, 'Bash', 'a1', 'false'),
    ]);
    fireEvent.click(screen.getByRole('button', { name: 'show all failures' }));

    expect(screen.getByText('false')).toBeInTheDocument();
    expect(
      screen.queryByRole('button', { name: 'Hide failures on Shell' }),
    ).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Hide all in/ })).not.toBeInTheDocument();
  });
});
