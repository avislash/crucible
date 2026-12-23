import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  ClientStatus,
  HubClient,
  HubStatus,
  PairedMachine,
  PairRequest,
  TerminalChannel,
  Unsubscribe,
} from '../api/client';
import { CLIENT_MACHINE_STORAGE_KEY } from '../machines/clientStatus';
import { PhoneMachines } from '../phone/PhoneMachines';
import { HubProvider } from '../state/hub';
import { ClientChip } from './ClientChip';

const BASE = Date.parse('2026-12-11T14:00:00.000Z');

function at(offsetMs: number): string {
  return new Date(BASE + offsetMs).toISOString();
}

const GOOD_STATUS: ClientStatus = {
  routeMode: 'proxy',
  relayOk: true,
  hubReachable: true,
  recordingModelCalls: true,
  recordingHookEvents: true,
  caExpiresAt: '2027-01-15T12:00:00.000Z',
  caHosts: ['api.anthropic.com'],
  remoteControlPossible: true,
  version: '0.4.2',
  uptimeS: 3 * 3600 + 12 * 60,
};

function machine(overrides: Partial<PairedMachine> = {}): PairedMachine {
  return {
    id: 1,
    name: 'laptop',
    machine: 'laptop',
    pairedAt: at(-30 * 86_400_000),
    lastSeenAt: at(-10_000),
    revoked: false,
    internal: false,
    allowedTerminal: true,
    ...overrides,
  };
}

function withStatus(
  status: Partial<ClientStatus> = {},
  receivedOffsetMs = -10_000,
  overrides: Partial<PairedMachine> = {},
): PairedMachine {
  return machine({
    clientStatus: { ...GOOD_STATUS, ...status },
    clientStatusReceivedAt: at(receivedOffsetMs),
    ...overrides,
  });
}

function gapEventRaw(
  offsetMs: number,
  data: Readonly<Record<string, unknown>> = {},
  idSuffix = 'E',
): Readonly<Record<string, unknown>> {
  return {
    v: 1,
    id: `evt_01JD6R2V5Q8Z4N7K3M9X2B1C0${idSuffix}`,
    ts: at(offsetMs),
    machine: 'laptop|unknown',
    session: null,
    parent_session: null,
    harness: 'claude-code',
    kind: 'gap',
    source: 'gateway',
    target: '',
    data: {
      reason: 'unrecorded',
      cause: 'missing_token',
      model: 'claude-opus-5-5',
      class: 'turn',
      claude_session_id: 'c356162f-d0e1-4f6a-9b2c-123456789abc',
      request_bytes: 12345,
      count: 50,
      ...data,
    },
  };
}

class StubClient implements HubClient {
  readonly name = 'stub';
  machineList: PairedMachine[];
  machineCalls = 0;
  pairRequestCalls = 0;
  private readonly eventListeners = new Set<(raw: unknown) => void>();

  constructor(machines: readonly PairedMachine[] = []) {
    this.machineList = [...machines];
  }

  status(): HubStatus {
    return 'live';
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
      // The sign-in requirement never changes.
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
    return Promise.resolve(this.machineList.map((entry) => ({ ...entry })));
  }

  revokeMachine(): Promise<void> {
    return Promise.resolve();
  }

  removeMachine(): Promise<void> {
    return Promise.resolve();
  }

  setMachineTerminalAllowed(): Promise<void> {
    return Promise.resolve();
  }

  terminals(): Promise<never[]> {
    return Promise.resolve([]);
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

  emit(raw: unknown): void {
    for (const listener of [...this.eventListeners]) {
      listener(raw);
    }
  }

  terminal(): TerminalChannel {
    throw new Error('terminals are not used in client chip tests');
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

function renderChip(client: StubClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <ClientChip />
    </HubProvider>,
  );
}

function renderPhone(client: StubClient): ReturnType<typeof render> {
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

function stateButtonFor(text: string): HTMLButtonElement {
  const span = screen.getByText(text);
  const button = span.closest('button');
  if (!(button instanceof HTMLButtonElement)) {
    throw new Error(`no state button for ${text}`);
  }
  return button;
}

describe('ClientChip', () => {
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

  it('shows each state with its colour and text', async () => {
    const cases: readonly [PairedMachine, string, string, string][] = [
      [machine(), 'laptop · not seen', 'muted', 'var(--text-muted)'],
      [withStatus({ relayOk: false }), 'laptop · relay failing', 'danger', 'var(--danger)'],
      [withStatus({ routeMode: 'off' }), 'laptop · not routed', 'link', 'var(--link)'],
      [withStatus({ hubReachable: false }), 'laptop · direct, hub down', 'warn', 'var(--warn)'],
      [withStatus({ routeMode: 'base-url' }), 'laptop · via hub (old route)', 'ok', 'var(--ok)'],
      [withStatus(), 'laptop · via hub', 'ok', 'var(--ok)'],
    ];

    for (const [item, text, tone, color] of cases) {
      localStorage.clear();
      const client = new StubClient([item]);
      const view = renderChip(client);
      await settle();

      const button = stateButtonFor(text);
      expect(button).toHaveAttribute('data-tone', tone);
      expect(button.getAttribute('style')).toContain(`color: ${color}`);
      view.unmount();
    }
  });

  it('uses the 120 s staleness boundary against the browser clock', async () => {
    const fresh = renderChip(new StubClient([withStatus({}, -120_000)]));
    await settle();
    expect(screen.getByText('laptop · via hub')).toBeInTheDocument();
    fresh.unmount();

    renderChip(new StubClient([withStatus({}, -120_001)]));
    await settle();
    const button = stateButtonFor('laptop · not seen');
    expect(button).toHaveAttribute('data-tone', 'muted');
  });

  it('treats a machine from an older hub without client status as not seen', async () => {
    const client = new StubClient([machine()]);
    renderChip(client);
    await settle();

    const button = stateButtonFor('laptop · not seen');
    expect(button).toHaveAttribute('data-tone', 'muted');
    expect(button.getAttribute('title')).toContain('No client status reported');
    expect(button.getAttribute('aria-label')).toContain(
      "the crucible service on laptop isn't reporting; run `crucible doctor` there",
    );
  });

  it('shows the picker only when more than one live work machine exists', async () => {
    const zero = renderChip(new StubClient([]));
    await settle();
    expect(screen.queryByRole('combobox', { name: 'This browser is on' })).not.toBeInTheDocument();
    expect(screen.getByText('—')).toBeInTheDocument();
    zero.unmount();

    const single = renderChip(
      new StubClient([
        withStatus(),
        machine({ id: 2, name: 'hub', internal: true }),
        machine({ id: 3, name: 'old-desktop', revoked: true }),
      ]),
    );
    await settle();
    expect(screen.queryByRole('combobox', { name: 'This browser is on' })).not.toBeInTheDocument();
    expect(screen.getByText('laptop · via hub')).toBeInTheDocument();
    single.unmount();

    const multiple = renderChip(
      new StubClient([withStatus(), withStatus({}, -10_000, { id: 2, name: 'spark-01' })]),
    );
    await settle();
    const select = screen.getByRole('combobox', { name: 'This browser is on' });
    expect(select).toHaveValue('');
    expect(screen.getByText('This browser is on:')).toBeInTheDocument();
    expect(screen.getByRole('option', { name: 'browser' })).toBeInTheDocument();
    expect(screen.queryByText(/ · /)).not.toBeInTheDocument();
    multiple.unmount();
  });

  it('remembers the picked machine and restores it on the next render', async () => {
    const client = new StubClient([
      withStatus(),
      withStatus({}, -10_000, { id: 2, name: 'spark-01' }),
    ]);
    const first = renderChip(client);
    await settle();

    const select = screen.getByRole('combobox', { name: 'This browser is on' });
    fireEvent.change(select, { target: { value: 'spark-01' } });

    expect(localStorage.getItem(CLIENT_MACHINE_STORAGE_KEY)).toBe('spark-01');
    expect(screen.getByText('spark-01 · via hub')).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'This browser is on' })).toHaveValue('spark-01');
    first.unmount();

    renderChip(client);
    await settle();
    expect(screen.getByRole('combobox', { name: 'This browser is on' })).toHaveValue('spark-01');
    expect(screen.getByText('spark-01 · via hub')).toBeInTheDocument();
  });

  it('falls back when the remembered machine is gone', async () => {
    localStorage.setItem(CLIENT_MACHINE_STORAGE_KEY, 'spark-01');

    const oneLeft = renderChip(new StubClient([withStatus()]));
    await settle();
    expect(screen.queryByRole('combobox', { name: 'This browser is on' })).not.toBeInTheDocument();
    expect(screen.getByText('laptop · via hub')).toBeInTheDocument();
    oneLeft.unmount();

    renderChip(
      new StubClient([withStatus(), withStatus({}, -10_000, { id: 2, name: 'spark-02' })]),
    );
    await settle();
    expect(screen.getByRole('combobox', { name: 'This browser is on' })).toHaveValue('');
    expect(screen.queryByText(/ · /)).not.toBeInTheDocument();
  });

  it('shows the tooltip text on the trigger and a keyboard-accessible popover on click', async () => {
    const client = new StubClient([withStatus({}, -12_000)]);
    renderChip(client);
    await settle();

    const button = stateButtonFor('laptop · via hub');
    const title = button.getAttribute('title');
    expect(title).toContain('Relay mode: proxy');
    expect(title).toContain('Recording: model calls on, hook events on');
    expect(title).toContain('CA valid until 2027-01-15, for api.anthropic.com');
    expect(title).toContain('Remote Control available');
    expect(title).toContain('Version 0.4.2 · uptime 3 h 12 min');
    expect(title).toContain('Last report 12 s ago');
    expect(button.getAttribute('aria-label')).toBe(title);

    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
    button.focus();
    fireEvent.click(button);

    const popover = screen.getByRole('tooltip');
    expect(popover).toHaveTextContent('Relay mode: proxy');
    expect(popover).toHaveTextContent('Recording: model calls on, hook events on');
    expect(popover).toHaveTextContent('CA valid until 2027-01-15, for api.anthropic.com');
    expect(popover).toHaveTextContent('Remote Control available');
    expect(popover).toHaveTextContent('Version 0.4.2 · uptime 3 h 12 min');
    expect(popover).toHaveTextContent('Last report 12 s ago');
    expect(button).toHaveAttribute('aria-expanded', 'true');
    expect(button).toHaveAttribute('aria-controls', popover.id);

    fireEvent.keyDown(document, { key: 'Escape' });
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
    expect(button).toHaveFocus();
  });

  it('adds the doctor hint to the popover for a grey state', async () => {
    renderChip(new StubClient([machine()]));
    await settle();

    const button = stateButtonFor('laptop · not seen');
    fireEvent.click(button);

    const popover = screen.getByRole('tooltip');
    expect(popover).toHaveTextContent('No client status reported');
    expect(popover).toHaveTextContent(
      "the crucible service on laptop isn't reporting; run `crucible doctor` there",
    );
  });

  it('turns amber for an unrecorded gap within 10 minutes and returns green after it', async () => {
    const client = new StubClient([withStatus({}, 20 * 60_000)]);
    const view = renderChip(client);
    await settle();
    expect(screen.getByText('laptop · via hub')).toBeInTheDocument();

    await act(async () => {
      client.emit(gapEventRaw(-5 * 60_000));
      await Promise.resolve();
      await Promise.resolve();
    });

    const amber = stateButtonFor('laptop · calls not recorded');
    expect(amber).toHaveAttribute('data-tone', 'warn');
    expect(amber.getAttribute('style')).toContain('color: var(--warn)');
    const title = amber.getAttribute('title') ?? '';
    expect(title).toContain('crucible service on laptop needs a restart or update');
    expect(title).toContain('restart or update the crucible service on laptop');

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5 * 60_000 + 1000);
    });
    expect(screen.getByText('laptop · via hub')).toBeInTheDocument();
    view.unmount();
  });

  it('shows the cause and the pairing fix in the tooltip', async () => {
    const client = new StubClient([withStatus({}, 20 * 60_000)]);
    renderChip(client);
    await settle();

    await act(async () => {
      client.emit(gapEventRaw(-1000, { cause: 'invalid_token', count: 2 }));
      await Promise.resolve();
      await Promise.resolve();
    });

    const button = stateButtonFor('laptop · calls not recorded');
    const title = button.getAttribute('title') ?? '';
    expect(title).toContain('machine token not accepted');
    expect(title).toContain('run crucible pair --force');
  });

  it('shares one 15 s poller between chips while visible and pauses while hidden', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get');
    visibility.mockReturnValue('visible');
    const client = new StubClient([withStatus()]);
    render(
      <HubProvider client={client}>
        <ClientChip />
        <ClientChip />
      </HubProvider>,
    );
    await settle();

    expect(client.machineCalls).toBe(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(14_999);
    });
    expect(client.machineCalls).toBe(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(client.machineCalls).toBe(2);

    visibility.mockReturnValue('hidden');
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'));
      await Promise.resolve();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(client.machineCalls).toBe(2);

    visibility.mockReturnValue('visible');
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'));
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(client.machineCalls).toBe(3);
  });
});

describe('PhoneMachines client state line', () => {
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

  it('shows the chosen machine state line at the top of the screen', async () => {
    const client = new StubClient([withStatus({}, -12_000)]);
    renderPhone(client);
    await settle();

    const line = screen.getByText('laptop · via hub');
    expect(line.closest('[data-tone]')).toHaveAttribute('data-tone', 'ok');
    expect(line.closest('[data-tone]')).toHaveAttribute(
      'title',
      expect.stringContaining('Relay mode: proxy'),
    );

    const heading = screen.getByRole('heading', { name: 'Machines' });
    expect(heading.compareDocumentPosition(line) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('uses the remembered machine when several machines are live', async () => {
    localStorage.setItem(CLIENT_MACHINE_STORAGE_KEY, 'spark-01');
    const client = new StubClient([
      withStatus(),
      withStatus({ hubReachable: false }, -10_000, { id: 2, name: 'spark-01' }),
    ]);
    renderPhone(client);
    await settle();

    const line = screen.getByText('spark-01 · direct, hub down');
    expect(line.closest('[data-tone]')).toHaveAttribute('data-tone', 'warn');
  });

  it('shows no state line when several machines are live and none is chosen', async () => {
    const client = new StubClient([
      withStatus(),
      withStatus({}, -10_000, { id: 2, name: 'spark-01' }),
    ]);
    renderPhone(client);
    await settle();

    expect(screen.queryByText(/ · /)).not.toBeInTheDocument();
  });
});
