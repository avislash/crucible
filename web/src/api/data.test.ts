import { describe, expect, it } from 'vitest';
import type { CrucibleEvent } from './event';
import {
  dataBoolean,
  dataJson,
  dataNumber,
  dataString,
  gapEventData,
  promptEventData,
  sessionEventData,
  subagentEventData,
  toolEventData,
  turnEndEventData,
} from './data';
import { parseEvent } from './validate';

function eventWith(data: Readonly<Record<string, unknown>>, kind = 'prompt'): CrucibleEvent {
  const result = parseEvent({
    v: 1,
    id: 'evt_01JD6R2V5Q8Z4N7K3M9X2B1C0D',
    ts: '2026-11-24T14:02:12.345Z',
    machine: 'laptop',
    session: kind === 'gap' ? null : 'cs_0123456789abcdef',
    parent_session: null,
    harness: 'claude-code',
    kind,
    source: 'claude',
    target: '',
    data,
  });
  if (!result.ok) {
    throw new Error(result.error);
  }
  return result.event;
}

describe('event data readers', () => {
  it('returns strings only for string values', () => {
    const event = eventWith({ text: 'hello', count: 3, flag: true });
    expect(dataString(event, 'text')).toBe('hello');
    expect(dataString(event, 'count')).toBeUndefined();
    expect(dataString(event, 'flag')).toBeUndefined();
    expect(dataString(event, 'missing')).toBeUndefined();
  });

  it('returns finite numbers only for numeric values', () => {
    const event = eventWith({ count: 3, text: '3', infinite: Number.POSITIVE_INFINITY });
    expect(dataNumber(event, 'count')).toBe(3);
    expect(dataNumber(event, 'text')).toBeUndefined();
    expect(dataNumber(event, 'infinite')).toBeUndefined();
    expect(dataNumber(event, 'missing')).toBeUndefined();
  });

  it('returns booleans only for boolean values', () => {
    const event = eventWith({ flag: false, text: 'false' });
    expect(dataBoolean(event, 'flag')).toBe(false);
    expect(dataBoolean(event, 'text')).toBeUndefined();
    expect(dataBoolean(event, 'missing')).toBeUndefined();
  });

  it('returns arbitrary JSON for input and output readers', () => {
    const event = eventWith({ input: { command: 'go test ./...' }, output: 'done' });
    expect(dataJson(event, 'input')).toEqual({ command: 'go test ./...' });
    expect(dataJson(event, 'output')).toBe('done');
    expect(dataJson(event, 'missing')).toBeUndefined();
  });

  it('reads session fields and omits wrong types', () => {
    const event = eventWith(
      {
        claude_session_id: 'cs_0123456789abcdef',
        cwd: 42,
        transcript_path: '/work/example-project/transcript.jsonl',
        hook_event_name: 'SessionStart',
        source: null,
        model: 'claude-opus-5-5',
        reason: 'startup',
      },
      'session.start',
    );
    expect(sessionEventData(event)).toEqual({
      claude_session_id: 'cs_0123456789abcdef',
      transcript_path: '/work/example-project/transcript.jsonl',
      hook_event_name: 'SessionStart',
      model: 'claude-opus-5-5',
      reason: 'startup',
    });
  });

  it('reads tool fields including input, output and flags', () => {
    const event = eventWith(
      {
        tool: 'Bash',
        input: { command: 'go test ./...' },
        output: { exit_code: 0 },
        tool_use_id: 'toolu_01',
        duration_ms: 1180,
        error: '',
        is_interrupt: false,
        truncated: false,
      },
      'tool.end',
    );
    expect(toolEventData(event)).toEqual({
      tool: 'Bash',
      input: { command: 'go test ./...' },
      output: { exit_code: 0 },
      tool_use_id: 'toolu_01',
      duration_ms: 1180,
      error: '',
      is_interrupt: false,
      truncated: false,
    });
  });

  it('omits wrong-typed tool fields', () => {
    const event = eventWith(
      { tool: 42, duration_ms: '1180', is_interrupt: 1, truncated: 'yes' },
      'tool.end',
    );
    expect(toolEventData(event)).toEqual({});
  });

  it('reads prompt, subagent and turn-end messages', () => {
    expect(promptEventData(eventWith({ prompt: 'Run the tests.' }))).toEqual({
      prompt: 'Run the tests.',
    });
    expect(promptEventData(eventWith({ prompt: 5 }))).toEqual({});

    expect(
      subagentEventData(
        eventWith(
          { agent_id: 'agent_01', agent_type: 'Explore', last_assistant_message: 'Found it.' },
          'subagent.end',
        ),
      ),
    ).toEqual({
      agent_id: 'agent_01',
      agent_type: 'Explore',
      last_assistant_message: 'Found it.',
    });
    expect(subagentEventData(eventWith({ agent_id: 1 }, 'subagent.start'))).toEqual({});

    expect(
      turnEndEventData(eventWith({ last_assistant_message: 'All tests pass.' }, 'turn.end')),
    ).toEqual({ last_assistant_message: 'All tests pass.' });
    expect(turnEndEventData(eventWith({ last_assistant_message: false }, 'turn.end'))).toEqual({});
  });

  it('reads gap fields and validates the reason', () => {
    const event = eventWith(
      {
        dropped: 12,
        from: '2026-11-24T14:02:00.000Z',
        to: '2026-11-24T14:02:10.000Z',
        reason: 'queue',
      },
      'gap',
    );
    expect(gapEventData(event)).toEqual({
      dropped: 12,
      from: '2026-11-24T14:02:00.000Z',
      to: '2026-11-24T14:02:10.000Z',
      reason: 'queue',
    });
    expect(gapEventData(eventWith({ reason: 'unknown' }, 'gap'))).toEqual({});
  });

  it('reads unrecorded gap fields', () => {
    const event = eventWith(
      {
        reason: 'unrecorded',
        cause: 'invalid_token',
        model: 'claude-opus-5-5',
        class: 'turn',
        claude_session_id: 'c356162f-d0e1-4f6a-9b2c-123456789abc',
        request_bytes: 12345,
        count: 50,
      },
      'gap',
    );
    expect(gapEventData(event)).toEqual({
      reason: 'unrecorded',
      cause: 'invalid_token',
      model: 'claude-opus-5-5',
      class: 'turn',
      claude_session_id: 'c356162f-d0e1-4f6a-9b2c-123456789abc',
      request_bytes: 12345,
      count: 50,
    });
  });
});
