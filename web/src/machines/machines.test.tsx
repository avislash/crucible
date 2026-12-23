import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  HubError,
  type HubClient,
  type HubFailure,
  type HubStatus,
  type PairedMachine,
  type PairRequest,
  type TerminalChannel,
  type Unsubscribe,
} from '../api/client';
import { PhoneMachines } from '../phone/PhoneMachines';
import { HubProvider } from '../state/hub';
import { MachinesPage } from './MachinesPage';
import rowStyles from './MachineRow.module.css';

const BASE = Date.parse('2026-12-11T14:00:00.000Z');

function at(offsetMs: number): string {
  return new Date(BASE + offsetMs).toISOString();
}

const REQUESTS: readonly PairRequest[] = [
  {
    id: 'pr_1',
    code: 'KQ7-M4X',
    name: 'workstation',
    machine: 'workstation',
    createdAt: at(-120_000),
    expiresAt: at(288_000),
  },
  {
    id: 'pr_2',
    code: 'HX2-9TB',
    name: 'spark-03',
    machine: 'spark-03',
    createdAt: at(-60_000),
    expiresAt: at(360_000),
  },
];

const MACHINES: readonly PairedMachine[] = [
  {
    id: 1,
    name: 'laptop',
    machine: 'laptop',
    pairedAt: at(-30 * 86_400_000),
    lastSeenAt: at(-10_000),
    revoked: false,
    internal: false,
    allowedTerminal: true,
  },
  {
    id: 2,
    name: 'spark-01',
    machine: 'spark-01',
    pairedAt: at(-20 * 86_400_000),
    lastSeenAt: at(-20_000),
    revoked: false,
    internal: false,
    allowedTerminal: true,
  },
  {
    id: 3,
    name: 'spark-02',
    machine: 'spark-02',
    pairedAt: at(-20 * 86_400_000),
    lastSeenAt: at(-4 * 60_000),
    revoked: false,
    internal: false,
    allowedTerminal: false,
  },
  {
    id: 4,
    name: 'hub',
    machine: 'hub',
    pairedAt: at(-30 * 86_400_000),
    lastSeenAt: at(0),
    revoked: false,
    internal: true,
    allowedTerminal: true,
  },
  {
    id: 5,
    name: 'old-desktop',
    machine: 'old-desktop',
    pairedAt: at(-60 * 86_400_000),
    lastSeenAt: at(-12 * 86_400_000),
    revoked: true,
    internal: false,
    allowedTerminal: false,
  },
];

class MachinesClient implements HubClient {
  readonly name = 'machines-test';
  requests: PairRequest[];
  machineList: PairedMachine[];
  pairRequestCalls = 0;
  machineCalls = 0;
  approveCalls: { code: string; name?: string }[] = [];
  denyCalls: string[] = [];
  revokeCalls: string[] = [];
  removeCalls: number[] = [];
  terminalCalls: { name: string; allowed: boolean }[] = [];
  approveFailures: HubFailure[] = [];
  denyFailure: HubFailure | null = null;
  revokeFailure: HubFailure | null = null;
  removeFailure: HubFailure | null = null;
  private readonly statusValue: HubStatus = 'live';

  constructor(
    requests: readonly PairRequest[] = REQUESTS,
    machines: readonly PairedMachine[] = MACHINES,
  ) {
    this.requests = [...requests];
    this.machineList = [...machines];
  }

  status(): HubStatus {
    return this.statusValue;
  }

  onStatus(): Unsubscribe {
    return () => {
      // The status never changes.
    };
  }

  authRequired(): boolean {
    return false;
  }

  onAuthRequired(): Unsubscribe {
    return () => {
      // The sign-in requirement never changes here.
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

  pairRequests(): Promise<readonly PairRequest[]> {
    this.pairRequestCalls += 1;
    return Promise.resolve(this.requests.map((request) => ({ ...request })));
  }

  approvePair(code: string, name?: string): Promise<void> {
    this.approveCalls.push(name === undefined ? { code } : { code, name });
    const failure = this.approveFailures.shift();
    if (failure !== undefined) {
      return Promise.reject(new HubError(failure));
    }

    const request = this.requests.find((entry) => entry.code === code);
    if (request === undefined) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }
    const chosen = name === undefined || name === '' ? request.name : name;
    this.requests = this.requests.filter((entry) => entry.code !== code);
    this.machineList = [
      ...this.machineList,
      {
        id: Math.max(0, ...this.machineList.map((entry) => entry.id ?? 0)) + 1,
        name: chosen,
        machine: request.machine,
        pairedAt: at(0),
        lastSeenAt: at(0),
        revoked: false,
        internal: false,
        allowedTerminal: false,
      },
    ];
    return Promise.resolve();
  }

  denyPair(code: string): Promise<void> {
    this.denyCalls.push(code);
    if (this.denyFailure !== null) {
      return Promise.reject(new HubError(this.denyFailure));
    }
    const exists = this.requests.some((entry) => entry.code === code);
    if (!exists) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }
    this.requests = this.requests.filter((entry) => entry.code !== code);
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

  setMachineTerminalAllowed(name: string, allowed: boolean): Promise<void> {
    this.terminalCalls.push({ name, allowed });
    const machine = this.machineList.find((entry) => entry.name === name);
    if (machine === undefined) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }
    if (machine.internal) {
      return Promise.reject(new HubError({ kind: 'conflict' }));
    }
    this.machineList = this.machineList.map((entry) =>
      entry.name === name ? { ...entry, allowedTerminal: allowed } : entry,
    );
    return Promise.resolve();
  }

  terminals(): Promise<never[]> {
    return Promise.resolve([]);
  }

  recent(): Promise<readonly unknown[]> {
    return Promise.resolve([]);
  }

  subscribe(): Unsubscribe {
    return () => {
      // No events in these tests.
    };
  }

  terminal(): TerminalChannel {
    throw new Error('terminals are not used in machine tests');
  }

  decide(): Promise<void> {
    return Promise.resolve();
  }

  reconnect(): void {
    // Nothing to reconnect.
  }

  catchingUp(): boolean {
    return false;
  }

  onCatchingUp(): Unsubscribe {
    return () => {
      // The client never catches up.
    };
  }

  close(): void {
    // Nothing to close.
  }
}

function renderMachines(client: MachinesClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <MachinesPage />
    </HubProvider>,
  );
}

function renderPhoneMachines(client: MachinesClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <PhoneMachines />
    </HubProvider>,
  );
}

async function settle(): Promise<void> {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  });
}

describe('MachinesPage', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    localStorage.clear();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    localStorage.clear();
  });

  it('renders one pairing card per pending request with its countdown', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    expect(screen.getByRole('heading', { name: 'Machines' })).toBeInTheDocument();
    expect(
      screen.getByText("Every machine that can talk to this hub, and what it's allowed to do."),
    ).toBeInTheDocument();

    const first = screen.getByRole('region', { name: 'Pairing request KQ7-M4X' });
    expect(within(first).getByText('KQ7-M4X')).toBeInTheDocument();
    expect(within(first).getAllByText('workstation')).toHaveLength(2);
    expect(within(first).getByText('expires in 4:48')).toBeInTheDocument();
    expect(within(first).getByText('Only approve if it matches exactly.')).toBeInTheDocument();

    const second = screen.getByRole('region', { name: 'Pairing request HX2-9TB' });
    expect(within(second).getAllByText('spark-03')).toHaveLength(2);
    expect(within(second).getByText('expires in 6:00')).toBeInTheDocument();

    expect(screen.queryByText('+ Add a model server')).not.toBeInTheDocument();
  });

  it('approves a request and shows the outcome line', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    const card = screen.getByRole('region', { name: 'Pairing request KQ7-M4X' });
    await act(async () => {
      fireEvent.click(within(card).getByRole('button', { name: 'Approve' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.approveCalls).toEqual([{ code: 'KQ7-M4X' }]);
    expect(
      screen.queryByRole('region', { name: 'Pairing request KQ7-M4X' }),
    ).not.toBeInTheDocument();
    const status = screen.getByRole('status');
    expect(within(status).getByText('Paired')).toBeInTheDocument();
    expect(
      within(status).getByText('workstation can now run agents and report to this hub.'),
    ).toBeInTheDocument();
    expect(screen.getByRole('region', { name: 'Pairing request HX2-9TB' })).toBeInTheDocument();
  });

  it('rejects a request and shows the rejection line', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    const card = screen.getByRole('region', { name: 'Pairing request KQ7-M4X' });
    await act(async () => {
      fireEvent.click(within(card).getByRole('button', { name: 'Reject' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.denyCalls).toEqual(['KQ7-M4X']);
    const status = screen.getByRole('status');
    expect(within(status).getByText('Rejected')).toBeInTheDocument();
    expect(
      within(status).getByText('The request was refused; the code can no longer be used.'),
    ).toBeInTheDocument();
  });

  it('offers an inline name field when the name is taken', async () => {
    const client = new MachinesClient();
    client.approveFailures = [{ kind: 'name_taken' }];
    renderMachines(client);
    await settle();

    const card = screen.getByRole('region', { name: 'Pairing request KQ7-M4X' });
    await act(async () => {
      fireEvent.click(within(card).getByRole('button', { name: 'Approve' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(screen.getByRole('alert')).toHaveTextContent(
      'That name is already taken. Choose another name.',
    );
    const input = within(card).getByLabelText('Approve under another name');
    expect(input).toHaveValue('workstation');

    fireEvent.change(input, { target: { value: 'workstation-2' } });
    await act(async () => {
      fireEvent.click(within(card).getByRole('button', { name: 'Approve with this name' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.approveCalls).toEqual([
      { code: 'KQ7-M4X' },
      { code: 'KQ7-M4X', name: 'workstation-2' },
    ]);
    const status = screen.getByRole('status');
    expect(within(status).getByText('Paired')).toBeInTheDocument();
    expect(
      within(status).getByText('workstation-2 can now run agents and report to this hub.'),
    ).toBeInTheDocument();
  });

  it('renders the live machines table with capabilities and a confirm step', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    expect(screen.getByText('laptop')).toBeInTheDocument();
    expect(screen.getByText('spark-02')).toBeInTheDocument();
    expect(screen.getAllByText('internal service')).toHaveLength(1);
    expect(screen.getAllByText('now').length).toBeGreaterThanOrEqual(3);
    expect(screen.getByText('4 min ago')).toBeInTheDocument();

    // Revoked machines are hidden until revealed.
    expect(screen.queryByText('old-desktop')).not.toBeInTheDocument();
    expect(screen.queryByText('revoked')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Show revoked (1)' })).toHaveAttribute(
      'aria-pressed',
      'false',
    );

    // Internal services offer no Revoke button.
    expect(screen.queryByRole('button', { name: 'Revoke hub' })).not.toBeInTheDocument();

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

    const showRevoked = screen.getByRole('button', { name: 'Show revoked (2)' });
    fireEvent.click(showRevoked);
    expect(showRevoked).toHaveTextContent('Hide revoked');
    expect(showRevoked).toHaveAttribute('aria-pressed', 'true');
    expect(screen.queryByRole('button', { name: 'Revoke laptop' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Revoke laptop' })).toHaveTextContent('Revoked');
  });

  it('reveals revoked machines dimmed and marked revoked, live ones first with paired dates', async () => {
    const revokedFirst: readonly PairedMachine[] = [
      {
        id: 1,
        name: 'old-desktop',
        machine: 'old-desktop',
        pairedAt: at(-60 * 86_400_000),
        lastSeenAt: at(-12 * 86_400_000),
        revoked: true,
        internal: false,
        allowedTerminal: false,
      },
      {
        id: 2,
        name: 'laptop',
        machine: 'laptop',
        pairedAt: at(-30 * 86_400_000),
        lastSeenAt: at(-10_000),
        revoked: false,
        internal: false,
        allowedTerminal: true,
      },
    ];
    const client = new MachinesClient([], revokedFirst);
    renderMachines(client);
    await settle();

    expect(screen.queryByText('old-desktop')).not.toBeInTheDocument();
    const toggle = screen.getByRole('button', { name: 'Show revoked (1)' });
    expect(toggle).toHaveAttribute('aria-pressed', 'false');

    fireEvent.click(toggle);
    expect(toggle).toHaveAttribute('aria-pressed', 'true');
    expect(toggle).toHaveTextContent('Hide revoked');

    expect(screen.getByText('old-desktop')).toBeInTheDocument();
    expect(screen.getByText('revoked')).toBeInTheDocument();
    expect(screen.getByText('paired 2026-10-12')).toBeInTheDocument();
    expect(screen.getByText('paired 2026-11-11')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Revoke old-desktop' })).toBeDisabled();

    const rows = screen.getAllByText(/^(laptop|old-desktop)$/);
    expect(rows.map((row) => row.textContent)).toEqual(['laptop', 'old-desktop']);

    const revokedRow = screen.getByText('old-desktop').closest(`.${rowStyles.row ?? ''}`);
    expect(revokedRow?.className).toContain(rowStyles.revoked ?? '');
  });

  it('keeps the Show revoked choice in localStorage', async () => {
    const client = new MachinesClient();
    const first = renderMachines(client);
    await settle();

    fireEvent.click(screen.getByRole('button', { name: 'Show revoked (1)' }));
    expect(screen.getByText('old-desktop')).toBeInTheDocument();
    first.unmount();

    renderMachines(client);
    await settle();
    expect(screen.getByText('old-desktop')).toBeInTheDocument();
    const toggle = screen.getByRole('button', { name: 'Hide revoked' });
    expect(toggle).toHaveAttribute('aria-pressed', 'true');
  });

  it('renders a live and a revoked machine paired under the same name without collisions', async () => {
    const sameName: readonly PairedMachine[] = [
      {
        id: 1,
        name: 'workstation',
        machine: 'workstation',
        pairedAt: at(-40 * 86_400_000),
        lastSeenAt: at(-30 * 86_400_000),
        revoked: true,
        internal: false,
        allowedTerminal: false,
      },
      {
        id: 2,
        name: 'workstation',
        machine: 'workstation',
        pairedAt: at(-86_400_000),
        lastSeenAt: at(-10_000),
        revoked: false,
        internal: false,
        allowedTerminal: true,
      },
    ];
    const client = new MachinesClient([], sameName);
    renderMachines(client);
    await settle();

    expect(screen.getByText('workstation')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Show revoked (1)' }));

    expect(screen.getAllByText('workstation')).toHaveLength(2);
    expect(screen.getByText('paired 2026-12-10')).toBeInTheDocument();
    expect(screen.getByText('paired 2026-11-01')).toBeInTheDocument();
    const names = screen.getAllByText('workstation');
    expect(names.map((name) => name.closest(`.${rowStyles.row ?? ''}`)?.className)).toEqual([
      expect.not.stringContaining(rowStyles.revoked ?? '__never__'),
      expect.stringContaining(rowStyles.revoked ?? '__never__'),
    ]);
  });

  it('keeps the internal service chip and leaves the action cell empty', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    expect(screen.queryByRole('button', { name: /Revoke hub/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Remove hub/ })).not.toBeInTheDocument();
    const hubRow = screen.getByText('hub').closest(`.${rowStyles.row ?? ''}`);
    expect(hubRow?.textContent).toContain('internal service');
    expect(hubRow?.querySelector(`.${rowStyles.internalNote ?? '__never__'}`)).toBeNull();
    expect(
      screen.queryByRole('switch', { name: 'Terminal access for hub' }),
    ).not.toBeInTheDocument();
    expect(within(hubRow as HTMLElement).getByText('—')).toBeInTheDocument();
  });

  it('shows a dash instead of the terminal switch on revoked rows', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    fireEvent.click(screen.getByRole('button', { name: 'Show revoked (1)' }));
    const revokedRow = screen
      .getByText('old-desktop')
      .closest<HTMLElement>(`.${rowStyles.row ?? ''}`);
    expect(revokedRow).not.toBeNull();
    if (revokedRow === null) {
      return;
    }
    expect(within(revokedRow).getByText('—')).toBeInTheDocument();
    expect(
      within(revokedRow).queryByRole('switch', { name: 'Terminal access for old-desktop' }),
    ).not.toBeInTheDocument();
  });

  it('toggles terminal access for work machines and leaves internal machines alone', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    const laptop = screen.getByRole('switch', { name: 'Terminal access for laptop' });
    expect(laptop).toHaveAttribute('aria-checked', 'true');
    expect(laptop).toHaveTextContent('On');

    const spark = screen.getByRole('switch', { name: 'Terminal access for spark-02' });
    expect(spark).toHaveAttribute('aria-checked', 'false');
    expect(spark).toHaveTextContent('Off');

    expect(
      screen.queryByRole('switch', { name: 'Terminal access for hub' }),
    ).not.toBeInTheDocument();

    await act(async () => {
      fireEvent.click(spark);
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.terminalCalls).toEqual([{ name: 'spark-02', allowed: true }]);
    await settle();
    expect(screen.getByRole('switch', { name: 'Terminal access for spark-02' })).toHaveAttribute(
      'aria-checked',
      'true',
    );
  });

  it('removes a revoked machine after confirming past events stay', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    fireEvent.click(screen.getByRole('button', { name: 'Show revoked (1)' }));
    fireEvent.click(screen.getByRole('button', { name: 'Remove old-desktop' }));

    expect(
      screen.getByText(
        'Remove old-desktop? Past events stay, but the machine disappears from this list.',
      ),
    ).toBeInTheDocument();
    expect(client.removeCalls).toEqual([]);

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Confirm removing old-desktop' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.removeCalls).toEqual([5]);
    await settle();
    expect(screen.queryByText('old-desktop')).not.toBeInTheDocument();
  });

  it('cancels removing a revoked machine without calling the hub', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    fireEvent.click(screen.getByRole('button', { name: 'Show revoked (1)' }));
    fireEvent.click(screen.getByRole('button', { name: 'Remove old-desktop' }));
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));

    expect(client.removeCalls).toEqual([]);
    expect(screen.queryByText(/Past events stay/)).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Remove old-desktop' })).toBeInTheDocument();
  });

  it('explains each remove failure inline', async () => {
    const cases: readonly [HubFailure, string][] = [
      [{ kind: 'conflict' }, 'Only revoked machines can be removed. Revoke it first.'],
      [{ kind: 'forbidden' }, "Internal machines can't be removed."],
      [{ kind: 'not_found' }, 'This machine is no longer paired.'],
    ];
    for (const [failure, message] of cases) {
      localStorage.clear();
      const client = new MachinesClient();
      client.removeFailure = failure;
      const view = renderMachines(client);
      await settle();

      fireEvent.click(screen.getByRole('button', { name: 'Show revoked (1)' }));
      fireEvent.click(screen.getByRole('button', { name: 'Remove old-desktop' }));
      await act(async () => {
        fireEvent.click(screen.getByRole('button', { name: 'Confirm removing old-desktop' }));
        await Promise.resolve();
        await Promise.resolve();
      });

      expect(client.removeCalls).toEqual([5]);
      expect(screen.getByRole('alert')).toHaveTextContent(message);
      expect(screen.getByText('old-desktop')).toBeInTheDocument();
      view.unmount();
    }
  });

  it('offers no Remove button on live machines', async () => {
    const client = new MachinesClient();
    renderMachines(client);
    await settle();

    expect(screen.queryByRole('button', { name: /Remove laptop/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Remove spark-01/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Remove spark-02/ })).not.toBeInTheDocument();
  });

  it('keeps machines from an older hub without an id and hides their Remove buttons', async () => {
    const withoutId: readonly PairedMachine[] = [
      {
        name: 'laptop',
        machine: 'laptop',
        pairedAt: at(-30 * 86_400_000),
        lastSeenAt: at(-10_000),
        revoked: false,
        internal: false,
        allowedTerminal: true,
      },
      {
        name: 'old-desktop',
        machine: 'old-desktop',
        pairedAt: at(-60 * 86_400_000),
        lastSeenAt: at(-12 * 86_400_000),
        revoked: true,
        internal: false,
        allowedTerminal: false,
      },
    ];
    const client = new MachinesClient([], withoutId);
    renderMachines(client);
    await settle();

    expect(screen.getByText('laptop')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Remove laptop/ })).not.toBeInTheDocument();

    const laptop = screen.getByRole('switch', { name: 'Terminal access for laptop' });
    await act(async () => {
      fireEvent.click(laptop);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(client.terminalCalls).toEqual([{ name: 'laptop', allowed: false }]);

    fireEvent.click(screen.getByRole('button', { name: 'Revoke laptop' }));
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Confirm revoking laptop' }));
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(client.revokeCalls).toEqual(['laptop']);

    fireEvent.click(screen.getByRole('button', { name: 'Show revoked (2)' }));
    expect(screen.getByText('old-desktop')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Remove old-desktop' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Revoke old-desktop' })).toBeDisabled();
  });

  it('polls pair requests every five seconds and machines every fifteen seconds while visible, and pauses while hidden', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get');
    visibility.mockReturnValue('visible');
    const client = new MachinesClient();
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
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(client.pairRequestCalls).toBe(3);
    expect(client.machineCalls).toBe(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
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

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(client.pairRequestCalls).toBe(6);
    expect(client.machineCalls).toBe(3);
  });
});

describe('PhoneMachines pairing section', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    localStorage.clear();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    localStorage.clear();
  });

  it('adds the pairing section at the top when requests are pending', async () => {
    const client = new MachinesClient();
    renderPhoneMachines(client);
    await settle();

    expect(screen.getByRole('heading', { name: 'Pairing' })).toBeInTheDocument();
    expect(screen.getByRole('region', { name: 'Pairing request KQ7-M4X' })).toBeInTheDocument();
    expect(screen.getByText('KQ7-M4X')).toBeInTheDocument();
    expect(screen.getByText('expires in 4:48')).toBeInTheDocument();
  });

  it('leaves the hardware screen alone when nothing is pending', async () => {
    const client = new MachinesClient([]);
    renderPhoneMachines(client);
    await settle();

    expect(screen.queryByRole('heading', { name: 'Pairing' })).not.toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Machines' })).toBeInTheDocument();
    expect(screen.getByText('Waiting for machine metrics.')).toBeInTheDocument();
  });

  it('hides revoked machines on the phone and reveals them with Show revoked', async () => {
    const client = new MachinesClient([]);
    renderPhoneMachines(client);
    await settle();

    const paired = screen.getByRole('region', { name: 'Paired machines' });
    expect(within(paired).queryByText('old-desktop')).not.toBeInTheDocument();
    expect(within(paired).queryByRole('button', { name: /Revoke hub/ })).not.toBeInTheDocument();

    const toggle = within(paired).getByRole('button', { name: 'Show revoked (1)' });
    expect(toggle).toHaveAttribute('aria-pressed', 'false');
    fireEvent.click(toggle);

    expect(within(paired).getByText('old-desktop')).toBeInTheDocument();
    expect(within(paired).getByText('revoked')).toBeInTheDocument();
    expect(within(paired).getByRole('button', { name: 'Revoke old-desktop' })).toBeDisabled();
    expect(within(paired).getByRole('button', { name: 'Remove old-desktop' })).toBeInTheDocument();
    expect(toggle).toHaveTextContent('Hide revoked');
    expect(within(paired).getAllByText('—').length).toBeGreaterThanOrEqual(1);
  });

  it('removes a revoked machine from the phone layout', async () => {
    const client = new MachinesClient([]);
    renderPhoneMachines(client);
    await settle();

    fireEvent.click(screen.getByRole('button', { name: 'Show revoked (1)' }));
    fireEvent.click(screen.getByRole('button', { name: 'Remove old-desktop' }));
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Confirm removing old-desktop' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(client.removeCalls).toEqual([5]);
    await settle();
    expect(screen.queryByText('old-desktop')).not.toBeInTheDocument();
  });
});
