import { dataNumber, dataString } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import {
  provisionalMachine,
  type MachineRole,
  type ProvisionalMachine,
} from '../api/mock/provisional';
import type { NodeRef } from '../state/nodes';
import { selectSessions, type SessionSummary } from '../state/selectors';

/**
 * Derives the hardware panel from `metric` events. Everything here is pure:
 * the panel memoises it on `events` and `now`.
 */

export const OFFLINE_AFTER_MS = 10_000;

export type TemperatureTone = 'normal' | 'warm' | 'hot' | 'muted';
export type MachineBarKey = 'cpu' | 'ram' | 'gpu' | 'disk' | 'unified';

export interface MachineBar {
  readonly key: MachineBarKey;
  readonly label: string;
  readonly value: string;
  readonly percent: number | null;
  readonly color: string;
}

export interface MachineMetrics {
  readonly cpuPercent: number | null;
  readonly memoryGb: number | null;
  readonly gpuPercent: number | null;
  readonly temperatureC: number | null;
  readonly powerW: number | null;
  readonly diskGb: number | null;
  readonly lastMetricAt: number | null;
}

export interface HardwareMachine {
  readonly host: string;
  readonly role: MachineRole;
  readonly description: string;
  readonly online: boolean;
  readonly metrics: MachineMetrics;
  readonly bars: readonly MachineBar[];
  readonly node: NodeRef | null;
  readonly ariaLabel: string;
  readonly powerText: string;
  readonly temperatureText: string;
  readonly temperatureTone: TemperatureTone;
  /** A short "4 min ago" age for the last metric, or null if there was none. */
  readonly lastSeenText: string | null;
}

interface LatestMetric {
  readonly value: number;
  readonly ts: number;
}

interface MetricGroup {
  lastMetricAt: number | null;
  readonly latest: Map<string, LatestMetric>;
}

interface TemperatureDisplay {
  readonly text: string;
  readonly tone: TemperatureTone;
}

const ROLE_ORDER: Readonly<Record<MachineRole, number>> = {
  client: 0,
  hub: 1,
  spark: 2,
};

const FALLBACK_PROFILE: ProvisionalMachine = {
  role: 'client',
  description: 'client',
};

function formatNumber(value: number): string {
  const rounded = Math.round(value * 10) / 10;
  return Number.isInteger(rounded) ? String(rounded) : rounded.toFixed(1);
}

function formatPercent(value: number): string {
  return `${Math.round(value)}%`;
}

function groupFor(groups: Map<string, MetricGroup>, host: string): MetricGroup {
  let group = groups.get(host);
  if (group === undefined) {
    group = { lastMetricAt: null, latest: new Map<string, LatestMetric>() };
    groups.set(host, group);
  }
  return group;
}

function collectGroups(events: readonly CrucibleEvent[]): Map<string, MetricGroup> {
  const groups = new Map<string, MetricGroup>();

  for (const event of events) {
    if (event.kind !== 'metric') {
      continue;
    }

    const host = dataString(event, 'host');
    if (host === undefined || host === '') {
      continue;
    }

    const ts = Date.parse(event.ts);
    if (!Number.isFinite(ts)) {
      continue;
    }

    const group = groupFor(groups, host);
    group.lastMetricAt = group.lastMetricAt === null ? ts : Math.max(group.lastMetricAt, ts);

    const name = dataString(event, 'name');
    const value = dataNumber(event, 'value');
    if (name === undefined || name === '' || value === undefined) {
      continue;
    }

    const previous = group.latest.get(name);
    if (previous === undefined || ts >= previous.ts) {
      group.latest.set(name, { value, ts });
    }
  }

  return groups;
}

function metricValue(group: MetricGroup, name: string): number | null {
  return group.latest.get(name)?.value ?? null;
}

function metricsFrom(group: MetricGroup): MachineMetrics {
  return {
    cpuPercent: metricValue(group, 'cpu_percent'),
    memoryGb: metricValue(group, 'memory_gb'),
    gpuPercent: metricValue(group, 'gpu_percent'),
    temperatureC: metricValue(group, 'temperature_c'),
    powerW: metricValue(group, 'power_w'),
    diskGb: metricValue(group, 'disk_gb'),
    lastMetricAt: group.lastMetricAt,
  };
}

function roleColor(role: MachineRole): string {
  switch (role) {
    case 'client':
      return 'var(--text-secondary)';
    case 'hub':
      return 'var(--kind-mcp)';
    case 'spark':
      return 'var(--kind-spark)';
  }
}

function percentBar(
  key: MachineBarKey,
  label: string,
  value: number | null,
  color: string,
): MachineBar {
  return {
    key,
    label,
    value: value === null ? '—' : formatPercent(value),
    percent: value,
    color,
  };
}

function ratioBar(
  key: MachineBarKey,
  label: string,
  used: number | null,
  total: number | undefined,
  color: string,
): MachineBar {
  if (used === null || total === undefined || total <= 0) {
    return { key, label, value: '—', percent: null, color };
  }

  return {
    key,
    label,
    value: `${formatNumber(used)} / ${formatNumber(total)} GB`,
    percent: (used / total) * 100,
    color,
  };
}

function barsFor(
  role: MachineRole,
  metrics: MachineMetrics,
  profile: ProvisionalMachine,
): readonly MachineBar[] {
  const color = roleColor(role);

  switch (role) {
    case 'client':
      return [
        percentBar('cpu', 'CPU', metrics.cpuPercent, color),
        ratioBar('ram', 'RAM', metrics.memoryGb, profile.ramTotalGb, color),
        percentBar('gpu', 'GPU', metrics.gpuPercent, color),
      ];
    case 'hub':
      return [
        percentBar('cpu', 'CPU', metrics.cpuPercent, color),
        ratioBar('ram', 'RAM', metrics.memoryGb, profile.ramTotalGb, color),
        ratioBar('disk', 'Disk', metrics.diskGb, profile.diskTotalGb, color),
      ];
    case 'spark':
      return [
        percentBar('gpu', 'GPU', metrics.gpuPercent, color),
        ratioBar('unified', 'Unified mem', metrics.memoryGb, profile.unifiedMemoryTotalGb, color),
        percentBar('cpu', 'CPU', metrics.cpuPercent, color),
      ];
  }
}

function descriptionFor(profile: ProvisionalMachine, harnessCount: number): string {
  switch (profile.role) {
    case 'client':
      return `${profile.description} · ${harnessCount} ${
        harnessCount === 1 ? 'harness' : 'harnesses'
      }`;
    case 'hub':
      return `${profile.description} · ${profile.location ?? '—'}`;
    case 'spark':
      return `${profile.description} · ${profile.roleDetail ?? '—'}`;
  }
}

function temperatureDisplay(value: number | null): TemperatureDisplay {
  if (value === null) {
    return { text: '—', tone: 'muted' };
  }

  const rounded = Math.round(value);
  const text = `${rounded}°C`;
  if (rounded >= 80) {
    return { text, tone: 'hot' };
  }
  if (rounded >= 70) {
    return { text, tone: 'warm' };
  }
  return { text, tone: 'normal' };
}

function powerDisplay(metrics: MachineMetrics, profile: ProvisionalMachine): string {
  if (metrics.powerW !== null) {
    return `${formatNumber(metrics.powerW)} W`;
  }
  return profile.powerFallback ?? '—';
}

function lastSeenText(lastMetricAt: number | null, now: number): string | null {
  if (lastMetricAt === null) {
    return null;
  }

  const seconds = Math.max(0, Math.floor((now - lastMetricAt) / 1000));
  if (seconds < 60) {
    return `${seconds} s ago`;
  }
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) {
    return `${minutes} min ago`;
  }
  const hours = Math.floor(minutes / 60);
  if (hours < 24) {
    return `${hours} h ago`;
  }
  return `${Math.floor(hours / 24)} d ago`;
}

function ariaLabelFor(host: string, description: string, metrics: MachineMetrics): string {
  const parts = [host, description];
  if (metrics.temperatureC !== null) {
    parts.push(`${Math.round(metrics.temperatureC)}°C`);
  }
  if (metrics.cpuPercent !== null) {
    parts.push(`CPU ${Math.round(metrics.cpuPercent)}%`);
  }
  return parts.join(', ');
}

function compareSessions(left: SessionSummary, right: SessionSummary): number {
  const byTime = Date.parse(right.lastEventAt) - Date.parse(left.lastEventAt);
  return byTime !== 0 ? byTime : left.id.localeCompare(right.id);
}

function selectionNodeFor(
  host: string,
  role: MachineRole,
  sessions: readonly SessionSummary[],
): NodeRef | null {
  switch (role) {
    case 'hub':
      return { kind: 'hub' };
    case 'spark':
      return { kind: 'model', provider: 'deepseek' };
    case 'client': {
      const active = sessions.filter(
        (session) => session.active && session.startedAt !== undefined && session.machine === host,
      );
      active.sort(compareSessions);
      const latest = active[0];
      return latest === undefined ? null : { kind: 'agent', session: latest.id };
    }
  }
}

export function deriveMachines(
  events: readonly CrucibleEvent[],
  now: number,
): readonly HardwareMachine[] {
  const sessions = selectSessions(events);
  const groups = collectGroups(events);
  const machines: HardwareMachine[] = [];

  for (const [host, group] of groups) {
    const profile = provisionalMachine(host) ?? FALLBACK_PROFILE;
    const metrics = metricsFrom(group);
    const harnessCount = sessions.filter(
      (session) => session.active && session.startedAt !== undefined && session.machine === host,
    ).length;
    const description = descriptionFor(profile, harnessCount);
    const temperature = temperatureDisplay(metrics.temperatureC);
    const online = metrics.lastMetricAt !== null && now - metrics.lastMetricAt < OFFLINE_AFTER_MS;

    machines.push({
      host,
      role: profile.role,
      description,
      online,
      metrics,
      bars: barsFor(profile.role, metrics, profile),
      node: selectionNodeFor(host, profile.role, sessions),
      ariaLabel: ariaLabelFor(host, description, metrics),
      powerText: powerDisplay(metrics, profile),
      temperatureText: temperature.text,
      temperatureTone: temperature.tone,
      lastSeenText: lastSeenText(metrics.lastMetricAt, now),
    });
  }

  machines.sort((left, right) => {
    const byRole = ROLE_ORDER[left.role] - ROLE_ORDER[right.role];
    return byRole !== 0 ? byRole : left.host.localeCompare(right.host);
  });

  return machines;
}

function addHostsByRole(
  machines: readonly HardwareMachine[],
  role: MachineRole,
  hosts: Set<string>,
): void {
  for (const machine of machines) {
    if (machine.role === role) {
      hosts.add(machine.host);
    }
  }
}

/**
 * The hosts a selected node runs on. Agent and local-station nodes map to the
 * session's machine; hub, MCP and cloud-model nodes map to the hub; the
 * DeepSeek model maps to every spark.
 */
export function linkedMachineHosts(
  events: readonly CrucibleEvent[],
  selected: NodeRef | null,
  machines: readonly HardwareMachine[],
): ReadonlySet<string> {
  if (selected === null) {
    return new Set<string>();
  }

  const hosts = new Set<string>();

  switch (selected.kind) {
    case 'agent':
    case 'station': {
      const sessions = selectSessions(events);
      const session = sessions.find((entry) => entry.id === selected.session);
      if (session !== undefined) {
        hosts.add(session.machine);
      }
      break;
    }
    case 'hub':
    case 'mcp':
      addHostsByRole(machines, 'hub', hosts);
      break;
    case 'model':
      addHostsByRole(machines, selected.provider === 'deepseek' ? 'spark' : 'hub', hosts);
      break;
  }

  return hosts;
}
