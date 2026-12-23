/// <reference types="node" />
import { readFileSync } from 'node:fs';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import type { ReactElement } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MockHub } from '../api/mock/mockHub';
import { ApprovalAnnouncer } from '../approvals/ApprovalAnnouncer';
import { FeedPanel } from '../feed/FeedPanel';
import { InspectorDetail } from '../inspector/InspectorDetail';
import { LiveMap } from '../map/LiveMap';
import { MachinesPage } from '../machines/MachinesPage';
import { PhoneApprovals } from '../phone/PhoneApprovals';
import { useSelection } from '../state/selection';
import { SelectionProvider } from '../state/SelectionProvider';
import { HubProvider } from '../state/hub';
import { nodeKey } from '../state/nodes';
import { TerminalFactoryContext, type TerminalLike } from '../terminal/terminalContext';
import { TerminalPanel } from '../terminal/TerminalPanel';
import { BottomNav } from '../layout/BottomNav';

const ROOT = 'cs_0123456789abcdef';
const OTHER = 'cs_1111111111111111';
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const BASE = Date.now();
let nextIndex = 0;

const terminalFactory = (): TerminalLike => {
  throw new Error('xterm is disabled in accessibility tests');
};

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
    ts: new Date(BASE + index * 1000).toISOString(),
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

function approvalRequest(): Readonly<Record<string, unknown>> {
  return makeEvent({
    kind: 'approval.request',
    target: 'Bash',
    data: {
      approval_id: 'a1',
      tool: 'Bash',
      action: 'Bash: git push',
      rule: 'git push',
      reason: 'push to main',
    },
  });
}

function sessionStart(session: string): Readonly<Record<string, unknown>> {
  return makeEvent({ session, kind: 'session.start', data: { model: 'claude-opus-5-5' } });
}

function toolStart(session: string, id: string): Readonly<Record<string, unknown>> {
  return makeEvent({
    session,
    kind: 'tool.start',
    target: 'Bash',
    data: { tool: 'Bash', tool_use_id: id, input: { command: 'go test ./...' } },
  });
}

async function inject(hub: MockHub, raws: readonly unknown[]): Promise<void> {
  await act(async () => {
    for (const raw of raws) {
      hub.inject(raw);
    }
    await Promise.resolve();
  });
}

function SelectionProbe(): ReactElement {
  const { selected, approval } = useSelection();
  return (
    <span data-testid="selection">
      {selected === null ? 'none' : nodeKey(selected)}|{approval ?? ''}
    </span>
  );
}

function selectionText(): string {
  return screen.getByTestId('selection').textContent;
}

describe('keyboard activation', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('activates map cores, stations and the hub band with Enter or Space', async () => {
    const hub = new MockHub({ loop: false });
    render(
      <SelectionProvider>
        <HubProvider client={hub}>
          <SelectionProbe />
          <LiveMap />
        </HubProvider>
      </SelectionProvider>,
    );

    await inject(hub, [
      sessionStart(ROOT),
      toolStart(ROOT, 'tool-a'),
      makeEvent({
        kind: 'model.request',
        target: '',
        data: { provider: 'anthropic', model: 'claude-opus-5-5', class: 'turn' },
      }),
    ]);

    const core = screen.getByRole('button', { name: /Claude Code · 0123 agent/ });
    core.focus();
    await userEvent.keyboard('{Enter}');
    expect(selectionText()).toBe(`agent:${ROOT}|`);

    const station = screen.getByRole('button', { name: /Shell \(Claude Code · 0123\)/ });
    station.focus();
    await userEvent.keyboard(' ');
    expect(selectionText()).toBe(`station:${ROOT}:shell|`);

    const hubBand = screen.getByRole('button', { name: /Hub, gateway and MCP/ });
    hubBand.focus();
    await userEvent.keyboard('{Enter}');
    expect(selectionText()).toBe('hub|');

    hub.close();
  });

  it('activates a held approval row in the command feed', async () => {
    const hub = new MockHub({ loop: false });
    render(
      <SelectionProvider>
        <HubProvider client={hub}>
          <SelectionProbe />
          <FeedPanel />
        </HubProvider>
      </SelectionProvider>,
    );

    await inject(hub, [sessionStart(ROOT), approvalRequest()]);

    const row = screen.getByRole('button', { name: /Bash: git push, held/ });
    row.focus();
    await userEvent.keyboard('{Enter}');

    expect(selectionText()).toMatch(/^none\|.+/);

    hub.close();
  });

  it('activates inspector input/output filters', async () => {
    const hub = new MockHub({ loop: false });
    render(
      <HubProvider client={hub}>
        <InspectorDetail node={{ kind: 'agent', session: ROOT }} />
      </HubProvider>,
    );

    await inject(hub, [sessionStart(ROOT), toolStart(ROOT, 'tool-a')]);

    const inputs = screen.getByRole('button', { name: 'Inputs' });
    inputs.focus();
    await userEvent.keyboard(' ');
    expect(inputs).toHaveAttribute('aria-pressed', 'true');

    const outputs = screen.getByRole('button', { name: 'Outputs' });
    outputs.focus();
    await userEvent.keyboard('{Enter}');
    expect(outputs).toHaveAttribute('aria-pressed', 'true');

    hub.close();
  });

  it('activates approval decisions', async () => {
    const hub = new MockHub({ loop: false });
    const decide = vi.spyOn(hub, 'decide');
    render(
      <HubProvider client={hub}>
        <PhoneApprovals />
      </HubProvider>,
    );

    await inject(hub, [sessionStart(ROOT), approvalRequest()]);

    const approve = screen.getByRole('button', { name: 'Approve' });
    approve.focus();
    await userEvent.keyboard('{Enter}');

    await waitFor(() => {
      expect(decide).toHaveBeenCalledTimes(1);
    });

    hub.close();
  });

  it('toggles terminal access from the keyboard', async () => {
    const hub = new MockHub({ loop: false });
    const toggle = vi.spyOn(hub, 'setMachineTerminalAllowed');
    render(
      <HubProvider client={hub}>
        <MachinesPage />
      </HubProvider>,
    );

    const control = await screen.findByRole('switch', {
      name: 'Terminal access for spark-02',
    });
    control.focus();
    await userEvent.keyboard(' ');

    await waitFor(() => {
      expect(toggle).toHaveBeenCalledWith('spark-02', true);
    });

    hub.close();
  });

  it('switches terminal tabs from the keyboard', async () => {
    const hub = new MockHub({ loop: false });
    render(
      <TerminalFactoryContext.Provider value={terminalFactory}>
        <HubProvider client={hub}>
          <TerminalPanel />
        </HubProvider>
      </TerminalFactoryContext.Provider>,
    );

    await inject(hub, [sessionStart(ROOT), sessionStart(OTHER)]);

    const tabs = screen.getAllByRole('button', { name: /^Claude Code · / });
    const second = tabs[1];
    expect(second).toBeDefined();
    if (second === undefined) {
      hub.close();
      return;
    }

    second.focus();
    await userEvent.keyboard('{Enter}');

    expect(second).toHaveAttribute('aria-pressed', 'true');

    hub.close();
  });

  it('activates phone navigation links from the keyboard', async () => {
    window.location.hash = '';
    render(<BottomNav count={0} />);

    const link = screen.getByRole('link', { name: 'Approvals' });
    link.focus();
    await userEvent.keyboard('{Enter}');

    await waitFor(() => {
      expect(window.location.hash).toBe('#/approvals');
    });

    window.location.hash = '';
  });
});

describe('accessible names and live regions', () => {
  it('announces approval arrivals politely', async () => {
    const hub = new MockHub({ loop: false });
    render(
      <HubProvider client={hub}>
        <ApprovalAnnouncer />
      </HubProvider>,
    );

    await inject(hub, [sessionStart(ROOT), approvalRequest()]);

    const status = screen.getByRole('status');
    expect(status).toHaveAttribute('aria-live', 'polite');
    expect(status).toHaveTextContent('1 approval waiting');

    hub.close();
  });

  it('announces pairing requests politely', async () => {
    const hub = new MockHub({ loop: false });
    render(
      <HubProvider client={hub}>
        <MachinesPage />
      </HubProvider>,
    );

    const status = await screen.findByText('2 pairing requests waiting');
    expect(status).toHaveAttribute('aria-live', 'polite');
    expect(status).toHaveAttribute('role', 'status');

    hub.close();
  });

  it('gives the map controls accessible names', async () => {
    const hub = new MockHub({ loop: false });
    render(
      <SelectionProvider>
        <HubProvider client={hub}>
          <LiveMap />
        </HubProvider>
      </SelectionProvider>,
    );

    await inject(hub, [
      sessionStart(ROOT),
      toolStart(ROOT, 'tool-a'),
      makeEvent({
        kind: 'model.request',
        target: '',
        data: { provider: 'anthropic', model: 'claude-opus-5-5', class: 'turn' },
      }),
    ]);

    expect(screen.getByRole('button', { name: /Claude Code · 0123 agent/ })).toHaveAccessibleName();
    expect(
      screen.getByRole('button', { name: /Shell \(Claude Code · 0123\)/ }),
    ).toHaveAccessibleName();
    expect(screen.getByRole('button', { name: /Hub, gateway and MCP/ })).toHaveAccessibleName();

    hub.close();
  });
});

describe('focus and motion styles', () => {
  function read(relativePath: string): string {
    return readFileSync(new URL(relativePath, import.meta.url), 'utf8');
  }

  it('provides a visible focus outline for every button and link', () => {
    const css = read('../styles/global.css');
    expect(css).toContain('button:focus-visible');
    expect(css).toContain('a:focus-visible');
    expect(css).toContain('outline: 2px solid var(--link)');
    expect(css).toContain('outline-offset: 2px');
  });

  it('turns off every animation when reduced motion is requested', () => {
    const css = read('../styles/global.css');
    expect(css).toContain('@media (prefers-reduced-motion: reduce)');
    expect(css).toContain('animation: none !important');
    expect(css).toContain('transition: none !important');
  });
});
