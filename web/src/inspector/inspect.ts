import {
  gapEventData,
  promptEventData,
  subagentEventData,
  toolEventData,
  turnEndEventData,
} from '../api/data';
import type { CrucibleEvent } from '../api/event';
import {
  approvalFields,
  isInternalSubagent,
  modelFields,
  promptOrigin,
} from '../api/mock/provisional';
import { pendingApprovalCount } from '../approvals/derive';
import { deriveFeed, llmCommand, toolClassification, type FeedRowItem } from '../feed/derive';
import {
  formatClock,
  formatDuration,
  formatGap,
  formatTokens,
  gapMachineName,
  unrecordedCauseText,
  unrecordedFixText,
} from '../feed/format';
import type { EventStoreStats } from '../state/eventStore';
import {
  nodeColor,
  nodeKey,
  nodeTitle,
  nodesForEvent,
  stationForTool,
  stationName,
  type NodeRef,
  type StationKind,
} from '../state/nodes';
import { selectSessionLabels, selectSessions, type SessionSummary } from '../state/selectors';
import {
  buildSessionIdentityResolver,
  isGatewayEvent,
  type SessionIdentityResolver,
} from '../state/sessionIdentity';
import {
  accumulateSessionModel,
  emptySessionModelState,
  modelDisplay,
} from '../state/sessionModel';
import { harnessDisplayName, sessionLabel } from '../state/sessionLabel';

export interface IoItem {
  readonly key: string;
  readonly dir: 'IN' | 'OUT';
  readonly peer: string;
  readonly at: string;
  readonly text: string;
}

export interface NodeDetail {
  readonly title: string;
  readonly kindLine: string;
  readonly color: string;
  readonly rows: readonly {
    readonly label: string;
    readonly value: string;
    readonly tone?: 'danger';
  }[];
  readonly io: readonly IoItem[];
}

export interface OverviewStats {
  readonly anthropicTps: number | null;
  readonly deepseekTps: number | null;
  readonly modelCallsPerMin: number;
  readonly heldForApproval: number;
}

interface NodeRow {
  readonly label: string;
  readonly value: string;
  readonly tone?: 'danger';
}

interface MappedEvent {
  readonly event: CrucibleEvent;
  readonly nodes: readonly NodeRef[];
  readonly keys: readonly string[];
}

const DASH = '—';
const IO_LIMIT = 100;
const OVERVIEW_WINDOW_MS = 60_000;

const STATION_TOOL_TEXT: Readonly<Record<StationKind, string>> = {
  shell: 'Bash',
  files: 'Read, Edit, Write, Grep, Glob',
  subagents: 'Task',
  web: 'WebFetch, WebSearch',
  tools: 'other tools',
};

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export function oneLine(text: string, max = 300): string {
  const lines = text.split(/\r?\n/);
  const first = (lines[0] ?? '').trim();
  const joined = lines.length > 1 ? `${first} …` : first;
  if (joined.length > max) {
    return `${joined.slice(0, Math.max(0, max - 1))}…`;
  }
  return joined;
}

function labelFor(labels: ReadonlyMap<string, string>, session: string): string {
  return labels.get(session) ?? session;
}

function toolName(event: CrucibleEvent): string | undefined {
  const tool = toolEventData(event).tool;
  if (tool !== undefined && tool !== '') {
    return tool;
  }
  return event.target === '' ? undefined : event.target;
}

function peerForTool(tool: string | undefined): string {
  const target = stationForTool(tool);
  return typeof target === 'string' ? stationName(target) : target.mcp;
}

function modelTitleFor(event: CrucibleEvent, labels: ReadonlyMap<string, string>): string {
  return nodeTitle({ kind: 'model', provider: modelFields(event).provider ?? 'other' }, labels);
}

function toolStartText(event: CrucibleEvent): string {
  return toolClassification(event).command;
}

function outputSummary(output: unknown): string {
  if (typeof output === 'string') {
    return output;
  }
  if (isPlainObject(output)) {
    const stdout = output.stdout;
    if (typeof stdout === 'string') {
      return stdout;
    }
  }
  return 'ok';
}

function toolEndText(event: CrucibleEvent): string {
  const data = toolEventData(event);
  if (data.error !== undefined && data.error !== '') {
    return `failed: ${data.error}`;
  }

  let text = outputSummary(data.output);
  if (data.duration_ms !== undefined) {
    text += ` · ${formatDuration(data.duration_ms)}`;
  }
  return text;
}

function modelResponseText(event: CrucibleEvent): string {
  const fields = modelFields(event);
  const out = fields.tokens_out === undefined ? '?' : String(fields.tokens_out);
  let text = `${out} out`;
  if (fields.stop_reason !== undefined) {
    text += ` · ${fields.stop_reason}`;
  }
  return text;
}

function subagentStartText(event: CrucibleEvent): string {
  return `start ${subagentEventData(event).agent_type ?? 'subagent'}`;
}

function subagentEndText(event: CrucibleEvent): string {
  return subagentEventData(event).last_assistant_message ?? 'done';
}

function approvalRequestText(event: CrucibleEvent): string {
  return `held: ${approvalFields(event).action ?? 'approval'}`;
}

function approvalDecisionText(event: CrucibleEvent): string {
  const fields = approvalFields(event);
  const decision = fields.decision ?? 'decided';
  return fields.decided_by === undefined ? decision : `${decision} by ${fields.decided_by}`;
}

function makeIo(event: CrucibleEvent, dir: 'IN' | 'OUT', peer: string, text: string): IoItem {
  return { key: event.id, dir, peer, at: event.ts, text };
}

function agentIoForEvent(event: CrucibleEvent, labels: ReadonlyMap<string, string>): IoItem | null {
  switch (event.kind) {
    case 'prompt':
      return makeIo(
        event,
        'IN',
        promptOrigin(event) === 'agent' ? 'agent report' : 'you',
        oneLine(promptEventData(event).prompt ?? ''),
      );
    case 'tool.start':
      return makeIo(
        event,
        'OUT',
        `→ ${peerForTool(toolName(event))}`,
        oneLine(toolStartText(event)),
      );
    case 'tool.end':
      return makeIo(event, 'IN', `← ${peerForTool(toolName(event))}`, oneLine(toolEndText(event)));
    case 'model.request':
      return makeIo(
        event,
        'OUT',
        `→ ${modelTitleFor(event, labels)}`,
        oneLine(llmCommand(modelFields(event))),
      );
    case 'model.response':
      return makeIo(
        event,
        'IN',
        `← ${modelTitleFor(event, labels)}`,
        oneLine(modelResponseText(event)),
      );
    case 'turn.end': {
      const message = turnEndEventData(event).last_assistant_message;
      if (message === undefined) {
        return null;
      }
      return makeIo(event, 'OUT', '→ you', oneLine(message));
    }
    case 'subagent.start':
      return makeIo(event, 'OUT', '→ Subagents', oneLine(subagentStartText(event)));
    case 'subagent.end':
      if (isInternalSubagent(event)) {
        return null;
      }
      return makeIo(event, 'IN', '← Subagents', oneLine(subagentEndText(event)));
    case 'approval.request':
      return makeIo(event, 'OUT', '→ hub', oneLine(approvalRequestText(event)));
    case 'approval.decision':
      return makeIo(event, 'IN', '← hub', oneLine(approvalDecisionText(event)));
    default:
      return null;
  }
}

function mirroredIoForEvent(
  event: CrucibleEvent,
  labels: ReadonlyMap<string, string>,
  resolver: SessionIdentityResolver,
): IoItem | null {
  const session = resolver.resolveEventSession(event);
  const label = session === null ? '' : labelFor(labels, session);

  switch (event.kind) {
    case 'tool.start':
      return makeIo(event, 'IN', `← ${label}`, oneLine(toolStartText(event)));
    case 'tool.end':
      return makeIo(event, 'OUT', `→ ${label}`, oneLine(toolEndText(event)));
    case 'model.request':
      return makeIo(event, 'IN', `← ${label}`, oneLine(llmCommand(modelFields(event))));
    case 'model.response':
      return makeIo(event, 'OUT', `→ ${label}`, oneLine(modelResponseText(event)));
    case 'subagent.start':
      return makeIo(event, 'IN', `← ${label}`, oneLine(subagentStartText(event)));
    case 'subagent.end':
      if (isInternalSubagent(event)) {
        return null;
      }
      return makeIo(event, 'OUT', `→ ${label}`, oneLine(subagentEndText(event)));
    case 'approval.request':
      return makeIo(event, 'IN', `← ${label}`, oneLine(approvalRequestText(event)));
    case 'approval.decision':
      return makeIo(event, 'OUT', `→ ${label}`, oneLine(approvalDecisionText(event)));
    default:
      return null;
  }
}

function hubIoForEvent(
  item: MappedEvent,
  labels: ReadonlyMap<string, string>,
  resolver: SessionIdentityResolver,
): IoItem | null {
  const event = item.event;

  if (event.kind === 'gap') {
    return makeIo(event, 'IN', 'outbox', oneLine(formatGap(gapEventData(event), event.machine)));
  }

  const source = item.nodes.find((node) => node.kind !== 'agent' && node.kind !== 'hub');
  const prefix = source === undefined ? '' : `${nodeTitle(source, labels)}: `;
  const session = resolver.resolveEventSession(event);
  const label = session === null ? '' : labelFor(labels, session);

  switch (event.kind) {
    case 'tool.start':
      return makeIo(event, 'IN', `← ${label}`, oneLine(`${prefix}${toolStartText(event)}`));
    case 'tool.end':
      return makeIo(event, 'OUT', `→ ${label}`, oneLine(`${prefix}${toolEndText(event)}`));
    case 'model.request':
      return makeIo(
        event,
        'IN',
        `← ${label}`,
        oneLine(`${prefix}${llmCommand(modelFields(event))}`),
      );
    case 'model.response':
      return makeIo(event, 'OUT', `→ ${label}`, oneLine(`${prefix}${modelResponseText(event)}`));
    case 'subagent.start':
      return makeIo(event, 'IN', `← ${label}`, oneLine(`${prefix}${subagentStartText(event)}`));
    case 'subagent.end':
      if (isInternalSubagent(event)) {
        return null;
      }
      return makeIo(event, 'OUT', `→ ${label}`, oneLine(`${prefix}${subagentEndText(event)}`));
    case 'approval.request':
      return makeIo(event, 'IN', `← ${label}`, oneLine(`${prefix}${approvalRequestText(event)}`));
    case 'approval.decision':
      return makeIo(event, 'OUT', `→ ${label}`, oneLine(`${prefix}${approvalDecisionText(event)}`));
    default:
      return null;
  }
}

function collectIo(
  node: NodeRef,
  mapped: readonly MappedEvent[],
  labels: ReadonlyMap<string, string>,
  resolver: SessionIdentityResolver,
): readonly IoItem[] {
  const key = nodeKey(node);
  const items: IoItem[] = [];

  for (const item of mapped) {
    if (!item.keys.includes(key)) {
      continue;
    }

    let ioItem: IoItem | null;
    if (node.kind === 'agent') {
      ioItem = agentIoForEvent(item.event, labels);
    } else if (node.kind === 'hub') {
      ioItem = hubIoForEvent(item, labels, resolver);
    } else {
      ioItem = mirroredIoForEvent(item.event, labels, resolver);
    }

    if (ioItem !== null) {
      items.push(ioItem);
    }
  }

  return items.length > IO_LIMIT ? items.slice(items.length - IO_LIMIT) : items;
}

function toolEventIds(events: readonly CrucibleEvent[]): ReadonlySet<string> {
  const ids = new Set<string>();
  for (const event of events) {
    if (event.kind === 'tool.start' || event.kind === 'tool.end') {
      ids.add(event.id);
    }
  }
  return ids;
}

function agentRows(
  node: Extract<NodeRef, { readonly kind: 'agent' }>,
  events: readonly CrucibleEvent[],
  feed: readonly FeedRowItem[],
  ids: ReadonlySet<string>,
  sessions: readonly SessionSummary[],
  resolver: SessionIdentityResolver,
): readonly NodeRow[] {
  const session = node.session;
  const sessionEvents = events.filter((event) => resolver.resolveEventSession(event) === session);

  const modelState = emptySessionModelState();
  for (const event of sessionEvents) {
    const parsedTs = Date.parse(event.ts);
    accumulateSessionModel(modelState, event, Number.isFinite(parsedTs) ? parsedTs : 0, {
      gateway: isGatewayEvent(event),
    });
  }
  const display = modelDisplay(modelState);
  const model = display.model ?? undefined;
  const contextText =
    display.context === null
      ? DASH
      : `${Math.round((display.context.tokens / display.context.window) * 100)}% of window`;

  let tokensIn = 0;
  let tokensOut = 0;
  let responses = 0;
  for (const event of sessionEvents) {
    if (event.kind !== 'model.response') {
      continue;
    }
    const fields = modelFields(event);
    responses += 1;
    tokensIn += (fields.tokens_in ?? 0) + (fields.cache_read ?? 0) + (fields.cache_write ?? 0);
    tokensOut += fields.tokens_out ?? 0;
  }

  const toolCalls = feed.filter((row) => row.session === session && ids.has(row.key)).length;

  const summary = sessions.find((entry) => entry.id === session);
  const status = summary === undefined ? DASH : summary.active ? 'running' : 'ended';
  const held = pendingApprovalCount(events, session);

  const rows: NodeRow[] = [
    { label: 'Model', value: model ?? DASH },
    { label: 'Context', value: contextText },
    {
      label: 'Tokens in / out',
      value: responses === 0 ? DASH : `${formatTokens(tokensIn)} / ${formatTokens(tokensOut)}`,
    },
    { label: 'Tool calls', value: String(toolCalls) },
    { label: 'Status', value: status },
  ];

  if (held > 0) {
    rows.push({ label: 'Held for approval', value: String(held), tone: 'danger' });
  }

  return rows;
}

function stationRows(
  node: Extract<NodeRef, { readonly kind: 'station' | 'mcp' }>,
  feed: readonly FeedRowItem[],
  ids: ReadonlySet<string>,
  mapped: readonly MappedEvent[],
  labels: ReadonlyMap<string, string>,
  resolver: SessionIdentityResolver,
): readonly NodeRow[] {
  const key = nodeKey(node);
  const matching = feed.filter((row) => ids.has(row.key) && row.nodes.includes(key));

  const calls = matching.length;
  const running = matching.filter((row) => row.result.text === 'running').length;
  const failures = matching.filter((row) => row.result.text.startsWith('failed')).length;

  const rows: NodeRow[] = [
    { label: 'Calls', value: String(calls) },
    { label: 'Running', value: String(running) },
    { label: 'Failures', value: String(failures) },
  ];

  if (node.kind === 'mcp') {
    const clients: string[] = [];
    for (const item of mapped) {
      if (!item.keys.includes(key)) {
        continue;
      }
      const eventSession = resolver.resolveEventSession(item.event);
      if (eventSession === null) {
        continue;
      }
      const label = labelFor(labels, eventSession);
      if (!clients.includes(label)) {
        clients.push(label);
      }
    }
    rows.push({ label: 'Clients', value: clients.length === 0 ? DASH : clients.join(', ') });
  }

  return rows;
}

function modelRows(
  node: Extract<NodeRef, { readonly kind: 'model' }>,
  events: readonly CrucibleEvent[],
  feed: readonly FeedRowItem[],
): readonly NodeRow[] {
  const key = nodeKey(node);
  const requests = feed.filter((row) => row.nodes.includes(key)).length;

  let tokensIn = 0;
  let tokensOut = 0;
  let responses = 0;
  let lastRate: number | undefined;
  const models: string[] = [];

  for (const event of events) {
    if (event.kind !== 'model.request' && event.kind !== 'model.response') {
      continue;
    }
    const fields = modelFields(event);
    if ((fields.provider ?? 'other') !== node.provider) {
      continue;
    }
    if (fields.model !== undefined && !models.includes(fields.model)) {
      models.push(fields.model);
    }
    if (event.kind === 'model.response') {
      responses += 1;
      tokensIn += (fields.tokens_in ?? 0) + (fields.cache_read ?? 0) + (fields.cache_write ?? 0);
      tokensOut += fields.tokens_out ?? 0;
      if (fields.tokens_per_s !== undefined) {
        lastRate = fields.tokens_per_s;
      }
    }
  }

  return [
    { label: 'Requests', value: String(requests) },
    {
      label: 'Tokens in / out',
      value: responses === 0 ? DASH : `${formatTokens(tokensIn)} / ${formatTokens(tokensOut)}`,
    },
    { label: 'Last rate', value: lastRate === undefined ? DASH : `${Math.round(lastRate)} tok/s` },
    { label: 'Models', value: models.length === 0 ? DASH : models.join(', ') },
  ];
}

function hubRows(
  events: readonly CrucibleEvent[],
  mapped: readonly MappedEvent[],
  stats: EventStoreStats,
): readonly NodeRow[] {
  const servers = new Set<string>();
  for (const item of mapped) {
    for (const node of item.nodes) {
      if (node.kind === 'mcp') {
        servers.add(node.server);
      }
    }
  }

  let modelRequests = 0;
  let gaps = 0;
  let lost = 0;
  for (const event of events) {
    if (event.kind === 'model.request') {
      modelRequests += 1;
    }
    if (event.kind === 'gap') {
      gaps += 1;
      lost += gapEventData(event).dropped ?? 0;
    }
  }

  return [
    { label: 'MCP servers', value: String(servers.size) },
    { label: 'Model requests', value: String(modelRequests) },
    { label: 'Events stored', value: String(events.length) },
    { label: 'Invalid dropped', value: String(stats.invalid) },
    { label: 'Duplicates dropped', value: String(stats.duplicates) },
    { label: 'Gaps', value: String(gaps) },
    { label: 'Events lost', value: String(lost) },
  ];
}

function rowsFor(
  node: NodeRef,
  events: readonly CrucibleEvent[],
  feed: readonly FeedRowItem[],
  ids: ReadonlySet<string>,
  mapped: readonly MappedEvent[],
  labels: ReadonlyMap<string, string>,
  sessions: readonly SessionSummary[],
  stats: EventStoreStats,
  resolver: SessionIdentityResolver,
): readonly NodeRow[] {
  switch (node.kind) {
    case 'agent':
      return agentRows(node, events, feed, ids, sessions, resolver);
    case 'station':
    case 'mcp':
      return stationRows(node, feed, ids, mapped, labels, resolver);
    case 'model':
      return modelRows(node, events, feed);
    case 'hub':
      return hubRows(events, mapped, stats);
  }
}

function modelKindLine(provider: string): string {
  if (provider === 'anthropic') {
    return 'Cloud model · via hub';
  }
  if (provider === 'deepseek') {
    return 'Spark model · via hub';
  }
  return 'Model · via hub';
}

function kindLineFor(
  node: NodeRef,
  sessions: readonly SessionSummary[],
  labels: ReadonlyMap<string, string>,
): string {
  switch (node.kind) {
    case 'agent': {
      const session = sessions.find((entry) => entry.id === node.session);
      const harness = session?.harness ?? 'unknown';
      const machine = session?.machine ?? DASH;
      let line = `Agent · ${harnessDisplayName(harness)} · ${machine}`;
      const parent = session?.parentSession;
      if (parent !== null && parent !== undefined) {
        line += ` · child of ${labelFor(labels, parent)}`;
      }
      return line;
    }
    case 'station': {
      const session = sessions.find((entry) => entry.id === node.session);
      const machine = session?.machine ?? DASH;
      return `Local tool · ${STATION_TOOL_TEXT[node.station]} · ${machine}`;
    }
    case 'mcp':
      return 'MCP server on hub';
    case 'model':
      return modelKindLine(node.provider);
    case 'hub':
      return 'Hub · gateway, MCP and events';
  }
}

export interface CallDetail {
  readonly key: string;
  readonly command: string;
  readonly agent: string;
  readonly at: string;
  readonly route: string;
  readonly result: string;
  readonly failed: boolean;
  readonly input: string;
  readonly output: string;
}

export interface GapDetailRow {
  readonly label: string;
  readonly value: string;
}

export interface GapDetail {
  readonly key: string;
  readonly title: string;
  readonly kindLine: string;
  readonly rows: readonly GapDetailRow[];
}

export function inspectGap(events: readonly CrucibleEvent[], key: string): GapDetail | null {
  const event = events.find((entry) => entry.id === key && entry.kind === 'gap');
  if (event === undefined) {
    return null;
  }

  const data = gapEventData(event);
  const machine = gapMachineName(event.machine);
  const clock = formatClock(event.ts);

  if (data.reason !== 'unrecorded') {
    return {
      key,
      title: formatGap(data, event.machine),
      kindLine: `${machine} · ${clock}`,
      rows: [
        { label: 'Reason', value: data.reason ?? DASH },
        { label: 'Dropped', value: data.dropped === undefined ? DASH : String(data.dropped) },
        { label: 'From', value: data.from ?? DASH },
        { label: 'To', value: data.to ?? DASH },
      ],
    };
  }

  const resolver = buildSessionIdentityResolver(events);
  const session = resolver.resolveEventSession(event);
  const labels = selectSessionLabels(events);
  const agent =
    session === null
      ? undefined
      : (labels.get(session) ?? sessionLabel(session, undefined, event.harness));
  const rows: GapDetailRow[] = [];
  if (data.cause === undefined) {
    rows.push({ label: 'Cause', value: 'unknown' });
    rows.push({ label: 'Detail', value: 'cause unknown' });
  } else {
    rows.push({ label: 'Cause', value: data.cause });
    rows.push({ label: 'Detail', value: unrecordedCauseText(data.cause, machine) });
    rows.push({ label: 'Fix', value: unrecordedFixText(data.cause, machine) });
  }
  rows.push(
    { label: 'Model', value: data.model ?? DASH },
    { label: 'Class', value: data.class ?? DASH },
    { label: 'Count', value: data.count === undefined ? DASH : String(data.count) },
    {
      label: 'Request bytes',
      value: data.request_bytes === undefined ? DASH : String(data.request_bytes),
    },
    { label: 'Claude session', value: data.claude_session_id ?? DASH },
    { label: 'Machine', value: machine },
    { label: 'Session', value: session ?? DASH },
  );

  return {
    key,
    title: 'model call not recorded',
    kindLine: agent === undefined ? `${machine} · ${clock}` : `${agent} · ${machine} · ${clock}`,
    rows,
  };
}

function formatCallValue(value: unknown): string {
  if (value === undefined || value === null) {
    return '';
  }
  if (typeof value === 'string') {
    return value;
  }
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return '[unserializable value]';
  }
}

function callOutputText(output: unknown, error: string | undefined, truncated: boolean): string {
  const formatted = formatCallValue(output);
  const errorText = error !== undefined && error !== '' ? `failed: ${error}` : '';

  if (errorText !== '' && formatted !== '') {
    return `${errorText}\n${formatted}`;
  }
  if (errorText !== '') {
    return errorText;
  }
  if (formatted !== '') {
    return formatted;
  }
  if (truncated) {
    return '(details dropped: payload too large)';
  }
  return '';
}

export function inspectCall(events: readonly CrucibleEvent[], key: string): CallDetail | null {
  const item = deriveFeed(events).find(
    (entry): entry is FeedRowItem => entry.kind === 'row' && entry.key === key,
  );
  if (item === undefined) {
    return null;
  }

  let start: CrucibleEvent | undefined;
  let end: CrucibleEvent | undefined;
  for (const event of events) {
    if (event.kind !== 'tool.start' && event.kind !== 'tool.end') {
      continue;
    }
    if (event.id === key) {
      if (event.kind === 'tool.start') {
        start = event;
      } else {
        end = event;
      }
    }
  }

  const anchor = start ?? end;
  if (anchor !== undefined) {
    const anchorData = toolEventData(anchor);
    const toolUseId = anchorData.tool_use_id;
    if (toolUseId !== undefined && toolUseId !== '') {
      const resolver = buildSessionIdentityResolver(events);
      const anchorSession = resolver.resolveEventSession(anchor);
      for (const event of events) {
        if (resolver.resolveEventSession(event) !== anchorSession) {
          continue;
        }
        if (event.kind !== 'tool.start' && event.kind !== 'tool.end') {
          continue;
        }
        if (toolEventData(event).tool_use_id !== toolUseId) {
          continue;
        }
        if (event.kind === 'tool.start' && start === undefined) {
          start = event;
        }
        if (event.kind === 'tool.end') {
          end = event;
        }
      }
    }
  }

  const startData = start === undefined ? undefined : toolEventData(start);
  const endData = end === undefined ? undefined : toolEventData(end);
  const inputValue =
    startData?.input !== undefined
      ? startData.input
      : endData?.input !== undefined
        ? endData.input
        : undefined;
  const output = callOutputText(endData?.output, endData?.error, endData?.truncated === true);

  return {
    key,
    command: item.command,
    agent: item.agent,
    at: item.at,
    route: item.route,
    result: item.result.text,
    failed: item.result.text.startsWith('failed'),
    input: formatCallValue(inputValue),
    output,
  };
}

export function inspectNode(
  events: readonly CrucibleEvent[],
  node: NodeRef,
  stats: EventStoreStats,
  labelsOverride?: ReadonlyMap<string, string>,
): NodeDetail {
  const labels = labelsOverride ?? selectSessionLabels(events);
  const sessions = selectSessions(events);
  const resolver = buildSessionIdentityResolver(events);
  const mapped: MappedEvent[] = events.map((event) => {
    const nodes = nodesForEvent(event, resolver.resolveEventSession(event));
    return { event, nodes, keys: nodes.map(nodeKey) };
  });
  const feed = deriveFeed(events, labels).filter(
    (item): item is FeedRowItem => item.kind === 'row',
  );
  const ids = toolEventIds(events);

  return {
    title: nodeTitle(node, labels),
    kindLine: kindLineFor(node, sessions, labels),
    color: nodeColor(node),
    rows: rowsFor(node, events, feed, ids, mapped, labels, sessions, stats, resolver),
    io: collectIo(node, mapped, labels, resolver),
  };
}

export function overviewStats(events: readonly CrucibleEvent[], nowMs: number): OverviewStats {
  const windowStart = nowMs - OVERVIEW_WINDOW_MS;
  let anthropicTps: number | null = null;
  let deepseekTps: number | null = null;
  let requests = 0;
  let responses = 0;

  for (const event of events) {
    const ts = Date.parse(event.ts);
    if (!Number.isFinite(ts) || ts < windowStart || ts > nowMs) {
      continue;
    }

    if (event.kind === 'model.response') {
      const fields = modelFields(event);
      if (fields.provider === 'anthropic' && fields.tokens_per_s !== undefined) {
        anthropicTps = Math.round(fields.tokens_per_s);
      }
      if (fields.provider === 'deepseek' && fields.tokens_per_s !== undefined) {
        deepseekTps = Math.round(fields.tokens_per_s);
      }
      responses += 1;
    } else if (event.kind === 'model.request') {
      requests += 1;
    }
  }

  return {
    anthropicTps,
    deepseekTps,
    modelCallsPerMin: requests > 0 ? requests : responses,
    heldForApproval: pendingApprovalCount(events),
  };
}
