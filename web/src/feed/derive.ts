import { gapEventData, toolEventData } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import { approvalRequestKey } from '../approvals/derive';
import {
  approvalFields,
  modelFields,
  toolAgent,
  type ApprovalFieldValues,
  type ModelFieldValues,
} from '../api/mock/provisional';
import type { BadgeTone } from '../components/Badge';
import {
  isFailureCleared,
  isFailureDismissed,
  type ClearedFailures,
} from '../state/clearedFailures';
import { nodeKey, nodesForEvent } from '../state/nodes';
import { selectSessionLabels } from '../state/selectors';
import { buildSessionIdentityResolver } from '../state/sessionIdentity';
import { sessionLabel } from '../state/sessionLabel';
import { selectTurns, type TurnStatus } from '../state/turns';
import { classifyTool, type ToolClassification } from './classify';
import { formatDuration, formatGap, formatTokens } from './format';

export type ResultColor = 'ok' | 'text' | 'danger' | 'muted';

export interface FeedRowItem {
  readonly kind: 'row';
  readonly key: string;
  readonly at: string;
  readonly session: string;
  readonly agent: string;
  readonly type: { readonly label: string; readonly tone: BadgeTone };
  readonly command: string;
  readonly route: string;
  readonly result: { readonly text: string; readonly color: ResultColor };
  readonly turnId: string | null;
  readonly nodes: readonly string[];
  /** Set on approval rows so the desktop inspector can open the request. */
  readonly approvalKey: string | null;
  /** The tool.end event id for a failed call, used for clear tie-breaks. */
  readonly failureId?: string | undefined;
}

export interface FeedGapItem {
  readonly kind: 'gap';
  readonly key: string;
  readonly at: string;
  readonly text: string;
  readonly detail: string;
  /** True for unrecorded-call warnings: clickable and included in Failures. */
  readonly warning?: boolean;
  readonly session?: string | null;
  readonly agent?: string;
  readonly nodes?: readonly string[];
  readonly failureId?: string;
}

export type FeedItem = FeedRowItem | FeedGapItem;

export const FEED_LIMIT = 200;

interface MutableRow {
  readonly kind: 'row';
  key: string;
  at: string;
  session: string;
  agent: string;
  type: { label: string; tone: BadgeTone };
  command: string;
  route: string;
  result: { text: string; color: ResultColor };
  turnId: string | null;
  nodes: string[];
  approvalKey: string | null;
  rowKind: 'tool' | 'llm' | 'approval';
  pending: boolean;
  failureId?: string | undefined;
}

interface PendingLlm {
  readonly rows: MutableRow[];
  head: number;
}

function labelFor(labels: ReadonlyMap<string, string>, session: string, harness: string): string {
  return labels.get(session) ?? sessionLabel(session, undefined, harness);
}

export function toolClassification(event: CrucibleEvent): ToolClassification {
  const data = toolEventData(event);
  const toolName =
    data.tool !== undefined && data.tool !== ''
      ? data.tool
      : event.target !== ''
        ? event.target
        : undefined;

  if (data.truncated === true && toolName === undefined) {
    return {
      type: { label: 'tool', tone: 'bash' },
      command: '(details dropped: payload too large)',
      route: event.machine,
    };
  }

  return classifyTool(toolName, data.input, event.machine);
}

function toolAgentText(
  event: CrucibleEvent,
  labels: ReadonlyMap<string, string>,
  session: string,
): string {
  const label = labelFor(labels, session, event.harness);
  const agent = toolAgent(event);
  if (agent === undefined) {
    return label;
  }
  return `${label} › ${agent.agentType ?? 'subagent'}`;
}

function toolResult(event: CrucibleEvent): { text: string; color: ResultColor } {
  const data = toolEventData(event);
  const hasError = data.error !== undefined && data.error !== '';

  if (hasError && data.is_interrupt === true) {
    return { text: 'interrupted', color: 'muted' };
  }

  const duration =
    data.duration_ms !== undefined && data.duration_ms >= 0
      ? ` · ${formatDuration(data.duration_ms)}`
      : '';

  if (hasError) {
    return { text: `failed${duration}`, color: 'danger' };
  }

  return { text: `ok${duration}`, color: 'ok' };
}

export function llmCommand(fields: ModelFieldValues): string {
  const prefix = fields.provider === 'anthropic' ? 'messages.create' : 'chat.completions';
  const command = fields.model === undefined ? prefix : `${prefix} ${fields.model}`;

  const tokenParts: number[] = [];
  if (fields.tokens_in !== undefined) {
    tokenParts.push(fields.tokens_in);
  }
  if (fields.cache_read !== undefined) {
    tokenParts.push(fields.cache_read);
  }
  if (fields.cache_write !== undefined) {
    tokenParts.push(fields.cache_write);
  }

  if (tokenParts.length === 0) {
    return command;
  }

  const total = tokenParts.reduce((sum, value) => sum + value, 0);
  return `${command} (${formatTokens(total)} in)`;
}

function llmRoute(fields: ModelFieldValues): string {
  return fields.provider === undefined ? 'hub' : `hub → ${fields.provider}`;
}

function llmResult(fields: ModelFieldValues): { text: string; color: ResultColor } {
  if (fields.tokens_per_s === undefined) {
    return { text: 'done', color: 'text' };
  }
  return { text: `${Math.round(fields.tokens_per_s)} tok/s`, color: 'text' };
}

function approvalCommand(fields: ApprovalFieldValues): string {
  if (fields.action !== undefined && fields.action !== '') {
    return fields.action;
  }
  if (fields.tool !== undefined && fields.tool !== '') {
    return fields.tool;
  }
  return 'approval';
}

function approvalResult(fields: ApprovalFieldValues): { text: string; color: ResultColor } {
  if (fields.decision === 'approved') {
    return { text: 'approved', color: 'ok' };
  }
  if (fields.decision === 'denied') {
    return { text: 'denied', color: 'danger' };
  }
  return { text: 'decided', color: 'text' };
}

function enqueueLlm(pending: Map<string, PendingLlm>, session: string, row: MutableRow): void {
  let queue = pending.get(session);
  if (queue === undefined) {
    queue = { rows: [], head: 0 };
    pending.set(session, queue);
  }
  queue.rows.push(row);
}

function dequeueLlm(pending: Map<string, PendingLlm>, session: string): MutableRow | undefined {
  const queue = pending.get(session);
  if (queue === undefined || queue.head >= queue.rows.length) {
    return undefined;
  }

  const row = queue.rows[queue.head];
  queue.head += 1;

  if (queue.head > 64 && queue.head * 2 >= queue.rows.length) {
    queue.rows.splice(0, queue.head);
    queue.head = 0;
  }

  return row;
}

function addNodes(target: string[], event: CrucibleEvent, session: string | null): void {
  for (const node of nodesForEvent(event, session)) {
    const key = nodeKey(node);
    if (!target.includes(key)) {
      target.push(key);
    }
  }
}

interface TurnLookup {
  readonly idByEvent: ReadonlyMap<string, string>;
  readonly statusByTurn: ReadonlyMap<string, TurnStatus>;
}

function buildTurnLookup(events: readonly CrucibleEvent[]): TurnLookup {
  const idByEvent = new Map<string, string>();
  const statusByTurn = new Map<string, TurnStatus>();
  for (const turn of selectTurns(events)) {
    statusByTurn.set(`${turn.session}\u0000${turn.id}`, turn.status);
    for (const eventId of turn.eventIds) {
      idByEvent.set(eventId, turn.id);
    }
  }
  return { idByEvent, statusByTurn };
}

export function deriveFeed(
  events: readonly CrucibleEvent[],
  labelsOverride?: ReadonlyMap<string, string>,
): readonly FeedItem[] {
  const labels = labelsOverride ?? selectSessionLabels(events);
  const turns = buildTurnLookup(events);
  const items: (MutableRow | FeedGapItem)[] = [];
  const toolRows = new Map<string, MutableRow>();
  const approvalRows = new Map<string, MutableRow>();
  const pendingLlm = new Map<string, PendingLlm>();
  const resolver = buildSessionIdentityResolver(events);

  for (const event of events) {
    if (event.kind === 'gap') {
      const data = gapEventData(event);
      const warning = data.reason === 'unrecorded';
      const session = resolver.resolveEventSession(event);
      const detailParts: string[] = [];
      if (warning) {
        if (data.model !== undefined) {
          detailParts.push(data.model);
        }
        if (data.class !== undefined) {
          detailParts.push(data.class);
        }
        if (data.request_bytes !== undefined) {
          detailParts.push(`${data.request_bytes} bytes`);
        }
      } else {
        if (data.dropped !== undefined) {
          detailParts.push(`${data.dropped} events`);
        }
        if (data.reason !== undefined) {
          detailParts.push(data.reason);
        }
      }
      const nodes: string[] = [];
      if (warning) {
        addNodes(nodes, event, session);
      }
      const agent =
        warning && session !== null ? labelFor(labels, session, event.harness) : undefined;
      items.push({
        kind: 'gap',
        key: event.id,
        at: event.ts,
        text: formatGap(data, event.machine),
        detail: detailParts.join(' · '),
        ...(warning
          ? {
              warning: true,
              session,
              nodes,
              failureId: event.id,
              ...(agent === undefined ? {} : { agent }),
            }
          : {}),
      });
      continue;
    }

    const session = resolver.resolveEventSession(event);
    if (session === null) {
      continue;
    }
    const turnId = turns.idByEvent.get(event.id) ?? null;
    const label = labelFor(labels, session, event.harness);

    switch (event.kind) {
      case 'tool.start': {
        const data = toolEventData(event);
        const toolUseId = data.tool_use_id;
        const rowKey =
          toolUseId !== undefined && toolUseId !== '' ? `${session}\u0000${toolUseId}` : undefined;
        const existing = rowKey !== undefined ? toolRows.get(rowKey) : undefined;

        if (existing?.pending === true) {
          break;
        }

        const classification = toolClassification(event);
        const nodes: string[] = [];
        addNodes(nodes, event, session);
        const row: MutableRow = {
          kind: 'row',
          key: event.id,
          at: event.ts,
          session,
          agent: toolAgentText(event, labels, session),
          type: classification.type,
          command: classification.command,
          route: classification.route,
          result: { text: 'running', color: 'ok' },
          turnId,
          nodes,
          approvalKey: null,
          rowKind: 'tool',
          pending: true,
        };
        items.push(row);
        if (rowKey !== undefined) {
          toolRows.set(rowKey, row);
        }
        break;
      }

      case 'tool.end': {
        const data = toolEventData(event);
        const toolUseId = data.tool_use_id;
        const rowKey =
          toolUseId !== undefined && toolUseId !== '' ? `${session}\u0000${toolUseId}` : undefined;
        const existing = rowKey !== undefined ? toolRows.get(rowKey) : undefined;

        if (existing !== undefined) {
          existing.result = toolResult(event);
          existing.pending = false;
          if (existing.result.text.startsWith('failed')) {
            existing.failureId = event.id;
          }
          addNodes(existing.nodes, event, session);
          break;
        }

        const classification = toolClassification(event);
        const nodes: string[] = [];
        addNodes(nodes, event, session);
        const result = toolResult(event);
        items.push({
          kind: 'row',
          key: event.id,
          at: event.ts,
          session,
          agent: toolAgentText(event, labels, session),
          type: classification.type,
          command: classification.command,
          route: classification.route,
          result,
          turnId,
          nodes,
          approvalKey: null,
          rowKind: 'tool',
          pending: false,
          ...(result.text.startsWith('failed') ? { failureId: event.id } : {}),
        });
        break;
      }

      case 'model.request': {
        const fields = modelFields(event);
        const nodes: string[] = [];
        addNodes(nodes, event, session);
        const row: MutableRow = {
          kind: 'row',
          key: event.id,
          at: event.ts,
          session,
          agent: label,
          type: { label: 'llm', tone: 'llm' },
          command: llmCommand(fields),
          route: llmRoute(fields),
          result: { text: 'running', color: 'ok' },
          turnId,
          nodes,
          approvalKey: null,
          rowKind: 'llm',
          pending: true,
        };
        items.push(row);
        enqueueLlm(pendingLlm, session, row);
        break;
      }

      case 'model.response': {
        const fields = modelFields(event);
        const pendingRow = dequeueLlm(pendingLlm, session);

        if (pendingRow !== undefined) {
          pendingRow.result = llmResult(fields);
          pendingRow.pending = false;
          addNodes(pendingRow.nodes, event, session);
          break;
        }

        const nodes: string[] = [];
        addNodes(nodes, event, session);
        items.push({
          kind: 'row',
          key: event.id,
          at: event.ts,
          session,
          agent: label,
          type: { label: 'llm', tone: 'llm' },
          command: llmCommand(fields),
          route: llmRoute(fields),
          result: llmResult(fields),
          turnId,
          nodes,
          approvalKey: null,
          rowKind: 'llm',
          pending: false,
        });
        break;
      }

      case 'approval.request': {
        const fields = approvalFields(event);
        const classification = classifyTool(fields.tool, undefined, event.machine);
        const approvalId = fields.approval_id;
        const rowKey =
          approvalId !== undefined && approvalId !== ''
            ? `${session}\u0000${approvalId}`
            : undefined;
        const existing = rowKey !== undefined ? approvalRows.get(rowKey) : undefined;

        if (existing?.pending === true) {
          break;
        }

        const nodes: string[] = [];
        addNodes(nodes, event, session);
        const row: MutableRow = {
          kind: 'row',
          key: event.id,
          at: event.ts,
          session,
          agent: label,
          type: classification.type,
          command: approvalCommand(fields),
          route: classification.route,
          result: { text: 'held · needs approval', color: 'danger' },
          turnId,
          nodes,
          approvalKey: approvalRequestKey(event, session),
          rowKind: 'approval',
          pending: true,
        };
        if (rowKey !== undefined) {
          approvalRows.set(rowKey, row);
        }
        items.push(row);
        break;
      }

      case 'approval.decision': {
        const fields = approvalFields(event);
        const approvalId = fields.approval_id;
        const rowKey =
          approvalId !== undefined && approvalId !== ''
            ? `${session}\u0000${approvalId}`
            : undefined;
        const existing = rowKey !== undefined ? approvalRows.get(rowKey) : undefined;
        const result = approvalResult(fields);

        if (existing !== undefined) {
          existing.result = result;
          existing.pending = false;
          addNodes(existing.nodes, event, session);
          break;
        }

        const classification = classifyTool(fields.tool, undefined, event.machine);
        const nodes: string[] = [];
        addNodes(nodes, event, session);
        items.push({
          kind: 'row',
          key: event.id,
          at: event.ts,
          session,
          agent: label,
          type: classification.type,
          command: approvalCommand(fields),
          route: classification.route,
          result,
          turnId,
          nodes,
          approvalKey: null,
          rowKind: 'approval',
          pending: false,
        });
        break;
      }

      default:
        break;
    }
  }

  const finalized = items.map((item): FeedItem => {
    if (item.kind === 'gap') {
      return item;
    }

    if (item.rowKind === 'tool' && item.pending && item.turnId !== null) {
      const status = turns.statusByTurn.get(`${item.session}\u0000${item.turnId}`);
      if (status === 'interrupted') {
        item.result = { text: 'interrupted', color: 'muted' };
      } else if (status === 'ended') {
        item.result = { text: 'no result', color: 'muted' };
      }
    }

    return {
      kind: 'row',
      key: item.key,
      at: item.at,
      session: item.session,
      agent: item.agent,
      type: item.type,
      command: item.command,
      route: item.route,
      result: item.result,
      turnId: item.turnId,
      nodes: item.nodes,
      approvalKey: item.approvalKey,
      ...(item.failureId === undefined ? {} : { failureId: item.failureId }),
    };
  });

  return finalized.reverse();
}

export function filterFeed(items: readonly FeedItem[], key: string | null): readonly FeedItem[] {
  if (key === null) {
    return items;
  }

  return items.filter((item) => {
    if (item.kind !== 'gap') {
      return item.nodes.includes(key);
    }
    if (item.warning !== true) {
      return true;
    }
    return (item.nodes ?? []).includes(key);
  });
}

export function isFailedFeedRow(item: FeedItem): item is FeedRowItem {
  return item.kind === 'row' && item.result.text.startsWith('failed');
}

export function isFailureFeedItem(item: FeedItem): item is FeedRowItem | FeedGapItem {
  if (item.kind === 'row') {
    return item.result.text.startsWith('failed');
  }
  return item.warning === true;
}

function failureNodes(item: FeedRowItem | FeedGapItem): readonly string[] {
  return item.kind === 'row' ? item.nodes : (item.nodes ?? []);
}

function failureItemTime(item: FeedRowItem | FeedGapItem): number {
  const value = Date.parse(item.at);
  return Number.isFinite(value) ? value : 0;
}

const NO_DISMISSED: ReadonlySet<string> = new Set<string>();

function failureItemCleared(
  item: FeedRowItem | FeedGapItem,
  key: string | null,
  cleared: ClearedFailures,
  dismissed: ReadonlySet<string>,
): boolean {
  const at = failureItemTime(item);
  const failureId = item.failureId;
  if (isFailureDismissed(failureId, dismissed)) {
    return true;
  }
  if (key !== null) {
    return isFailureCleared(at, failureId, cleared[key]);
  }
  for (const nodeKey of failureNodes(item)) {
    if (isFailureCleared(at, failureId, cleared[nodeKey])) {
      return true;
    }
  }
  return false;
}

export function isFailureItemCleared(
  item: FeedItem,
  key: string | null,
  cleared: ClearedFailures,
  dismissed: ReadonlySet<string>,
): boolean {
  return isFailureFeedItem(item) && failureItemCleared(item, key, cleared, dismissed);
}

export interface FailureFilterResult {
  readonly items: readonly FeedItem[];
  readonly clearedCount: number;
  readonly totalFailures: number;
}

export function filterFailures(
  items: readonly FeedItem[],
  key: string | null,
  cleared: ClearedFailures,
  showCleared: boolean,
  dismissed: ReadonlySet<string> = NO_DISMISSED,
): FailureFilterResult {
  const matching = items.filter(
    (item): item is FeedRowItem | FeedGapItem =>
      isFailureFeedItem(item) && (key === null || failureNodes(item).includes(key)),
  );
  const clearedItems = matching.filter((item) => failureItemCleared(item, key, cleared, dismissed));
  const clearedSet = new Set(clearedItems.map((item) => item.key));
  const visible = showCleared ? matching : matching.filter((item) => !clearedSet.has(item.key));
  return {
    items: visible,
    clearedCount: clearedItems.length,
    totalFailures: matching.length,
  };
}

export function filterFeedCleared(
  items: readonly FeedItem[],
  key: string | null,
  cleared: ClearedFailures,
  showCleared: boolean,
  dismissed: ReadonlySet<string> = NO_DISMISSED,
): FailureFilterResult {
  if (key === null) {
    return { items, clearedCount: 0, totalFailures: 0 };
  }
  const clearedItems = items.filter(
    (item): item is FeedRowItem | FeedGapItem =>
      isFailureFeedItem(item) &&
      failureNodes(item).includes(key) &&
      failureItemCleared(item, key, cleared, dismissed),
  );
  if (clearedItems.length === 0 || showCleared) {
    return { items, clearedCount: clearedItems.length, totalFailures: clearedItems.length };
  }
  const clearedSet = new Set(clearedItems.map((item) => item.key));
  return {
    items: items.filter(
      (item) => (item.kind === 'gap' && item.warning !== true) || !clearedSet.has(item.key),
    ),
    clearedCount: clearedItems.length,
    totalFailures: clearedItems.length,
  };
}
