import { toolEventData } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import { modelFields } from '../api/mock/provisional';
import { formatClock, formatTokens } from '../feed/format';
import { OFFLINE_AFTER_MS } from '../hardware/derive';
import { firstPrompt, lastAssistantMessage } from '../phone/derive';
import { selectSessionLabels, selectSessions, type SessionSummary } from '../state/selectors';
import {
  buildSessionIdentityResolver,
  type SessionIdentityResolver,
} from '../state/sessionIdentity';
import { harnessDisplayName, sessionLabel } from '../state/sessionLabel';
import { selectTurns } from '../state/turns';

export type SessionFilter = 'all' | 'claude' | 'hermes' | 'delegated';
export type SessionStateTone = 'ok' | 'warn' | 'muted';
export type SessionBadgeTone = 'claude' | 'hermes' | 'other';
export type SessionGroupKey = 'running' | 'today' | 'yesterday' | 'week' | 'older';

export interface SessionFilterOption {
  readonly id: SessionFilter;
  readonly label: string;
}

export const SESSION_FILTERS: readonly SessionFilterOption[] = [
  { id: 'all', label: 'All' },
  { id: 'claude', label: 'Claude Code' },
  { id: 'hermes', label: 'Hermes' },
  { id: 'delegated', label: 'Delegated' },
];

const GROUP_ORDER: readonly SessionGroupKey[] = ['running', 'today', 'yesterday', 'week', 'older'];

const GROUP_LABELS: Readonly<Record<SessionGroupKey, string>> = {
  running: 'Running now',
  today: 'Earlier today',
  yesterday: 'Yesterday',
  week: 'Last week',
  older: 'Older',
};

const DAY_MS = 86_400_000;

export interface SessionRow {
  readonly id: string;
  readonly label: string;
  readonly harness: string;
  readonly harnessName: string;
  readonly badge: string;
  readonly badgeTone: SessionBadgeTone;
  readonly title: string;
  readonly where: string;
  readonly machine: string;
  readonly cwd: string | null;
  readonly state: string;
  readonly stateTone: SessionStateTone;
  readonly stats: string;
  readonly active: boolean;
  readonly offline: boolean;
  readonly delegated: boolean;
  readonly startedAt: string | null;
  readonly endedAt: string | null;
  readonly lastEventAt: string;
  readonly startedText: string;
  readonly lastActiveText: string;
  readonly turnsText: string;
  readonly tokensText: string;
  readonly firstPromptText: string;
  readonly lastAnswer: string | null;
  readonly searchText: string;
  readonly canResume: boolean;
}

export interface SessionGroup {
  readonly key: SessionGroupKey;
  readonly label: string;
  readonly rows: readonly SessionRow[];
}

function parseTs(ts: string): number {
  const value = Date.parse(ts);
  return Number.isFinite(value) ? value : 0;
}

function startOfDay(ms: number): number {
  const date = new Date(ms);
  return new Date(date.getFullYear(), date.getMonth(), date.getDate()).getTime();
}

function dayDifference(from: number, to: number): number {
  return Math.max(0, Math.floor((startOfDay(to) - startOfDay(from)) / DAY_MS));
}

function clockMinutes(ts: string): string {
  return formatClock(ts).slice(0, 5);
}

/** "Today 13:20", "Yesterday 11:04", "Mon 09:15" or "19 Nov". */
export function formatSessionTime(ts: string, now: number): string {
  const value = Date.parse(ts);
  if (!Number.isFinite(value)) {
    return '—';
  }

  const days = dayDifference(value, now);
  if (days === 0) {
    return `Today ${clockMinutes(ts)}`;
  }
  if (days === 1) {
    return `Yesterday ${clockMinutes(ts)}`;
  }
  if (days < 7) {
    const weekday = new Intl.DateTimeFormat('en-GB', { weekday: 'short' }).format(new Date(value));
    return `${weekday} ${clockMinutes(ts)}`;
  }

  return new Intl.DateTimeFormat('en-GB', {
    day: '2-digit',
    month: 'short',
  }).format(new Date(value));
}

function badgeFor(harness: string): Pick<SessionRow, 'badge' | 'badgeTone'> {
  const badge = harnessDisplayName(harness);
  if (harness === 'claude-code') {
    return { badge, badgeTone: 'claude' };
  }
  if (harness === 'hermes') {
    return { badge, badgeTone: 'hermes' };
  }
  return { badge, badgeTone: 'other' };
}

function toolName(event: CrucibleEvent): string | null {
  const data = toolEventData(event);
  if (data.tool !== undefined && data.tool !== '') {
    return data.tool;
  }
  return event.target === '' ? null : event.target;
}

function toolNamesFor(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver,
): readonly string[] {
  const names = new Set<string>();
  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session) {
      continue;
    }
    if (event.kind !== 'tool.start' && event.kind !== 'tool.end') {
      continue;
    }
    const name = toolName(event);
    if (name !== null) {
      names.add(name);
    }
  }
  return [...names];
}

function toolCountFor(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver,
): number {
  let count = 0;
  for (const event of events) {
    if (resolver.resolveEventSession(event) === session && event.kind === 'tool.start') {
      count += 1;
    }
  }
  return count;
}

interface TokenTotals {
  readonly input: number;
  readonly output: number;
  readonly found: boolean;
}

function tokenTotalsFor(
  events: readonly CrucibleEvent[],
  session: string,
  resolver: SessionIdentityResolver,
): TokenTotals {
  let input = 0;
  let output = 0;
  let found = false;

  for (const event of events) {
    if (resolver.resolveEventSession(event) !== session || event.kind !== 'model.response') {
      continue;
    }
    const fields = modelFields(event);
    const tokensIn = fields.tokens_in ?? 0;
    const tokensOut = fields.tokens_out ?? 0;
    if (tokensIn === 0 && tokensOut === 0) {
      continue;
    }
    input += tokensIn;
    output += tokensOut;
    found = true;
  }

  return { input, output, found };
}

/** The last timestamp seen for each machine, from any event it sent. */
export function machineActivity(events: readonly CrucibleEvent[]): ReadonlyMap<string, number> {
  const activity = new Map<string, number>();
  for (const event of events) {
    const ts = parseTs(event.ts);
    const previous = activity.get(event.machine);
    if (previous === undefined || ts > previous) {
      activity.set(event.machine, ts);
    }
  }
  return activity;
}

/** A machine is offline when nothing has come from it for ten seconds. */
export function isMachineOffline(
  activity: ReadonlyMap<string, number>,
  machine: string,
  now: number,
): boolean {
  const last = activity.get(machine);
  return last === undefined || now - last >= OFFLINE_AFTER_MS;
}

function stateFor(
  session: SessionSummary,
  offline: boolean,
): Pick<SessionRow, 'state' | 'stateTone'> {
  if (offline) {
    return { state: 'machine offline', stateTone: 'warn' };
  }
  if (session.active) {
    return { state: 'running', stateTone: 'ok' };
  }
  const ended = session.endedAt ?? session.lastEventAt;
  return {
    state: `ended ${clockMinutes(ended)}`,
    stateTone: 'muted',
  };
}

function sessionRow(
  events: readonly CrucibleEvent[],
  session: SessionSummary,
  label: string,
  activity: ReadonlyMap<string, number>,
  turnCount: number,
  resolver: SessionIdentityResolver,
  now: number,
): SessionRow {
  const badge = badgeFor(session.harness);
  const harnessName = harnessDisplayName(session.harness);
  const delegated = session.parentSession !== null;
  const offline = isMachineOffline(activity, session.machine, now);
  const firstPromptText = firstPrompt(events, session.id, resolver) ?? label;
  const title = delegated ? `↳ ${firstPromptText}` : firstPromptText;
  const cwd = session.cwd ?? null;
  const where = cwd === null ? session.machine : `${session.machine} · ${cwd}`;
  const state = stateFor(session, offline);
  const tokens = tokenTotalsFor(events, session.id, resolver);
  const toolCount = toolCountFor(events, session.id, resolver);
  const totalTokens = tokens.input + tokens.output;
  const turnText = `${turnCount} turn${turnCount === 1 ? '' : 's'}`;
  const toolText = `${toolCount} tool call${toolCount === 1 ? '' : 's'}`;
  const startedAt = session.startedAt ?? null;
  const endedAt = session.endedAt ?? null;

  const searchText = [
    title,
    cwd ?? '',
    session.machine,
    ...toolNamesFor(events, session.id, resolver),
  ]
    .join('\n')
    .toLowerCase();

  return {
    id: session.id,
    label,
    harness: session.harness,
    harnessName,
    badge: badge.badge,
    badgeTone: badge.badgeTone,
    title,
    where,
    machine: session.machine,
    cwd,
    state: state.state,
    stateTone: state.stateTone,
    stats: `${turnText} · ${tokens.found ? formatTokens(totalTokens) : '—'} tok`,
    active: session.active,
    offline,
    delegated,
    startedAt,
    endedAt,
    lastEventAt: session.lastEventAt,
    startedText: formatSessionTime(startedAt ?? session.lastEventAt, now),
    lastActiveText: session.active ? 'now' : formatSessionTime(session.lastEventAt, now),
    turnsText: `${turnText} · ${toolText}`,
    tokensText: `${tokens.found ? formatTokens(tokens.input) : '—'} in / ${
      tokens.found ? formatTokens(tokens.output) : '—'
    } out`,
    firstPromptText,
    lastAnswer: lastAssistantMessage(events, session.id, resolver),
    searchText,
    canResume: !session.active && !offline,
  };
}

export function deriveSessionRows(
  events: readonly CrucibleEvent[],
  now: number,
): readonly SessionRow[] {
  const sessions = selectSessions(events).filter((session) => session.startedAt !== undefined);
  const labels = selectSessionLabels(events);
  const activity = machineActivity(events);
  const resolver = buildSessionIdentityResolver(events);
  const turnCounts = new Map<string, number>();
  for (const turn of selectTurns(events)) {
    turnCounts.set(turn.session, (turnCounts.get(turn.session) ?? 0) + 1);
  }

  return sessions.map((session) =>
    sessionRow(
      events,
      session,
      labels.get(session.id) ?? sessionLabel(session.id, session.cwd, session.harness),
      activity,
      turnCounts.get(session.id) ?? 0,
      resolver,
      now,
    ),
  );
}

export function matchesSessionFilter(row: SessionRow, filter: SessionFilter): boolean {
  switch (filter) {
    case 'all':
      return true;
    case 'claude':
      return row.harness === 'claude-code';
    case 'hermes':
      return row.harness === 'hermes';
    case 'delegated':
      return row.delegated;
  }
}

/** Filters by chip and by a case-insensitive substring of the search text. */
export function filterSessionRows(
  rows: readonly SessionRow[],
  filter: SessionFilter,
  query: string,
): readonly SessionRow[] {
  const needle = query.trim().toLowerCase();
  return rows.filter((row) => {
    if (!matchesSessionFilter(row, filter)) {
      return false;
    }
    return needle === '' || row.searchText.includes(needle);
  });
}

function groupFor(row: SessionRow, now: number): SessionGroupKey {
  if (row.active) {
    return 'running';
  }
  const ended = row.endedAt ?? row.lastEventAt;
  const days = dayDifference(parseTs(ended), now);
  if (days === 0) {
    return 'today';
  }
  if (days === 1) {
    return 'yesterday';
  }
  if (days < 7) {
    return 'week';
  }
  return 'older';
}

function rowOrder(left: SessionRow, right: SessionRow): number {
  if (left.active !== right.active) {
    return left.active ? -1 : 1;
  }
  return parseTs(right.lastEventAt) - parseTs(left.lastEventAt);
}

/** Groups filtered rows, newest first inside each group, omitting empty groups. */
export function groupSessionRows(
  rows: readonly SessionRow[],
  now: number,
): readonly SessionGroup[] {
  const buckets = new Map<SessionGroupKey, SessionRow[]>();
  for (const row of [...rows].sort(rowOrder)) {
    const key = groupFor(row, now);
    const bucket = buckets.get(key);
    if (bucket === undefined) {
      buckets.set(key, [row]);
    } else {
      bucket.push(row);
    }
  }

  const groups: SessionGroup[] = [];
  for (const key of GROUP_ORDER) {
    const bucket = buckets.get(key);
    if (bucket !== undefined && bucket.length > 0) {
      groups.push({ key, label: GROUP_LABELS[key], rows: bucket });
    }
  }
  return groups;
}
