import { describe, expect, it } from 'vitest';
import invalidEvents from './__fixtures__/events.invalid.json';
import validEvents from './__fixtures__/events.valid.json';
import { parseEvent } from './validate';

const BASE_EVENT = {
  v: 1,
  id: 'evt_01JD6R2V5Q8Z4N7K3M9X2B1C0D',
  ts: '2026-11-24T14:02:12.345Z',
  machine: 'laptop',
  session: 'cs_0123456789abcdef',
  parent_session: null,
  harness: 'claude-code',
  kind: 'prompt',
  source: 'claude',
  target: '',
  data: {},
};

describe('parseEvent', () => {
  it('accepts every valid fixture', () => {
    for (const [index, raw] of validEvents.entries()) {
      const result = parseEvent(raw);
      expect(result.ok, `valid fixture ${String(index)}`).toBe(true);
    }
  });

  it('rejects every invalid fixture', () => {
    for (const entry of invalidEvents) {
      const result = parseEvent(entry.event);
      expect(result.ok, entry.name).toBe(false);
      if (!result.ok) {
        expect(result.error).toBeTypeOf('string');
        expect(result.error.length).toBeGreaterThan(0);
      }
    }
  });

  it('accepts lowercase ULID characters after a lowercase evt_ prefix', () => {
    const result = parseEvent({
      ...BASE_EVENT,
      id: 'evt_01jd6r2v5q8z4n7k3m9x2b1c0d',
    });
    expect(result.ok).toBe(true);
  });

  it('accepts RFC 3339 offsets and leap days', () => {
    const offset = parseEvent({ ...BASE_EVENT, ts: '2026-11-24T14:02:12.345+05:30' });
    expect(offset.ok).toBe(true);

    const leapDay = parseEvent({ ...BASE_EVENT, ts: '2028-02-29T00:00:00Z' });
    expect(leapDay.ok).toBe(true);
  });

  it('accepts a gap event with a null session', () => {
    const result = parseEvent({ ...BASE_EVENT, kind: 'gap', session: null });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.event.session).toBeNull();
      expect(result.event.kind).toBe('gap');
    }
  });

  it('accepts a gap event with a missing session', () => {
    const result = parseEvent({ ...BASE_EVENT, kind: 'gap', session: undefined });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.event.session).toBeNull();
    }
  });

  it('accepts an unrecorded gap with its optional fields', () => {
    const result = parseEvent({
      ...BASE_EVENT,
      kind: 'gap',
      session: null,
      source: 'gateway',
      machine: 'laptop|unknown',
      data: {
        reason: 'unrecorded',
        cause: 'missing_token',
        model: 'claude-opus-5-5',
        class: 'turn',
        claude_session_id: 'c356162f-d0e1-4f6a-9b2c-123456789abc',
        request_bytes: 12345,
        count: 50,
      },
    });
    expect(result.ok).toBe(true);
  });

  it('accepts unrecorded gaps without the new fields and older gap events', () => {
    const minimal = parseEvent({
      ...BASE_EVENT,
      kind: 'gap',
      session: null,
      source: 'gateway',
      data: { reason: 'unrecorded' },
    });
    expect(minimal.ok).toBe(true);

    const older = parseEvent({
      ...BASE_EVENT,
      kind: 'gap',
      session: null,
      data: { dropped: 12, reason: 'queue' },
    });
    expect(older.ok).toBe(true);
  });

  it.each([
    ['unknown cause', { reason: 'unrecorded', cause: 'expired' }],
    ['numeric model', { reason: 'unrecorded', model: 42 }],
    ['numeric class', { reason: 'unrecorded', class: 1 }],
    ['empty claude_session_id', { reason: 'unrecorded', claude_session_id: '' }],
    ['string request_bytes', { reason: 'unrecorded', request_bytes: '12345' }],
    ['negative request_bytes', { reason: 'unrecorded', request_bytes: -1 }],
    ['fractional count', { reason: 'unrecorded', count: 1.5 }],
    ['string count', { reason: 'unrecorded', count: '50' }],
  ])('rejects an unrecorded gap with %s', (_name, data) => {
    const result = parseEvent({
      ...BASE_EVENT,
      kind: 'gap',
      session: null,
      source: 'gateway',
      data,
    });
    expect(result.ok).toBe(false);
  });

  it('normalizes missing fields and drops unknown top-level fields', () => {
    const result = parseEvent({
      ...BASE_EVENT,
      target: undefined,
      parent_session: undefined,
      ignored_field: 'dropped',
    });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.event.target).toBe('');
      expect(result.event.parent_session).toBeNull();
      expect('ignored_field' in result.event).toBe(false);
    }
  });

  it('normalizes a null target to an empty string', () => {
    const result = parseEvent({ ...BASE_EVENT, target: null });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.event.target).toBe('');
    }
  });

  it('treats null optional span ids as missing', () => {
    const result = parseEvent({
      ...BASE_EVENT,
      span: { trace_id: null, span_id: null, parent_span_id: null },
    });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.event.span).toEqual({ trace_id: '', span_id: '' });
    }
  });

  it('omits a null span', () => {
    const result = parseEvent({ ...BASE_EVENT, span: null });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.event.span).toBeUndefined();
      expect('span' in result.event).toBe(false);
    }
  });

  it('normalizes missing span ids to empty strings', () => {
    const result = parseEvent({ ...BASE_EVENT, span: {} });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.event.span).toEqual({ trace_id: '', span_id: '' });
    }
  });

  it('rejects a numeric span id', () => {
    const result = parseEvent({
      ...BASE_EVENT,
      span: { trace_id: 'trace_01', span_id: 42 },
    });
    expect(result.ok).toBe(false);
  });

  it('keeps a valid span with an optional parent', () => {
    const result = parseEvent({
      ...BASE_EVENT,
      span: { trace_id: 'trace_01', span_id: 'span_01', parent_span_id: 'span_00' },
    });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.event.span).toEqual({
        trace_id: 'trace_01',
        span_id: 'span_01',
        parent_span_id: 'span_00',
      });
    }
  });
});
