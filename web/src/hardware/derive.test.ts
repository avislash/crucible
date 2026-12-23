import { beforeEach, describe, expect, it } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import type { NodeRef } from '../state/nodes';
import {
  deriveMachines,
  linkedMachineHosts,
  OFFLINE_AFTER_MS,
  type HardwareMachine,
} from './derive';

const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const SESSION = 'cs_aaaaaaaaaaaaaaaa';
const OTHER_SESSION = 'cs_bbbbbbbbbbbbbbbb';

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

function makeEvent(overrides: Readonly<Record<string, unknown>>): CrucibleEvent {
  const index = nextIndex;
  nextIndex += 1;
  const result = parseEvent({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: new Date(BASE + index * 1000).toISOString(),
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

function metric(
  host: string,
  name: string,
  value: number,
  unit: string,
  ts?: string,
): CrucibleEvent {
  return makeEvent({
    kind: 'metric',
    machine: host,
    data: { host, name, value, unit },
    ...(ts === undefined ? {} : { ts }),
  });
}

function sessionStart(machine: string, session: string, ts?: string): CrucibleEvent {
  return makeEvent({
    kind: 'session.start',
    machine,
    session,
    data: { claude_session_id: session },
    ...(ts === undefined ? {} : { ts }),
  });
}

function sessionEnd(machine: string, session: string, ts?: string): CrucibleEvent {
  return makeEvent({
    kind: 'session.end',
    machine,
    session,
    data: { claude_session_id: session },
    ...(ts === undefined ? {} : { ts }),
  });
}

function machineFor(machines: readonly HardwareMachine[], host: string): HardwareMachine {
  const machine = machines.find((entry) => entry.host === host);
  if (machine === undefined) {
    throw new Error(`missing machine ${host}`);
  }
  return machine;
}

function mockHardwareEvents(): readonly CrucibleEvent[] {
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

describe('deriveMachines', () => {
  beforeEach(() => {
    nextIndex = 0;
  });

  it('derives one machine per metric host in client, hub, spark order', () => {
    const events = mockHardwareEvents();
    const machines = deriveMachines(events, BASE + 60_000);

    expect(machines.map((machine) => machine.host)).toEqual([
      'laptop',
      'hub',
      'spark-01',
      'spark-02',
    ]);
  });

  it('derives role-specific bars, descriptions and selection nodes', () => {
    const machines = deriveMachines(mockHardwareEvents(), BASE + 60_000);

    const laptop = machineFor(machines, 'laptop');
    expect(laptop.role).toBe('client');
    expect(laptop.description).toBe('client · 1 harness');
    expect(laptop.powerText).toBe('38 W');
    expect(laptop.temperatureText).toBe('62°C');
    expect(laptop.temperatureTone).toBe('normal');
    expect(laptop.bars.map((bar) => bar.label)).toEqual(['CPU', 'RAM', 'GPU']);
    expect(laptop.bars.map((bar) => bar.value)).toEqual(['37%', '12.4 / 32 GB', '4%']);
    expect(laptop.bars[1]?.percent).toBeCloseTo(38.75);
    expect(laptop.node).toEqual({ kind: 'agent', session: SESSION });
    expect(laptop.ariaLabel).toBe('laptop, client · 1 harness, 62°C, CPU 37%');

    const hub = machineFor(machines, 'hub');
    expect(hub.role).toBe('hub');
    expect(hub.description).toBe('hub · Ohio');
    expect(hub.powerText).toBe('VPS');
    expect(hub.temperatureText).toBe('—');
    expect(hub.temperatureTone).toBe('muted');
    expect(hub.bars.map((bar) => bar.label)).toEqual(['CPU', 'RAM', 'Disk']);
    expect(hub.bars.map((bar) => bar.value)).toEqual(['15%', '6.3 / 16 GB', '184.2 / 512 GB']);
    expect(hub.bars[2]?.percent).toBeCloseTo((184.2 / 512) * 100);
    expect(hub.node).toEqual({ kind: 'hub' });
    expect(hub.ariaLabel).toBe('hub, hub · Ohio, CPU 15%');

    const spark = machineFor(machines, 'spark-01');
    expect(spark.role).toBe('spark');
    expect(spark.description).toBe('DGX Spark · model server');
    expect(spark.powerText).toBe('91.3 W');
    expect(spark.temperatureText).toBe('58°C');
    expect(spark.bars.map((bar) => bar.label)).toEqual(['GPU', 'Unified mem', 'CPU']);
    expect(spark.bars.map((bar) => bar.value)).toEqual(['63%', '41.7 / 128 GB', '23%']);
    expect(spark.bars[1]?.percent).toBeCloseTo((41.7 / 128) * 100);
    expect(spark.node).toEqual({ kind: 'model', provider: 'deepseek' });
    expect(spark.ariaLabel).toBe('spark-01, DGX Spark · model server, 58°C, CPU 23%');

    expect(machineFor(machines, 'spark-02').temperatureText).toBe('60°C');
  });

  it('uses the latest value for each metric name even when events are out of order', () => {
    const events = [
      metric('laptop', 'cpu_percent', 10, '%', '2026-11-24T14:00:00.000Z'),
      metric('laptop', 'cpu_percent', 20, '%', '2026-11-24T14:00:02.000Z'),
      metric('laptop', 'cpu_percent', 15, '%', '2026-11-24T14:00:01.000Z'),
    ];
    const laptop = machineFor(deriveMachines(events, BASE + 5000), 'laptop');
    expect(laptop.metrics.cpuPercent).toBe(20);
  });

  it('marks a host offline after ten seconds without a metric', () => {
    const ts = '2026-11-24T14:00:00.000Z';
    const events = [metric('laptop', 'cpu_percent', 10, '%', ts)];
    const metricAt = Date.parse(ts);

    expect(
      machineFor(deriveMachines(events, metricAt + OFFLINE_AFTER_MS - 1), 'laptop').online,
    ).toBe(true);
    expect(machineFor(deriveMachines(events, metricAt + OFFLINE_AFTER_MS), 'laptop').online).toBe(
      false,
    );
    expect(
      machineFor(deriveMachines(events, metricAt + OFFLINE_AFTER_MS), 'laptop').lastSeenText,
    ).toBe('10 s ago');
    expect(machineFor(deriveMachines(events, metricAt + 4 * 60_000), 'laptop').lastSeenText).toBe(
      '4 min ago',
    );
  });

  it('shows dashes and empty bars for missing metrics', () => {
    const events = [metric('laptop', 'cpu_percent', 10, '%')];
    const laptop = machineFor(deriveMachines(events, BASE + 1000), 'laptop');

    expect(laptop.metrics.memoryGb).toBeNull();
    expect(laptop.bars.map((bar) => bar.label)).toEqual(['CPU', 'RAM', 'GPU']);
    expect(laptop.bars[1]?.value).toBe('—');
    expect(laptop.bars[1]?.percent).toBeNull();
    expect(laptop.bars[2]?.value).toBe('—');
    expect(laptop.bars[2]?.percent).toBeNull();
    expect(laptop.powerText).toBe('—');
    expect(laptop.temperatureText).toBe('—');
    expect(laptop.temperatureTone).toBe('muted');
    expect(laptop.ariaLabel).toBe('laptop, client · 0 harnesses, CPU 10%');
    expect(laptop.node).toBeNull();
  });

  it('colours the temperature at the documented thresholds', () => {
    const cases = [
      { value: 69, text: '69°C', tone: 'normal' },
      { value: 70, text: '70°C', tone: 'warm' },
      { value: 79, text: '79°C', tone: 'warm' },
      { value: 80, text: '80°C', tone: 'hot' },
      { value: 95, text: '95°C', tone: 'hot' },
    ] as const;

    for (const item of cases) {
      const events = [
        metric('laptop', 'cpu_percent', 10, '%'),
        metric('laptop', 'temperature_c', item.value, '°C'),
      ];
      const laptop = machineFor(deriveMachines(events, BASE + 1000), 'laptop');
      expect(laptop.temperatureText).toBe(item.text);
      expect(laptop.temperatureTone).toBe(item.tone);
    }
  });

  it('selects the most recently active agent on a client', () => {
    const events = [
      metric('laptop', 'cpu_percent', 10, '%', '2026-11-24T13:59:00.000Z'),
      sessionStart('laptop', SESSION, '2026-11-24T14:00:00.000Z'),
      sessionStart('laptop', OTHER_SESSION, '2026-11-24T14:01:00.000Z'),
    ];
    const laptop = machineFor(deriveMachines(events, BASE + 60_000), 'laptop');

    expect(laptop.description).toBe('client · 2 harnesses');
    expect(laptop.node).toEqual({ kind: 'agent', session: OTHER_SESSION });
  });

  it('ignores ended sessions when choosing the client card node', () => {
    const events = [
      sessionStart('laptop', SESSION, '2026-11-24T14:00:00.000Z'),
      sessionStart('laptop', OTHER_SESSION, '2026-11-24T14:01:00.000Z'),
      sessionEnd('laptop', OTHER_SESSION, '2026-11-24T14:02:00.000Z'),
      metric('laptop', 'cpu_percent', 10, '%', '2026-11-24T14:03:00.000Z'),
    ];
    const laptop = machineFor(deriveMachines(events, BASE + 240_000), 'laptop');

    expect(laptop.node).toEqual({ kind: 'agent', session: SESSION });
  });

  it('falls back to a client profile for an unknown host', () => {
    const events = [metric('desktop', 'cpu_percent', 5, '%')];
    const desktop = machineFor(deriveMachines(events, BASE + 1000), 'desktop');

    expect(desktop.role).toBe('client');
    expect(desktop.description).toBe('client · 0 harnesses');
    expect(desktop.bars.map((bar) => bar.label)).toEqual(['CPU', 'RAM', 'GPU']);
    expect(desktop.bars[1]?.value).toBe('—');
  });

  it('creates no card for a host without metrics', () => {
    expect(deriveMachines([sessionStart('laptop', SESSION)], BASE)).toHaveLength(0);
  });
});

describe('linkedMachineHosts', () => {
  beforeEach(() => {
    nextIndex = 0;
  });

  it('maps every selectable node to the machines it runs on', () => {
    const events = mockHardwareEvents();
    const machines = deriveMachines(events, BASE + 60_000);

    const hostsFor = (node: NodeRef | null): readonly string[] => [
      ...linkedMachineHosts(events, node, machines),
    ];

    expect(hostsFor(null)).toEqual([]);
    expect(hostsFor({ kind: 'agent', session: SESSION })).toEqual(['laptop']);
    expect(hostsFor({ kind: 'station', session: SESSION, station: 'shell' })).toEqual(['laptop']);
    expect(hostsFor({ kind: 'hub' })).toEqual(['hub']);
    expect(hostsFor({ kind: 'mcp', server: 'search' })).toEqual(['hub']);
    expect(hostsFor({ kind: 'model', provider: 'anthropic' })).toEqual(['hub']);
    expect(hostsFor({ kind: 'model', provider: 'other' })).toEqual(['hub']);
    expect(hostsFor({ kind: 'model', provider: 'deepseek' })).toEqual(['spark-01', 'spark-02']);
  });
});
