import { describe, expect, it } from 'vitest';
import type { CrucibleEvent } from '../api/event';
import { parseEvent } from '../api/validate';
import { OFFLINE_AFTER_MS } from '../hardware/derive';
import {
  deriveSessionRows,
  filterSessionRows,
  formatSessionTime,
  groupSessionRows,
  isMachineOffline,
  machineActivity,
  type SessionRow,
} from './derive';

const BASE = Date.parse('2026-11-24T14:00:00.000Z');
const DAY_MS = 86_400_000;
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const ROOT = 'cs_aaaaaaaaaaaaaaaa';
const TODAY = 'cs_bbbbbbbbbbbbbbbb';
const HERMES = 'cs_cccccccccccccccc';
const CHILD = 'cc_00000000-0000-4000-8000-000000000001';
const CHILD_PARENT = 'cc_00000000-0000-4000-8000-000000000099';
const WEEK = 'cs_dddddddddddddddd';
const OLD = 'cs_eeeeeeeeeeeeeeee';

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

function ts(offsetMs: number): string {
  return new Date(BASE + offsetMs).toISOString();
}

function makeEvent(overrides: Readonly<Record<string, unknown>>): CrucibleEvent {
  const index = nextIndex;
  nextIndex += 1;
  const result = parseEvent({
    v: 1,
    id: `evt_0${encodeBase32(index, 25)}`,
    ts: ts(0),
    machine: 'laptop',
    session: ROOT,
    parent_session: null,
    harness: 'claude-code',
    kind: 'prompt',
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

function sessionStart(
  session: string,
  options: {
    readonly machine?: string;
    readonly harness?: string;
    readonly parent?: string | null;
    readonly cwd?: string;
    readonly model?: string;
    readonly offsetMs?: number;
  } = {},
): CrucibleEvent {
  return makeEvent({
    kind: 'session.start',
    session,
    parent_session: options.parent ?? null,
    machine: options.machine ?? 'laptop',
    harness: options.harness ?? 'claude-code',
    ts: ts(options.offsetMs ?? 0),
    data: {
      claude_session_id: session,
      cwd: options.cwd ?? '/work/example-project',
      model: options.model ?? 'claude-opus-5-5',
    },
  });
}

function sessionEnd(session: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'session.end',
    session,
    ts: ts(offsetMs),
    data: { claude_session_id: session },
  });
}

function prompt(session: string, text: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'prompt',
    session,
    ts: ts(offsetMs),
    data: { prompt: text, origin: 'user', prompt_id: `p-${session}` },
  });
}

function turnEnd(session: string, message: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'turn.end',
    session,
    ts: ts(offsetMs),
    data: { last_assistant_message: message, prompt_id: `p-${session}` },
  });
}

function toolStart(session: string, tool: string, input: unknown, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'tool.start',
    session,
    target: tool,
    ts: ts(offsetMs),
    data: {
      tool,
      input,
      tool_use_id: `tool-${session}`,
      prompt_id: `p-${session}`,
    },
  });
}

function toolEnd(session: string, tool: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'tool.end',
    session,
    target: tool,
    ts: ts(offsetMs),
    data: { tool, output: 'ok', tool_use_id: `tool-${session}`, prompt_id: `p-${session}` },
  });
}

function modelResponse(
  session: string,
  tokensIn: number,
  tokensOut: number,
  offsetMs: number,
): CrucibleEvent {
  return makeEvent({
    kind: 'model.response',
    session,
    ts: ts(offsetMs),
    data: {
      model: 'claude-opus-5-5',
      provider: 'anthropic',
      class: 'turn',
      tokens_in: tokensIn,
      tokens_out: tokensOut,
      context_tokens: 0,
      context_window: 0,
      tokens_per_s: 42,
    },
  });
}

function metric(host: string, offsetMs: number): CrucibleEvent {
  return makeEvent({
    kind: 'metric',
    machine: host,
    ts: ts(offsetMs),
    data: { host, name: 'cpu_percent', value: 10, unit: '%' },
  });
}

function sampleEvents(): readonly CrucibleEvent[] {
  nextIndex = 0;
  return [
    // Running now, on the laptop.
    sessionStart(ROOT, { offsetMs: -5000 }),
    prompt(ROOT, 'Fix the build', -4000),
    toolStart(ROOT, 'Bash', { command: 'pytest tests' }, -3000),
    toolEnd(ROOT, 'Bash', -2500),
    modelResponse(ROOT, 100, 50, -2000),
    turnEnd(ROOT, 'The build is clean.', -1000),

    // Earlier today, ended on the laptop.
    sessionStart(TODAY, { offsetMs: -3500 }),
    prompt(TODAY, 'Summarize open PRs', -3200),
    turnEnd(TODAY, '3 stale PRs.', -600),
    sessionEnd(TODAY, -500),

    // Yesterday, Hermes.
    sessionStart(HERMES, {
      harness: 'hermes',
      model: 'deepseek-v3',
      offsetMs: -DAY_MS - 3000,
    }),
    prompt(HERMES, 'Bump vLLM', -DAY_MS - 2000),
    turnEnd(HERMES, 'Bumped.', -DAY_MS - 1000),
    sessionEnd(HERMES, -DAY_MS),

    // Delegated child of the running session.
    sessionStart(CHILD, { parent: CHILD_PARENT, offsetMs: -4500 }),
    prompt(CHILD, 'Write docs for /v1/traces', -4400),
    turnEnd(CHILD, 'Wrote docs.', -700),
    sessionEnd(CHILD, -650),

    // Last week, on a spark that is still reporting metrics.
    sessionStart(WEEK, { machine: 'spark-01', offsetMs: -3 * DAY_MS - 2000 }),
    prompt(WEEK, 'Nightly build failure', -3 * DAY_MS - 1000),
    turnEnd(WEEK, 'Cache key fixed.', -3 * DAY_MS),
    sessionEnd(WEEK, -3 * DAY_MS + 500),
    metric('spark-01', -1000),

    // Older, on a machine that has gone quiet.
    sessionStart(OLD, { machine: 'old-desktop', offsetMs: -30 * DAY_MS }),
    prompt(OLD, 'Why does the nightly build fail?', -30 * DAY_MS + 500),
    turnEnd(OLD, 'Fixed and re-ran.', -30 * DAY_MS + 1000),
    sessionEnd(OLD, -30 * DAY_MS + 1200),
  ];
}

function rowById(rows: readonly SessionRow[], id: string): SessionRow {
  const row = rows.find((candidate) => candidate.id === id);
  if (row === undefined) {
    throw new Error(`no row ${id}`);
  }
  return row;
}

describe('deriveSessionRows', () => {
  it('derives title, location, state, stats, tokens and turn/tool counts', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);
    const root = rowById(rows, ROOT);

    expect(root.title).toBe('Fix the build');
    expect(root.where).toBe('laptop · /work/example-project');
    expect(root.state).toBe('running');
    expect(root.stateTone).toBe('ok');
    expect(root.stats).toBe('1 turn · 150 tok');
    expect(root.turnsText).toBe('1 turn · 1 tool call');
    expect(root.tokensText).toBe('100 in / 50 out');
    expect(root.firstPromptText).toBe('Fix the build');
    expect(root.lastAnswer).toBe('The build is clean.');
    expect(root.startedText).toBe('Today 13:59');
    expect(root.lastActiveText).toBe('now');
    expect(root.active).toBe(true);
    expect(root.offline).toBe(false);
    expect(root.canResume).toBe(false);
  });

  it('merges gateway model events into the hosted hook session row', () => {
    const hook = 'cs_0579c7c71a0beef0';
    const gateway = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
    const claudeId = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
    const events = [
      makeEvent({
        kind: 'session.start',
        session: hook,
        ts: ts(0),
        data: {
          claude_session_id: claudeId,
          cwd: '/work/crucible',
          model: 'claude-opus-5-5',
        },
      }),
      prompt(hook, 'Fix the build', 1000),
      makeEvent({
        kind: 'model.response',
        session: gateway,
        source: 'gateway',
        ts: ts(2000),
        data: {
          claude_session_id: claudeId,
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 50,
          context_tokens: 780076,
          context_window: 1000000,
        },
      }),
    ];

    const rows = deriveSessionRows(events, BASE + 3000);
    expect(rows).toHaveLength(1);
    const row = rows[0];
    expect(row?.id).toBe(hook);
    expect(row?.label).toBe('crucible · 0579');
    expect(row?.tokensText).toBe('100 in / 50 out');
  });

  it('marks ended sessions and shows the ended time and resume eligibility', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);
    const today = rowById(rows, TODAY);
    const week = rowById(rows, WEEK);

    expect(today.state).toBe('ended 13:59');
    expect(today.canResume).toBe(true);
    expect(today.lastActiveText).toBe('Today 13:59');

    expect(week.state).toBe('ended 14:00');
    expect(week.canResume).toBe(true);
  });

  it('marks a machine offline when nothing has come from it for ten seconds', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);
    const old = rowById(rows, OLD);

    expect(old.offline).toBe(true);
    expect(old.state).toBe('machine offline');
    expect(old.stateTone).toBe('warn');
    expect(old.canResume).toBe(false);
    expect(old.startedText).toBe('25 Oct');

    const activity = machineActivity(sampleEvents());
    expect(activity.get('old-desktop')).toBe(BASE - 30 * DAY_MS);
  });

  it('stays online until exactly ten seconds have passed', () => {
    const activity = machineActivity([metric('laptop', 0)]);

    expect(isMachineOffline(activity, 'laptop', BASE + OFFLINE_AFTER_MS - 1)).toBe(false);
    expect(isMachineOffline(activity, 'laptop', BASE + OFFLINE_AFTER_MS)).toBe(true);
    // A machine with no events at all is offline.
    expect(isMachineOffline(machineActivity([]), 'laptop', BASE)).toBe(true);
  });

  it('labels a session without a cwd by harness name and short id', () => {
    nextIndex = 0;
    const rows = deriveSessionRows(
      [
        makeEvent({
          kind: 'session.start',
          session: HERMES,
          harness: 'hermes',
          data: { model: 'deepseek-v3' },
        }),
      ],
      BASE,
    );
    const row = rowById(rows, HERMES);
    expect(row.label).toBe('Hermes · cccc');
    expect(row.harnessName).toBe('Hermes');
    expect(row.badge).toBe('Hermes');
  });

  it('prefixes delegated session titles with an arrow', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);
    const child = rowById(rows, CHILD);

    expect(child.delegated).toBe(true);
    expect(child.title).toBe('↳ Write docs for /v1/traces');
    expect(child.canResume).toBe(true);
  });
});

describe('filterSessionRows', () => {
  it('filters by harness and delegated child sessions', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);

    expect(filterSessionRows(rows, 'all', '').length).toBe(rows.length);
    expect(filterSessionRows(rows, 'hermes', '').map((row) => row.id)).toEqual([HERMES]);
    expect(filterSessionRows(rows, 'delegated', '').map((row) => row.id)).toEqual([CHILD]);

    const claudeIds = filterSessionRows(rows, 'claude', '').map((row) => row.id);
    expect(claudeIds).toContain(ROOT);
    expect(claudeIds).not.toContain(HERMES);
  });

  it('searches prompts, cwd, machine and tool names case-insensitively', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);

    expect(filterSessionRows(rows, 'all', 'FIX THE BUILD').map((row) => row.id)).toEqual([ROOT]);
    expect(filterSessionRows(rows, 'all', 'example-project').map((row) => row.id)).toContain(ROOT);
    expect(filterSessionRows(rows, 'all', 'old-desktop').map((row) => row.id)).toEqual([OLD]);
    expect(filterSessionRows(rows, 'all', 'bash').map((row) => row.id)).toEqual([ROOT]);
    expect(filterSessionRows(rows, 'all', 'no-such-text')).toEqual([]);
  });

  it('combines the chip and the search text', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);

    expect(filterSessionRows(rows, 'hermes', 'bump').map((row) => row.id)).toEqual([HERMES]);
    expect(filterSessionRows(rows, 'hermes', 'fix the build')).toEqual([]);
  });
});

describe('groupSessionRows', () => {
  it('groups running and ended sessions into the board groups', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);
    const groups = groupSessionRows(rows, BASE);

    expect(groups.map((group) => group.label)).toEqual([
      'Running now',
      'Earlier today',
      'Yesterday',
      'Last week',
      'Older',
    ]);

    expect(groups[0]?.rows.map((row) => row.id)).toEqual([ROOT]);
    expect(groups[1]?.rows.map((row) => row.id).sort()).toEqual([CHILD, TODAY].sort());
    expect(groups[2]?.rows.map((row) => row.id)).toEqual([HERMES]);
    expect(groups[3]?.rows.map((row) => row.id)).toEqual([WEEK]);
    expect(groups[4]?.rows.map((row) => row.id)).toEqual([OLD]);
  });

  it('omits empty groups', () => {
    const rows = deriveSessionRows([sessionStart(ROOT), prompt(ROOT, 'Only one', 1000)], BASE);
    const groups = groupSessionRows(rows, BASE);

    expect(groups).toHaveLength(1);
    expect(groups[0]?.label).toBe('Running now');
  });

  it('sorts rows inside a group by most recent activity', () => {
    const rows = deriveSessionRows(sampleEvents(), BASE);
    const groups = groupSessionRows(rows, BASE);
    const today = groups[1]?.rows ?? [];

    expect(today.map((row) => row.id)).toEqual([TODAY, CHILD]);
  });
});

describe('formatSessionTime', () => {
  it('uses today, yesterday, weekday and short date labels', () => {
    expect(formatSessionTime(ts(-1000), BASE)).toBe('Today 13:59');
    expect(formatSessionTime(ts(-DAY_MS), BASE)).toBe('Yesterday 14:00');
    expect(formatSessionTime(ts(-3 * DAY_MS), BASE)).toBe('Sat 14:00');
    expect(formatSessionTime(ts(-30 * DAY_MS), BASE)).toBe('25 Oct');
    expect(formatSessionTime('not a timestamp', BASE)).toBe('—');
  });
});
