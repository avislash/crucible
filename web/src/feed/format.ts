import type { GapEventData, UnrecordedCause } from '../api/data';

export function formatClock(ts: string, timeZone?: string): string {
  const date = new Date(ts);
  if (Number.isNaN(date.getTime())) {
    return '';
  }

  const options: Intl.DateTimeFormatOptions = {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
    ...(timeZone === undefined ? {} : { timeZone }),
  };

  return new Intl.DateTimeFormat('en-GB', options).format(date);
}

export function formatDuration(ms: number): string {
  if (ms < 60_000) {
    return `${(ms / 1000).toFixed(1)}s`;
  }

  const minutes = Math.floor(ms / 60_000);
  const seconds = Math.floor((ms % 60_000) / 1000);
  return `${minutes}m ${String(seconds).padStart(2, '0')}s`;
}

export function formatTokens(tokens: number): string {
  if (tokens >= 1_000_000_000) {
    return `${(tokens / 1_000_000_000).toFixed(1)}B`;
  }
  if (tokens >= 1_000_000) {
    return `${(tokens / 1_000_000).toFixed(1)}M`;
  }
  if (tokens >= 1000) {
    return `${(tokens / 1000).toFixed(1)}k`;
  }
  return String(Math.round(tokens));
}

/**
 * Compact token count for tight spaces: keeps one decimal only when it adds
 * precision, so 2_400_000 is "2.4M" but 731_000_000 is "731M".
 */
export function formatCompactTokens(tokens: number): string {
  return formatTokens(tokens).replace(/\.0([kMB])$/, '$1');
}

/**
 * The machine name from an event's `machine` field. Gateway events can carry
 * a pipe-separated suffix (for example `laptop|unknown`).
 */
export function gapMachineName(machine: string | undefined): string {
  if (machine === undefined || machine === '') {
    return 'unknown';
  }
  const separator = machine.indexOf('|');
  const name = separator === -1 ? machine : machine.slice(0, separator);
  return name === '' ? 'unknown' : name;
}

export function unrecordedCauseText(cause: UnrecordedCause, machine?: string): string {
  const name = gapMachineName(machine);
  switch (cause) {
    case 'missing_token':
      if (name === 'unknown') {
        return 'a client without a machine token called the gateway';
      }
      return `crucible service on ${name} needs a restart or update`;
    case 'invalid_token':
      return 'machine token not accepted';
    case 'revoked':
      return 'machine was revoked';
    case 'internal_token':
      return "sent with the hub's own token";
    case 'lookup_error':
      return 'hub could not check the token';
  }
}

export function unrecordedFixText(cause: UnrecordedCause, machine?: string): string {
  const name = gapMachineName(machine);
  if (cause === 'missing_token') {
    return `restart or update the crucible service on ${name}`;
  }
  return 'run crucible pair --force';
}

export function formatUnrecordedGap(data: GapEventData, machine?: string): string {
  const causeText =
    data.cause === undefined ? 'cause unknown' : unrecordedCauseText(data.cause, machine);
  const countText = data.count === undefined ? '' : ` · ×${data.count}`;
  return `model call not recorded · ${causeText}${countText}`;
}

export function formatGap(data: GapEventData, machine?: string): string {
  if (data.reason === 'unrecorded') {
    return formatUnrecordedGap(data, machine);
  }

  if (data.from !== undefined && data.to !== undefined) {
    const fromMs = Date.parse(data.from);
    const toMs = Date.parse(data.to);
    if (Number.isFinite(fromMs) && Number.isFinite(toMs)) {
      const seconds = (toMs - fromMs) / 1000;
      if (seconds < 60) {
        return `~${Math.round(seconds)} s of events lost`;
      }
      return `~${Math.round(seconds / 60)} min of events lost`;
    }
  }

  if (data.dropped !== undefined) {
    return `${data.dropped} events lost`;
  }

  return 'events lost';
}
