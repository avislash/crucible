import { describe, expect, it } from 'vitest';
import { deriveFeed } from '../feed/derive';
import { deriveMapFromAggregates } from '../map/derive';
import { EventStore } from './eventStore';
import { selectSessions } from './selectors';

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
const NOW = Date.parse('2026-12-16T12:00:00.000Z');
const SESSIONS = [
  'cs_aaaaaaaaaaaaaaaa',
  'cs_bbbbbbbbbbbbbbbb',
  'cs_cccccccccccccccc',
  'cs_dddddddddddddddd',
] as const;

function encodeBase32(value: number, length: number): string {
  let out = '';
  let current = value;
  for (let index = 0; index < length; index += 1) {
    out = `${ID_CHARS[current % ID_CHARS.length] ?? '0'}${out}`;
    current = Math.floor(current / ID_CHARS.length);
  }
  return out;
}

function gatewayModel(sequence: number): Readonly<Record<string, unknown>> {
  return {
    provider: 'anthropic',
    model: 'claude-opus-5-5',
    model_family: 'opus',
    class: 'turn',
    context_tokens: 50_000 + (sequence % 20) * 100,
    context_window: 200_000,
    input_tokens: 1_200,
    output_tokens: 150,
    cache_read_input_tokens: 3_000,
    cache_creation_input_tokens: 400,
    ttft_ms: 640,
    tokens_per_s: 55.2,
    prompt_id: `prompt_${Math.floor(sequence / 5)}`,
  };
}

function buildReplay(count: number): readonly unknown[] {
  const events: Record<string, unknown>[] = [];
  const start = NOW - 3 * 60 * 60_000;
  const span = 3 * 60 * 60_000 - 1_000;
  let nextId = 0;
  const make = (
    kind: string,
    sequence: number,
    session: string,
    target: string,
    data: Readonly<Record<string, unknown>>,
    parentSession: string | null = null,
  ): void => {
    const id = `evt_${encodeBase32(nextId, 26)}`;
    nextId += 1;
    events.push({
      v: 1,
      id,
      ts: new Date(start + Math.floor((sequence / count) * span)).toISOString(),
      machine: 'laptop',
      session,
      parent_session: parentSession,
      harness: 'claude-code',
      kind,
      source: 'claude',
      target,
      data,
    });
  };

  for (let index = 0; index < SESSIONS.length; index += 1) {
    make('session.start', index, SESSIONS[index] ?? SESSIONS[0], '', {
      cwd: '/work/project',
      model: 'claude-opus-5-5',
    });
  }
  const initial = SESSIONS.length;
  for (let index = initial; index < count; index += 1) {
    const session = SESSIONS[index % SESSIONS.length] ?? SESSIONS[0];
    const step = index % 10;
    switch (step) {
      case 0:
        make('prompt', index, session, '', {
          prompt: `Run step ${index}`,
          prompt_id: `prompt_${Math.floor(index / 5)}`,
          origin: 'user',
        });
        break;
      case 1:
        make('model.request', index, session, '', gatewayModel(index));
        break;
      case 2:
        make('model.response', index, session, '', gatewayModel(index));
        break;
      case 3:
        make('tool.start', index, session, 'Bash', {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: `tool_${index}`,
          prompt_id: `prompt_${Math.floor(index / 5)}`,
        });
        break;
      case 4:
        make('tool.end', index, session, 'Bash', {
          tool: 'Bash',
          tool_use_id: `tool_${index}`,
          duration_ms: 1400,
          prompt_id: `prompt_${Math.floor(index / 5)}`,
        });
        break;
      case 5:
        make('tool.start', index, session, 'Read', {
          tool: 'Read',
          input: { file_path: '/work/project/main.go' },
          tool_use_id: `tool_${index}`,
          prompt_id: `prompt_${Math.floor(index / 5)}`,
        });
        break;
      case 6:
        make('tool.end', index, session, 'Read', {
          tool: 'Read',
          tool_use_id: `tool_${index}`,
          duration_ms: 90,
          prompt_id: `prompt_${Math.floor(index / 5)}`,
        });
        break;
      case 7:
        make('context', index, session, '', { tokens_used: 60_000, window: 200_000 });
        break;
      case 8:
        make('subagent.start', index, session, '', {
          agent_id: `agent_${Math.floor(index / 10)}`,
          agent_type: 'Explore',
        });
        break;
      default:
        make('turn.end', index, session, '', {
          last_assistant_message: 'done',
          prompt_id: `prompt_${Math.floor(index / 5)}`,
        });
        break;
    }
  }
  return events;
}

describe('replay performance', () => {
  it('replays 10,000 mixed events quickly and batches subscriber notifications', async () => {
    const raws = buildReplay(10_000);
    const store = new EventStore();
    let notifications = 0;
    store.subscribe(() => {
      notifications += 1;
      const events = store.getSnapshot();
      deriveFeed(events);
      selectSessions(events);
      deriveMapFromAggregates(store.getAggregateSnapshot(NOW), NOW);
    });

    const started = performance.now();
    for (const raw of raws) {
      store.add(raw);
      await Promise.resolve();
    }
    await new Promise<void>((resolve) => {
      setTimeout(resolve, 25);
    });
    const elapsed = performance.now() - started;

    expect(store.stats().invalid).toBe(0);
    expect(notifications).toBeGreaterThan(0);
    expect(notifications).toBeLessThan(64);
    expect(elapsed).toBeLessThan(2_000);
  });
  it('measures throttled catch-up replay against unthrottled rendering', async () => {
    const raws = buildReplay(10_000);
    const run = async (
      catchingUp: boolean,
    ): Promise<{ readonly elapsed: number; readonly notifications: number }> => {
      const store = new EventStore();
      let notifications = 0;
      store.subscribe(() => {
        notifications += 1;
        const events = store.getSnapshot();
        deriveFeed(events);
        selectSessions(events);
        deriveMapFromAggregates(store.getAggregateSnapshot(NOW), NOW);
      });
      if (catchingUp) {
        store.setCatchingUp(true);
        await Promise.resolve();
      }
      const started = performance.now();
      for (const raw of raws) {
        store.add(raw);
        await Promise.resolve();
      }
      if (catchingUp) {
        store.setCatchingUp(false);
      }
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 25);
      });
      const elapsed = performance.now() - started;
      expect(store.stats().invalid).toBe(0);
      expect(store.getSnapshot()).toHaveLength(5_000);
      return { elapsed, notifications };
    };

    const unthrottled = await run(false);
    const throttled = await run(true);
    // eslint-disable-next-line no-console -- report the measured replay cost
    console.info(
      `replay 10,000 events: unthrottled ${unthrottled.elapsed.toFixed(1)} ms ` +
        `(${unthrottled.notifications} notifications), catch-up throttled ` +
        `${throttled.elapsed.toFixed(1)} ms (${throttled.notifications} notifications)`,
    );
    expect(throttled.notifications).toBeLessThan(unthrottled.notifications);
  });
});
