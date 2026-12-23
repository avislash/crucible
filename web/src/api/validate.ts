import { isUnrecordedCause } from './data';
import { EVENT_KINDS, type CrucibleEvent, type EventKind, type Span } from './event';

const ID_PATTERN = /^evt_[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}$/;
const CS_SESSION_PATTERN = /^cs_[0-9a-f]{16}$/;
const CC_SESSION_PATTERN = /^cc_[A-Za-z0-9_-]{1,128}$/;
const RFC3339_PATTERN =
  /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d+)?(?:Z|[+-](\d{2}):(\d{2}))$/;

export type ParseResult =
  | { readonly ok: true; readonly event: CrucibleEvent }
  | { readonly ok: false; readonly error: string };

function fail(error: string): ParseResult {
  return { ok: false, error };
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isSessionId(value: unknown): value is string {
  return (
    typeof value === 'string' && (CS_SESSION_PATTERN.test(value) || CC_SESSION_PATTERN.test(value))
  );
}

function isEventKind(value: unknown): value is EventKind {
  return typeof value === 'string' && EVENT_KINDS.some((kind) => kind === value);
}

function isLeapYear(year: number): boolean {
  return (year % 4 === 0 && year % 100 !== 0) || year % 400 === 0;
}

function daysInMonth(year: number, month: number): number {
  const days = [31, isLeapYear(year) ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
  return days[month - 1] ?? 0;
}

function isValidRfc3339(value: string): boolean {
  const match = RFC3339_PATTERN.exec(value);
  if (match === null) {
    return false;
  }

  const yearText = match[1];
  const monthText = match[2];
  const dayText = match[3];
  const hourText = match[4];
  const minuteText = match[5];
  const secondText = match[6];
  if (
    yearText === undefined ||
    monthText === undefined ||
    dayText === undefined ||
    hourText === undefined ||
    minuteText === undefined ||
    secondText === undefined
  ) {
    return false;
  }

  const year = Number(yearText);
  const month = Number(monthText);
  const day = Number(dayText);
  const hour = Number(hourText);
  const minute = Number(minuteText);
  const second = Number(secondText);

  if (month < 1 || month > 12) {
    return false;
  }
  if (day < 1 || day > daysInMonth(year, month)) {
    return false;
  }
  if (hour > 23 || minute > 59 || second > 59) {
    return false;
  }

  const offsetHourText = match[7];
  const offsetMinuteText = match[8];
  if (offsetHourText !== undefined && offsetMinuteText !== undefined) {
    if (Number(offsetHourText) > 23 || Number(offsetMinuteText) > 59) {
      return false;
    }
  }

  return Number.isFinite(Date.parse(value));
}

export function parseEvent(raw: unknown): ParseResult {
  if (!isPlainObject(raw)) {
    return fail('event must be a JSON object');
  }

  const { v, id, ts, machine, session, parent_session, harness, kind, source, target, span, data } =
    raw;

  if (v !== 1) {
    return fail('v must be 1');
  }

  if (typeof id !== 'string' || !ID_PATTERN.test(id)) {
    return fail('id must be "evt_" followed by a 26-character Crockford ULID');
  }

  if (typeof ts !== 'string' || !isValidRfc3339(ts)) {
    return fail('ts must be a valid RFC 3339 timestamp');
  }

  if (typeof machine !== 'string' || machine === '') {
    return fail('machine must be a non-empty string');
  }

  if (!isEventKind(kind)) {
    return fail('kind is not a known event kind');
  }

  let normalizedSession: string | null;
  if (session === undefined || session === null || session === '') {
    if (kind !== 'gap') {
      return fail('session may only be empty for gap events');
    }
    normalizedSession = null;
  } else if (isSessionId(session)) {
    normalizedSession = session;
  } else {
    return fail('session must match cs_ or cc_ session format');
  }

  let normalizedParentSession: string | null;
  if (parent_session === undefined || parent_session === null) {
    normalizedParentSession = null;
  } else if (isSessionId(parent_session)) {
    normalizedParentSession = parent_session;
  } else {
    return fail('parent_session must be null or match cs_ or cc_ session format');
  }

  if (typeof harness !== 'string' || harness === '') {
    return fail('harness must be a non-empty string');
  }

  if (typeof source !== 'string' || source === '') {
    return fail('source must be a non-empty string');
  }

  let normalizedTarget: string;
  if (target === undefined || target === null) {
    normalizedTarget = '';
  } else if (typeof target === 'string') {
    normalizedTarget = target;
  } else {
    return fail('target must be a string');
  }

  let normalizedSpan: Span | undefined;
  if (span !== undefined && span !== null) {
    if (!isPlainObject(span)) {
      return fail('span must be an object');
    }
    if (
      span.trace_id !== undefined &&
      span.trace_id !== null &&
      typeof span.trace_id !== 'string'
    ) {
      return fail('span.trace_id must be a string when present');
    }
    if (span.span_id !== undefined && span.span_id !== null && typeof span.span_id !== 'string') {
      return fail('span.span_id must be a string when present');
    }
    if (
      span.parent_span_id !== undefined &&
      span.parent_span_id !== null &&
      typeof span.parent_span_id !== 'string'
    ) {
      return fail('span.parent_span_id must be a string when present');
    }
    normalizedSpan = {
      trace_id: typeof span.trace_id === 'string' ? span.trace_id : '',
      span_id: typeof span.span_id === 'string' ? span.span_id : '',
      ...(span.parent_span_id === undefined || span.parent_span_id === null
        ? {}
        : { parent_span_id: span.parent_span_id }),
    };
  }

  if (!isPlainObject(data)) {
    return fail('data must be an object');
  }

  if (kind === 'gap') {
    const cause = data.cause;
    if (cause !== undefined && !isUnrecordedCause(cause)) {
      return fail('gap cause must be a known unrecorded cause');
    }
    for (const field of ['model', 'class', 'claude_session_id'] as const) {
      const value = data[field];
      if (value !== undefined && (typeof value !== 'string' || value === '')) {
        return fail(`gap ${field} must be a non-empty string when present`);
      }
    }
    for (const field of ['request_bytes', 'count'] as const) {
      const value = data[field];
      if (
        value !== undefined &&
        (typeof value !== 'number' ||
          !Number.isFinite(value) ||
          !Number.isInteger(value) ||
          value < 0)
      ) {
        return fail(`gap ${field} must be a non-negative integer when present`);
      }
    }
  }

  const event: CrucibleEvent = {
    v: 1,
    id,
    ts,
    machine,
    session: normalizedSession,
    parent_session: normalizedParentSession,
    harness,
    kind,
    source,
    target: normalizedTarget,
    ...(normalizedSpan === undefined ? {} : { span: normalizedSpan }),
    data,
  };

  return { ok: true, event };
}
