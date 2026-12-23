import { act, fireEvent, render, screen, within } from '@testing-library/react';
import type { ReactElement } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import { HubProvider } from '../state/hub';
import { nodeKey, type NodeRef } from '../state/nodes';
import { SelectionProvider } from '../state/SelectionProvider';
import { useSelection } from '../state/selection';
import { OFFLINE_AFTER_MS } from './derive';
import { HardwarePanel } from './HardwarePanel';
import hardwareStyles from './hardware.module.css';

const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const TS = '2026-11-24T14:00:00.000Z';
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const SESSION = 'cs_aaaaaaaaaaaaaaaa';

let nextEventIndex = 0;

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

  recent(limit: number): Promise<readonly unknown[]> {
    return Promise.resolve([]).then((events) => events.slice(-Math.max(0, Math.floor(limit))));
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

function encodeBase32(value: number, length: number): string {
  let out = '';
  let current = value;
  for (let index = 0; index < length; index += 1) {
    out = `${ID_CHARS[current % ID_CHARS.length] ?? '0'}${out}`;
    current = Math.floor(current / ID_CHARS.length);
  }
  return out;
}

function makeEvent(overrides: Readonly<Record<string, unknown>>): CrucibleEvent {
  const index = nextEventIndex;
  nextEventIndex += 1;
  const result = parseEvent({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: TS,
    machine: 'laptop',
    session: SESSION,
    parent_session: null,
    harness: 'claude-code',
    kind: 'metric',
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

function metric(host: string, name: string, value: number, unit: string): CrucibleEvent {
  return makeEvent({ kind: 'metric', machine: host, data: { host, name, value, unit } });
}

function sessionStart(machine: string, session: string): CrucibleEvent {
  return makeEvent({
    kind: 'session.start',
    machine,
    session,
    data: { claude_session_id: session },
  });
}

function fullMetrics(): readonly CrucibleEvent[] {
  return [
    metric('laptop', 'cpu_percent', 37.2, '%'),
    metric('laptop', 'memory_gb', 12.4, 'GB'),
    metric('laptop', 'gpu_percent', 4.1, '%'),
    metric('laptop', 'temperature_c', 61.5, '°C'),
    metric('laptop', 'power_w', 38, 'W'),
    metric('hub', 'cpu_percent', 14.6, '%'),
    metric('hub', 'memory_gb', 6.3, 'GB'),
    metric('hub', 'disk_gb', 184.2, 'GB'),
    metric('spark-01', 'cpu_percent', 22.8, '%'),
    metric('spark-01', 'memory_gb', 41.7, 'GB'),
    metric('spark-01', 'gpu_percent', 63.4, '%'),
    metric('spark-01', 'temperature_c', 58.2, '°C'),
    metric('spark-01', 'power_w', 91.3, 'W'),
    metric('spark-02', 'cpu_percent', 19.4, '%'),
    metric('spark-02', 'memory_gb', 39.2, 'GB'),
    metric('spark-02', 'gpu_percent', 71.8, '%'),
    metric('spark-02', 'temperature_c', 60.1, '°C'),
    metric('spark-02', 'power_w', 96.7, 'W'),
    sessionStart('laptop', SESSION),
  ];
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

interface SelectButtonProps {
  readonly node: NodeRef;
  readonly label: string;
}

function SelectButton({ node, label }: SelectButtonProps): ReactElement {
  const { select } = useSelection();
  return (
    <button
      type="button"
      onClick={() => {
        select(node);
      }}
    >
      {label}
    </button>
  );
}

function renderPanel(client: TestClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <SelectionProvider>
        <SelectionProbe />
        <HardwarePanel />
        <SelectButton
          node={{ kind: 'station', session: SESSION, station: 'shell' }}
          label="Select station"
        />
        <SelectButton node={{ kind: 'model', provider: 'deepseek' }} label="Select DeepSeek" />
        <SelectButton node={{ kind: 'model', provider: 'anthropic' }} label="Select cloud" />
        <SelectButton node={{ kind: 'mcp', server: 'search' }} label="Select MCP" />
      </SelectionProvider>
    </HubProvider>,
  );
}

function card(name: string): HTMLElement {
  return screen.getByRole('button', { name });
}

describe('HardwarePanel', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE));
    nextEventIndex = 0;
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders the empty state until metrics arrive', async () => {
    const client = new TestClient();
    renderPanel(client);

    expect(screen.getByText('Waiting for machine metrics.')).toBeInTheDocument();

    await emitAll(client, fullMetrics());

    expect(screen.queryByText('Waiting for machine metrics.')).not.toBeInTheDocument();
  });

  it('renders one card per machine in role order with the documented names', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, fullMetrics());

    const cards = screen.getAllByRole('button', { name: /^(laptop|hub|spark-)/ });
    expect(cards.map((entry) => entry.getAttribute('aria-label'))).toEqual([
      'laptop, client · 1 harness, 62°C, CPU 37%',
      'hub, hub · Ohio, CPU 15%',
      'spark-01, DGX Spark · model server, 58°C, CPU 23%',
      'spark-02, DGX Spark · model server, 60°C, CPU 19%',
    ]);

    for (const entry of cards) {
      expect(entry).toHaveAttribute('aria-pressed', 'false');
    }

    const laptop = card('laptop, client · 1 harness, 62°C, CPU 37%');
    expect(laptop).toHaveTextContent('38 W · 62°C');
    expect(laptop).toHaveTextContent('12.4 / 32 GB');
    expect(laptop).toHaveTextContent('4%');

    const hub = card('hub, hub · Ohio, CPU 15%');
    expect(hub).toHaveTextContent('VPS · —');
    expect(hub).toHaveTextContent('184.2 / 512 GB');

    const spark = card('spark-01, DGX Spark · model server, 58°C, CPU 23%');
    expect(spark).toHaveTextContent('91.3 W · 58°C');
    expect(spark).toHaveTextContent('41.7 / 128 GB');
  });

  it('toggles a client card to its most recently active agent', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, fullMetrics());

    const laptop = card('laptop, client · 1 harness, 62°C, CPU 37%');
    const hub = card('hub, hub · Ohio, CPU 15%');

    fireEvent.click(laptop);

    expect(screen.getByTestId('selection')).toHaveTextContent(`agent:${SESSION}`);
    expect(laptop).toHaveAttribute('aria-pressed', 'true');
    expect(laptop.className).toContain(hardwareStyles.selected ?? '');
    expect(hub).toHaveAttribute('aria-pressed', 'false');
    expect(hub.className).toContain(hardwareStyles.dim ?? '');

    fireEvent.click(laptop);

    expect(screen.getByTestId('selection')).toHaveTextContent('none');
    expect(laptop).toHaveAttribute('aria-pressed', 'false');
    expect(laptop.className).not.toContain(hardwareStyles.dim ?? '');
  });

  it('toggles the hub card to the hub node', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, fullMetrics());

    const laptop = card('laptop, client · 1 harness, 62°C, CPU 37%');
    const hub = card('hub, hub · Ohio, CPU 15%');

    fireEvent.click(hub);

    expect(screen.getByTestId('selection')).toHaveTextContent('hub');
    expect(hub).toHaveAttribute('aria-pressed', 'true');
    expect(hub.className).toContain(hardwareStyles.selected ?? '');
    expect(laptop.className).toContain(hardwareStyles.dim ?? '');
  });

  it('highlights both sparks when either spark card is toggled', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, fullMetrics());

    const laptop = card('laptop, client · 1 harness, 62°C, CPU 37%');
    const hub = card('hub, hub · Ohio, CPU 15%');
    const first = card('spark-01, DGX Spark · model server, 58°C, CPU 23%');
    const second = card('spark-02, DGX Spark · model server, 60°C, CPU 19%');

    fireEvent.click(first);

    expect(screen.getByTestId('selection')).toHaveTextContent('model:deepseek');
    expect(first).toHaveAttribute('aria-pressed', 'true');
    expect(second).toHaveAttribute('aria-pressed', 'true');
    expect(first.className).toContain(hardwareStyles.selected ?? '');
    expect(second.className).toContain(hardwareStyles.selected ?? '');
    expect(laptop.className).toContain(hardwareStyles.dim ?? '');
    expect(hub.className).toContain(hardwareStyles.dim ?? '');

    fireEvent.click(second);

    expect(screen.getByTestId('selection')).toHaveTextContent('none');
    expect(first).toHaveAttribute('aria-pressed', 'false');
    expect(second).toHaveAttribute('aria-pressed', 'false');
  });

  it('highlights the machines a node selected elsewhere runs on', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, fullMetrics());

    const laptop = card('laptop, client · 1 harness, 62°C, CPU 37%');
    const hub = card('hub, hub · Ohio, CPU 15%');
    const first = card('spark-01, DGX Spark · model server, 58°C, CPU 23%');
    const second = card('spark-02, DGX Spark · model server, 60°C, CPU 19%');

    fireEvent.click(screen.getByRole('button', { name: 'Select station' }));
    expect(screen.getByTestId('selection')).toHaveTextContent(`station:${SESSION}:shell`);
    expect(laptop).toHaveAttribute('aria-pressed', 'true');
    expect(hub.className).toContain(hardwareStyles.dim ?? '');
    expect(first.className).toContain(hardwareStyles.dim ?? '');

    fireEvent.click(screen.getByRole('button', { name: 'Select cloud' }));
    expect(screen.getByTestId('selection')).toHaveTextContent('model:anthropic');
    expect(hub).toHaveAttribute('aria-pressed', 'true');
    expect(laptop.className).toContain(hardwareStyles.dim ?? '');
    expect(first.className).toContain(hardwareStyles.dim ?? '');

    fireEvent.click(screen.getByRole('button', { name: 'Select MCP' }));
    expect(screen.getByTestId('selection')).toHaveTextContent('mcp:search');
    expect(hub).toHaveAttribute('aria-pressed', 'true');

    fireEvent.click(screen.getByRole('button', { name: 'Select DeepSeek' }));
    expect(screen.getByTestId('selection')).toHaveTextContent('model:deepseek');
    expect(first).toHaveAttribute('aria-pressed', 'true');
    expect(second).toHaveAttribute('aria-pressed', 'true');
    expect(laptop.className).toContain(hardwareStyles.dim ?? '');
    expect(hub.className).toContain(hardwareStyles.dim ?? '');
  });

  it('marks every host offline after ten seconds without metrics', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, fullMetrics());

    const laptop = card('laptop, client · 1 harness, 62°C, CPU 37%');
    expect(within(laptop).queryByText('offline')).not.toBeInTheDocument();

    act(() => {
      vi.advanceTimersByTime(OFFLINE_AFTER_MS);
    });

    expect(within(laptop).getByText('offline')).toBeInTheDocument();
  });

  it('shows dashes and leaves bars empty for missing metrics', async () => {
    const client = new TestClient();
    renderPanel(client);
    await emitAll(client, [metric('laptop', 'cpu_percent', 10, '%')]);

    const laptop = card('laptop, client · 0 harnesses, CPU 10%');
    expect(within(laptop).getAllByText('—')).toHaveLength(4);

    const fillClass = hardwareStyles.fill;
    expect(fillClass).toBeDefined();
    if (fillClass !== undefined) {
      expect(laptop.querySelectorAll(`.${fillClass}`)).toHaveLength(1);
    }
  });
});
