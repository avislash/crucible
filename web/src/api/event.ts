export const EVENT_KINDS = [
  'session.start',
  'session.end',
  'prompt',
  'tool.intent',
  'tool.start',
  'tool.end',
  'subagent.start',
  'subagent.end',
  'turn.end',
  'gap',
  'model.request',
  'model.response',
  'approval.request',
  'approval.decision',
  'context',
  'metric',
] as const;

export type EventKind = (typeof EVENT_KINDS)[number];

export interface Span {
  readonly trace_id: string;
  readonly span_id: string;
  readonly parent_span_id?: string;
}

export interface CrucibleEvent {
  readonly v: 1;
  readonly id: string;
  readonly ts: string;
  readonly machine: string;
  readonly session: string | null;
  readonly parent_session: string | null;
  readonly harness: string;
  readonly kind: EventKind;
  readonly source: string;
  readonly target: string;
  readonly span?: Span;
  readonly data: Readonly<Record<string, unknown>>;
}
