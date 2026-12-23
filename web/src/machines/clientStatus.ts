import type { ClientRouteMode, ClientStatus, PairedMachine } from '../api/client';
import { gapEventData, type UnrecordedCause } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import { gapMachineName, unrecordedCauseText, unrecordedFixText } from '../feed/format';

export const CLIENT_STATUS_STALE_MS = 120_000;
export const CLIENT_MACHINE_STORAGE_KEY = 'crucible.clientMachine.v1';
export const UNRECORDED_GAP_WINDOW_MS = 10 * 60_000;

export interface UnrecordedGapInfo {
  readonly at: number;
  readonly cause?: UnrecordedCause;
  readonly count?: number;
}

export type ClientTone = 'muted' | 'danger' | 'link' | 'warn' | 'ok';

export interface ClientStateSummary {
  readonly tone: ClientTone;
  readonly color: string;
  readonly text: string;
  readonly stale: boolean;
  readonly status: ClientStatus | null;
}

const TONE_COLORS: Readonly<Record<ClientTone, string>> = {
  muted: 'var(--text-muted)',
  danger: 'var(--danger)',
  link: 'var(--link)',
  warn: 'var(--warn)',
  ok: 'var(--ok)',
};

export function clientToneColor(tone: ClientTone): string {
  return TONE_COLORS[tone];
}

/** Machines the user can pick for the Client chip: live and not internal. */
export function liveClientMachines(machines: readonly PairedMachine[]): readonly PairedMachine[] {
  return machines.filter((machine) => !machine.revoked && !machine.internal);
}

/**
 * The machine the Client chip is for. A single live work machine is used
 * automatically; with several, the remembered choice is used, and a choice
 * that no longer exists falls back to the same rule.
 */
export function resolveClientMachine(
  machines: readonly PairedMachine[],
  remembered: string | null,
): PairedMachine | null {
  const candidates = liveClientMachines(machines);
  if (candidates.length === 1) {
    return candidates[0] ?? null;
  }
  if (remembered === null || remembered === '') {
    return null;
  }
  return candidates.find((machine) => machine.name === remembered) ?? null;
}

function parseTime(value: string | null | undefined): number {
  if (value === null || value === undefined) {
    return Number.NaN;
  }
  return Date.parse(value);
}

export function latestUnrecordedGap(
  events: readonly CrucibleEvent[],
  machineName: string,
  now: number,
): UnrecordedGapInfo | null {
  const target = gapMachineName(machineName);
  let latest: UnrecordedGapInfo | null = null;
  for (const event of events) {
    if (event.kind !== 'gap') {
      continue;
    }
    const data = gapEventData(event);
    if (data.reason !== 'unrecorded') {
      continue;
    }
    if (gapMachineName(event.machine) !== target) {
      continue;
    }
    const ts = Date.parse(event.ts);
    if (!Number.isFinite(ts) || now - ts > UNRECORDED_GAP_WINDOW_MS) {
      continue;
    }
    if (latest !== null && ts < latest.at) {
      continue;
    }
    latest = {
      at: ts,
      ...(data.cause === undefined ? {} : { cause: data.cause }),
      ...(data.count === undefined ? {} : { count: data.count }),
    };
  }
  return latest;
}

function unrecordedSummary(
  machine: PairedMachine,
  unrecorded: UnrecordedGapInfo | null | undefined,
  status: ClientStatus,
): ClientStateSummary | null {
  if (unrecorded === undefined || unrecorded === null) {
    return null;
  }
  return {
    tone: 'warn',
    color: TONE_COLORS.warn,
    text: `${machine.name} · calls not recorded`,
    stale: false,
    status,
  };
}

/** The chip state for a machine: colour by health, text by mode. */
export function clientStateSummary(
  machine: PairedMachine,
  now: number,
  unrecorded?: UnrecordedGapInfo | null,
): ClientStateSummary {
  const status = machine.clientStatus ?? null;
  const receivedAt = parseTime(machine.clientStatusReceivedAt);

  if (
    status === null ||
    !Number.isFinite(receivedAt) ||
    now - receivedAt > CLIENT_STATUS_STALE_MS
  ) {
    return {
      tone: 'muted',
      color: TONE_COLORS.muted,
      text: `${machine.name} · not seen`,
      stale: true,
      status,
    };
  }

  const current: ClientStatus = status;
  if (!current.relayOk) {
    return {
      tone: 'danger',
      color: TONE_COLORS.danger,
      text: `${machine.name} · relay failing`,
      stale: false,
      status: current,
    };
  }
  if (current.routeMode === 'off') {
    return {
      tone: 'link',
      color: TONE_COLORS.link,
      text: `${machine.name} · not routed`,
      stale: false,
      status: current,
    };
  }
  if (!current.hubReachable) {
    return {
      tone: 'warn',
      color: TONE_COLORS.warn,
      text: `${machine.name} · direct, hub down`,
      stale: false,
      status: current,
    };
  }
  if (current.routeMode === 'base-url') {
    const warn = unrecordedSummary(machine, unrecorded, current);
    if (warn !== null) {
      return warn;
    }
    return {
      tone: 'ok',
      color: TONE_COLORS.ok,
      text: `${machine.name} · via hub (old route)`,
      stale: false,
      status: current,
    };
  }
  const warn = unrecordedSummary(machine, unrecorded, current);
  if (warn !== null) {
    return warn;
  }
  return {
    tone: 'ok',
    color: TONE_COLORS.ok,
    text: `${machine.name} · via hub`,
    stale: false,
    status: current,
  };
}

function routeModeLabel(mode: ClientRouteMode): string {
  return mode;
}

function formatCaDate(value: string): string {
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) {
    return value;
  }
  return new Date(parsed).toISOString().slice(0, 10);
}

export function formatUptime(seconds: number): string {
  const total = Math.max(0, Math.floor(seconds));
  const days = Math.floor(total / 86_400);
  const hours = Math.floor((total % 86_400) / 3_600);
  const minutes = Math.floor((total % 3_600) / 60);
  const secs = total % 60;
  if (days > 0) {
    return `${days} d ${hours} h`;
  }
  if (hours > 0) {
    return `${hours} h ${minutes} min`;
  }
  if (minutes > 0) {
    return `${minutes} min ${secs} s`;
  }
  return `${secs} s`;
}

/** A relative time for the last client report, e.g. "12 s ago". */
export function formatLastReport(receivedAt: string | null | undefined, now: number): string {
  const received = parseTime(receivedAt);
  if (!Number.isFinite(received)) {
    return 'never';
  }
  const elapsed = Math.max(0, now - received);
  if (elapsed < 1_000) {
    return 'just now';
  }
  if (elapsed < 60_000) {
    return `${Math.floor(elapsed / 1_000)} s ago`;
  }
  if (elapsed < 3_600_000) {
    return `${Math.max(1, Math.floor(elapsed / 60_000))} min ago`;
  }
  if (elapsed < 86_400_000) {
    return `${Math.max(1, Math.floor(elapsed / 3_600_000))} h ago`;
  }
  return `${Math.max(1, Math.floor(elapsed / 86_400_000))} d ago`;
}

function onOff(value: boolean): string {
  return value ? 'on' : 'off';
}

/** The lines shown in the Client chip tooltip and popover. */
export function clientTooltipLines(
  machine: PairedMachine,
  now: number,
  unrecorded?: UnrecordedGapInfo | null,
): readonly string[] {
  const summary = clientStateSummary(machine, now, unrecorded);
  const status = summary.status;
  const lines: string[] = [];
  if (status === null) {
    lines.push('No client status reported');
  } else {
    lines.push(`Relay mode: ${routeModeLabel(status.routeMode)}`);
    lines.push(
      `Recording: model calls ${onOff(status.recordingModelCalls)}, hook events ${onOff(status.recordingHookEvents)}`,
    );
    if (status.caExpiresAt === null) {
      lines.push('CA: not configured');
    } else {
      const hosts = status.caHosts.length > 0 ? status.caHosts.join(', ') : 'no hosts';
      lines.push(`CA valid until ${formatCaDate(status.caExpiresAt)}, for ${hosts}`);
    }
    lines.push(
      status.remoteControlPossible ? 'Remote Control available' : 'Remote Control not available',
    );
    lines.push(`Version ${status.version} · uptime ${formatUptime(status.uptimeS)}`);
  }
  lines.push(`Last report ${formatLastReport(machine.clientStatusReceivedAt, now)}`);
  if (summary.tone === 'muted') {
    lines.push(
      `the crucible service on ${machine.name} isn't reporting; run \`crucible doctor\` there`,
    );
  }
  if (
    unrecorded !== undefined &&
    unrecorded !== null &&
    summary.text === `${machine.name} · calls not recorded`
  ) {
    const name = gapMachineName(machine.name);
    if (unrecorded.cause === undefined) {
      lines.push('Model calls not recorded: cause unknown');
    } else {
      lines.push(`Model calls not recorded: ${unrecordedCauseText(unrecorded.cause, name)}`);
      lines.push(`Fix: ${unrecordedFixText(unrecorded.cause, name)}`);
    }
  }
  return lines;
}

export function clientTooltipText(
  machine: PairedMachine,
  now: number,
  unrecorded?: UnrecordedGapInfo | null,
): string {
  return clientTooltipLines(machine, now, unrecorded).join('\n');
}
