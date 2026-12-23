import { describe, expect, it } from 'vitest';
import type { ClientStatus, PairedMachine } from '../api/client';
import {
  CLIENT_STATUS_STALE_MS,
  clientStateSummary,
  clientTooltipLines,
  formatLastReport,
  formatUptime,
  liveClientMachines,
  resolveClientMachine,
} from './clientStatus';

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

function withStatus(status: Partial<ClientStatus>, receivedOffsetMs = -10_000): PairedMachine {
  return machine({
    clientStatus: { ...GOOD_STATUS, ...status },
    clientStatusReceivedAt: at(receivedOffsetMs),
  });
}

describe('clientStateSummary', () => {
  it('shows grey not seen when there is no status at all', () => {
    const summary = clientStateSummary(machine(), BASE);

    expect(summary.text).toBe('laptop · not seen');
    expect(summary.color).toBe('var(--text-muted)');
    expect(summary.tone).toBe('muted');
    expect(summary.stale).toBe(true);
  });

  it('shows grey not seen when the status is stale', () => {
    const summary = clientStateSummary(withStatus({}, -130_000), BASE);

    expect(summary.text).toBe('laptop · not seen');
    expect(summary.color).toBe('var(--text-muted)');
    expect(summary.tone).toBe('muted');
    expect(summary.stale).toBe(true);
  });

  it('shows grey not seen when the received timestamp is missing or invalid', () => {
    const missing = machine({ clientStatus: GOOD_STATUS });
    expect(clientStateSummary(missing, BASE).text).toBe('laptop · not seen');

    const invalid = machine({
      clientStatus: GOOD_STATUS,
      clientStatusReceivedAt: 'not-a-time',
    });
    expect(clientStateSummary(invalid, BASE).text).toBe('laptop · not seen');
  });

  it('shows red relay failing when the relay is down, before the other checks', () => {
    const summary = clientStateSummary(
      withStatus({ relayOk: false, routeMode: 'off', hubReachable: false }),
      BASE,
    );

    expect(summary.text).toBe('laptop · relay failing');
    expect(summary.color).toBe('var(--danger)');
    expect(summary.tone).toBe('danger');
  });

  it('shows blue not routed when route_mode is off, before hub reachability', () => {
    const summary = clientStateSummary(withStatus({ routeMode: 'off', hubReachable: false }), BASE);

    expect(summary.text).toBe('laptop · not routed');
    expect(summary.color).toBe('var(--link)');
    expect(summary.tone).toBe('link');
  });

  it('shows amber direct, hub down when the hub is unreachable', () => {
    const summary = clientStateSummary(
      withStatus({ routeMode: 'proxy', hubReachable: false }),
      BASE,
    );

    expect(summary.text).toBe('laptop · direct, hub down');
    expect(summary.color).toBe('var(--warn)');
    expect(summary.tone).toBe('warn');
  });

  it('shows green via hub (old route) for base-url mode', () => {
    const summary = clientStateSummary(
      withStatus({ routeMode: 'base-url', hubReachable: true }),
      BASE,
    );

    expect(summary.text).toBe('laptop · via hub (old route)');
    expect(summary.color).toBe('var(--ok)');
    expect(summary.tone).toBe('ok');
  });

  it('shows green via hub for proxy mode', () => {
    const summary = clientStateSummary(withStatus({ routeMode: 'proxy' }), BASE);

    expect(summary.text).toBe('laptop · via hub');
    expect(summary.color).toBe('var(--ok)');
    expect(summary.tone).toBe('ok');
  });

  it('keeps green at exactly 120 s and turns grey after 120 s', () => {
    const fresh = withStatus({}, -CLIENT_STATUS_STALE_MS);
    expect(clientStateSummary(fresh, BASE).text).toBe('laptop · via hub');
    expect(clientStateSummary(fresh, BASE).tone).toBe('ok');

    const stale = withStatus({}, -(CLIENT_STATUS_STALE_MS + 1));
    expect(clientStateSummary(stale, BASE).text).toBe('laptop · not seen');
    expect(clientStateSummary(stale, BASE).tone).toBe('muted');
  });

  it('treats a report timestamp in the future as fresh', () => {
    const future = withStatus({}, 5_000);
    expect(clientStateSummary(future, BASE).text).toBe('laptop · via hub');
  });
});

describe('liveClientMachines and resolveClientMachine', () => {
  const laptop = machine({ id: 1, name: 'laptop' });
  const spark = machine({ id: 2, name: 'spark-01' });
  const internal = machine({ id: 3, name: 'hub', internal: true });
  const revoked = machine({ id: 4, name: 'old-desktop', revoked: true });

  it('filters out internal and revoked machines', () => {
    expect(liveClientMachines([laptop, spark, internal, revoked]).map((m) => m.name)).toEqual([
      'laptop',
      'spark-01',
    ]);
  });

  it('uses the only live work machine automatically', () => {
    expect(resolveClientMachine([laptop, internal, revoked], null)?.name).toBe('laptop');
    expect(resolveClientMachine([laptop, internal, revoked], 'spark-01')?.name).toBe('laptop');
  });

  it('uses the remembered machine when several are live', () => {
    expect(resolveClientMachine([laptop, spark, internal], 'spark-01')?.name).toBe('spark-01');
  });

  it('returns null when several are live and nothing is remembered', () => {
    expect(resolveClientMachine([laptop, spark, internal], null)).toBeNull();
  });

  it('falls back when the remembered machine is gone', () => {
    expect(resolveClientMachine([laptop], 'spark-01')?.name).toBe('laptop');
    expect(resolveClientMachine([laptop, spark], 'spark-01-missing')).toBeNull();
  });

  it('returns null when there are no live work machines', () => {
    expect(resolveClientMachine([internal, revoked], null)).toBeNull();
  });
});

describe('clientTooltipLines', () => {
  it('lists relay, recording, CA, Remote Control, version, uptime and last report', () => {
    const lines = clientTooltipLines(withStatus({}, -12_000), BASE);
    const text = lines.join('\n');

    expect(text).toContain('Relay mode: proxy');
    expect(text).toContain('Recording: model calls on, hook events on');
    expect(text).toContain('CA valid until 2027-01-15, for api.anthropic.com');
    expect(text).toContain('Remote Control available');
    expect(text).toContain('Version 0.4.2 · uptime 3 h 12 min');
    expect(text).toContain('Last report 12 s ago');
    expect(text).not.toContain("isn't reporting");
  });

  it('reports recording off, null CA, unavailable Remote Control and multiple hosts', () => {
    const lines = clientTooltipLines(
      withStatus({
        routeMode: 'base-url',
        recordingModelCalls: false,
        recordingHookEvents: true,
        caExpiresAt: null,
        caHosts: ['api.anthropic.com', 'gateway.example'],
        remoteControlPossible: false,
      }),
      BASE,
    ).join('\n');

    expect(lines).toContain('Relay mode: base-url');
    expect(lines).toContain('Recording: model calls off, hook events on');
    expect(lines).toContain('CA: not configured');
    expect(lines).toContain('Remote Control not available');
  });

  it('lists every CA host', () => {
    const text = clientTooltipLines(
      withStatus({ caHosts: ['api.anthropic.com', 'gateway.example'] }),
      BASE,
    ).join('\n');

    expect(text).toContain('CA valid until 2027-01-15, for api.anthropic.com, gateway.example');
  });

  it('adds the doctor hint for grey states', () => {
    const noStatus = clientTooltipLines(machine(), BASE).join('\n');
    expect(noStatus).toContain('No client status reported');
    expect(noStatus).toContain(
      "the crucible service on laptop isn't reporting; run `crucible doctor` there",
    );

    const stale = clientTooltipLines(withStatus({}, -200_000), BASE).join('\n');
    expect(stale).toContain('Relay mode: proxy');
    expect(stale).toContain('Last report 3 min ago');
    expect(stale).toContain(
      "the crucible service on laptop isn't reporting; run `crucible doctor` there",
    );
  });

  it('formats uptime and last report', () => {
    expect(formatUptime(0)).toBe('0 s');
    expect(formatUptime(42)).toBe('42 s');
    expect(formatUptime(5 * 60)).toBe('5 min 0 s');
    expect(formatUptime(3 * 3600 + 12 * 60)).toBe('3 h 12 min');
    expect(formatUptime(86_400 + 2 * 3600)).toBe('1 d 2 h');

    expect(formatLastReport(null, BASE)).toBe('never');
    expect(formatLastReport(at(-500), BASE)).toBe('just now');
    expect(formatLastReport(at(-120_000), BASE)).toBe('2 min ago');
    expect(formatLastReport(at(-2 * 86_400_000), BASE)).toBe('2 d ago');
  });
});
