import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { selectActiveSessions } from '../../state/selectors';
import { dataString, sessionEventData } from '../data';
import { EVENT_KINDS, type CrucibleEvent } from '../event';
import { parseEvent } from '../validate';
import { MockHub } from './mockHub';
import { approvalFields, isInternalSubagent, promptId } from './provisional';
import { SCENARIO_DURATION_MS } from './scenario';

const CS_PATTERN = /^cs_[0-9a-f]{16}$/;
const FORBIDDEN_TEXT = /@|sk-|https?:\/\//;
const CHILD_SESSION_ID = 'cc_00000000-0000-4000-8000-000000000001';
const LOOP_GAP_MS = 1500;
const ONE_LOOP_MS = 300 + SCENARIO_DURATION_MS;

const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
let approvalIndex = 0;

function approvalRequestRaw(approvalId: string | undefined): Readonly<Record<string, unknown>> {
  const index = approvalIndex;
  approvalIndex += 1;
  return {
    v: 1,
    id: `evt_01JD6R2V5Q8Z4N7K3M9X2B1C0${ID_CHARS[index % ID_CHARS.length] ?? '0'}`,
    ts: '2026-11-24T14:00:00.000Z',
    machine: 'laptop',
    session: 'cs_0123456789abcdef',
    parent_session: null,
    harness: 'claude-code',
    kind: 'approval.request',
    source: 'claude',
    target: 'github.push',
    data: {
      ...(approvalId === undefined ? {} : { approval_id: approvalId }),
      action: 'push-branch',
      rule: 'GitHub write actions',
      tool: 'github.push',
    },
  };
}

function sessionStartRaw(
  session: string,
  machine: string,
  ts = '2026-11-24T14:00:00.000Z',
): Readonly<Record<string, unknown>> {
  return {
    v: 1,
    id: 'evt_01JD6R2V5Q8Z4N7K3M9X2B1C0A',
    ts,
    machine,
    session,
    parent_session: null,
    harness: 'claude-code',
    kind: 'session.start',
    source: 'claude',
    target: '',
    data: { claude_session_id: session, cwd: '/work/example-project' },
  };
}

function sessionEndRaw(
  session: string,
  machine: string,
  ts = '2026-11-24T14:03:00.000Z',
): Readonly<Record<string, unknown>> {
  return {
    v: 1,
    id: 'evt_01JD6R2V5Q8Z4N7K3M9X2B1C0B',
    ts,
    machine,
    session,
    parent_session: null,
    harness: 'claude-code',
    kind: 'session.end',
    source: 'claude',
    target: '',
    data: { claude_session_id: session },
  };
}

function parsedEvents(raws: readonly unknown[]): readonly CrucibleEvent[] {
  const events: CrucibleEvent[] = [];
  for (const raw of raws) {
    const result = parseEvent(raw);
    if (result.ok) {
      events.push(result.event);
    }
  }
  return events;
}

describe('MockHub', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('keeps a scenario loop under 15 seconds', () => {
    expect(SCENARIO_DURATION_MS).toBeLessThan(15_000);
  });

  it('moves from connecting to live after 300 ms', () => {
    const hub = new MockHub({ loop: false });
    expect(hub.status()).toBe('connecting');

    vi.advanceTimersByTime(299);
    expect(hub.status()).toBe('connecting');

    vi.advanceTimersByTime(1);
    expect(hub.status()).toBe('live');

    hub.close();
  });

  it('never reports catching up', () => {
    const hub = new MockHub({ loop: false });
    const seen: boolean[] = [];
    const unsubscribe = hub.onCatchingUp((catching) => {
      seen.push(catching);
    });

    expect(hub.catchingUp()).toBe(false);
    vi.advanceTimersByTime(5_000);
    expect(hub.catchingUp()).toBe(false);
    expect(seen).toEqual([]);

    unsubscribe();
    hub.close();
  });

  it('emits at least one event of every kind in one scenario loop', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(ONE_LOOP_MS);

    expect(raws.length).toBeGreaterThan(0);
    const events = parsedEvents(raws);
    expect(events).toHaveLength(raws.length);

    const kinds = new Set(events.map((event) => event.kind));
    for (const kind of EVENT_KINDS) {
      expect(kinds.has(kind), kind).toBe(true);
    }

    hub.close();
  });

  it('emits steady metrics for the client, hub and both sparks', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(300 + 2500);
    hub.close();

    const metrics = parsedEvents(raws).filter((event) => event.kind === 'metric');
    const hosts = new Set(
      metrics
        .map((event) => dataString(event, 'host'))
        .filter((host): host is string => host !== undefined),
    );
    expect([...hosts].sort()).toEqual(['hub', 'laptop', 'spark-01', 'spark-02']);

    const namesFor = (host: string): readonly string[] => {
      const names = new Set<string>();
      for (const event of metrics) {
        if (dataString(event, 'host') !== host) {
          continue;
        }
        const name = dataString(event, 'name');
        if (name !== undefined) {
          names.add(name);
        }
      }
      return [...names].sort();
    };

    expect(namesFor('laptop')).toEqual([
      'cpu_percent',
      'gpu_percent',
      'memory_gb',
      'power_w',
      'temperature_c',
    ]);
    expect(namesFor('hub')).toEqual(['cpu_percent', 'disk_gb', 'memory_gb']);
    expect(namesFor('spark-01')).toEqual([
      'cpu_percent',
      'gpu_percent',
      'memory_gb',
      'power_w',
      'temperature_c',
    ]);
    expect(namesFor('spark-02')).toEqual([
      'cpu_percent',
      'gpu_percent',
      'memory_gb',
      'power_w',
      'temperature_c',
    ]);

    const laptopCpu = metrics.filter(
      (event) =>
        dataString(event, 'host') === 'laptop' && dataString(event, 'name') === 'cpu_percent',
    );
    expect(laptopCpu.length).toBeGreaterThanOrEqual(3);
  });

  it('produces the same sequence for the same seed and clock', () => {
    const run = (seed: number): readonly string[] => {
      vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));
      const hub = new MockHub({ seed, loop: false });
      const raws: unknown[] = [];
      hub.subscribe((raw) => {
        raws.push(raw);
      });
      vi.advanceTimersByTime(ONE_LOOP_MS);
      hub.close();
      return raws.map((raw) => JSON.stringify(raw));
    };

    expect(run(1)).toEqual(run(1));
  });

  it('produces different ids for different seeds', () => {
    const idsFor = (seed: number): readonly string[] => {
      vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));
      const hub = new MockHub({ seed, loop: false });
      const raws: unknown[] = [];
      hub.subscribe((raw) => {
        raws.push(raw);
      });
      vi.advanceTimersByTime(400);
      hub.close();
      return parsedEvents(raws).map((event) => event.id);
    };

    const first = idsFor(1);
    const second = idsFor(2);
    expect(first.length).toBeGreaterThan(0);
    expect(second.length).toBeGreaterThan(0);
    expect(first).not.toEqual(second);
  });

  it('uses fresh ids and a new cs_ session on the second loop', () => {
    const hub = new MockHub({ seed: 7, loop: true });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(300 + 2 * SCENARIO_DURATION_MS + LOOP_GAP_MS);

    const events = parsedEvents(raws);
    expect(events).toHaveLength(raws.length);

    const ids = events.map((event) => event.id);
    expect(new Set(ids).size).toBe(ids.length);

    const sessions = new Set(
      events
        .map((event) => event.session)
        .filter((session): session is string => session !== null && CS_PATTERN.test(session)),
    );
    expect(sessions.size).toBeGreaterThanOrEqual(2);

    let previous = Number.NEGATIVE_INFINITY;
    for (const event of events) {
      const timestamp = Date.parse(event.ts);
      expect(Number.isFinite(timestamp)).toBe(true);
      expect(timestamp).toBeGreaterThanOrEqual(previous);
      previous = timestamp;
    }

    hub.close();
  });

  it('reuses no tool_use_id or approval_id across two loops', () => {
    const hub = new MockHub({ seed: 7, loop: true });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(300 + 2 * SCENARIO_DURATION_MS + LOOP_GAP_MS);
    hub.close();

    const events = parsedEvents(raws);
    const toolUseIds = events
      .filter((event) => event.kind === 'tool.start')
      .map((event) => dataString(event, 'tool_use_id'))
      .filter((id): id is string => id !== undefined);
    expect(toolUseIds.length).toBeGreaterThan(0);
    expect(new Set(toolUseIds).size).toBe(toolUseIds.length);

    const approvalIds = events
      .filter((event) => event.kind === 'approval.request')
      .map((event) => dataString(event, 'approval_id'))
      .filter((id): id is string => id !== undefined);
    expect(approvalIds.length).toBeGreaterThan(0);
    expect(new Set(approvalIds).size).toBe(approvalIds.length);
  });

  it('carries a prompt_id on every turn event', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(ONE_LOOP_MS);
    hub.close();

    const events = parsedEvents(raws);
    expect(events).toHaveLength(raws.length);

    for (const event of events) {
      if (event.kind === 'session.start' || event.kind === 'metric' || event.kind === 'gap') {
        expect(promptId(event)).toBeUndefined();
        continue;
      }
      expect(promptId(event)).toBeTypeOf('string');
    }
  });

  it('emits model events with the gateway fields', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(ONE_LOOP_MS);
    hub.close();

    const modelEvents = parsedEvents(raws).filter(
      (event) => event.kind === 'model.request' || event.kind === 'model.response',
    );
    expect(modelEvents.length).toBeGreaterThan(0);
    for (const event of modelEvents) {
      expect(event.data.provider).toBe('anthropic');
      expect(event.data.model_family).toBe('opus');
      expect(event.data.class).toBe('turn');
      expect(typeof event.data.context_tokens).toBe('number');
      expect(typeof event.data.context_window).toBe('number');
      expect(typeof event.data.ttft_ms).toBe('number');
      expect(typeof event.data.tokens_per_s).toBe('number');
    }
  });

  it('starts the child session without a model', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(ONE_LOOP_MS);
    hub.close();

    const events = parsedEvents(raws);
    const childStart = events.find(
      (event) => event.kind === 'session.start' && event.session === CHILD_SESSION_ID,
    );
    expect(childStart).toBeDefined();
    if (childStart !== undefined) {
      expect(sessionEventData(childStart).model).toBeUndefined();
    }
  });

  it('emits an internal subagent.end', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(ONE_LOOP_MS);
    hub.close();

    const events = parsedEvents(raws);
    expect(events.some((event) => isInternalSubagent(event))).toBe(true);
  });

  it('ends every session after three loops and keeps at most two active', () => {
    const hub = new MockHub({ seed: 5, loop: true });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(300 + 3 * SCENARIO_DURATION_MS + 2 * LOOP_GAP_MS);
    hub.close();

    const events = parsedEvents(raws);
    expect(events).toHaveLength(raws.length);
    expect(selectActiveSessions(events)).toHaveLength(0);

    let maxActive = 0;
    for (let index = 0; index < events.length; index += 1) {
      const active = selectActiveSessions(events.slice(0, index + 1)).length;
      if (active > maxActive) {
        maxActive = active;
      }
    }
    expect(maxActive).toBeLessThanOrEqual(2);
  });

  it('never emits an email, token prefix or URL', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(ONE_LOOP_MS);

    const serialized = JSON.stringify(raws);
    expect(serialized).not.toMatch(FORBIDDEN_TEXT);

    hub.close();
  });

  it('stops delivery after unsubscribe', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    const unsubscribe = hub.subscribe((raw) => {
      raws.push(raw);
    });

    vi.advanceTimersByTime(400);
    const delivered = raws.length;
    expect(delivered).toBeGreaterThan(0);

    unsubscribe();
    vi.advanceTimersByTime(3000);
    expect(raws.length).toBe(delivered);

    hub.close();
  });

  it('delivers injected raw values immediately', () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    const injected = { not: 'a valid event' };
    hub.inject(injected);
    expect(raws).toEqual([injected]);

    hub.close();
  });

  it('decides a held request by emitting a matching decision', async () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    hub.inject(approvalRequestRaw('a1'));
    await expect(hub.decide('a1', 'approve')).resolves.toBeUndefined();

    const decisions = parsedEvents(raws).filter((event) => event.kind === 'approval.decision');
    expect(decisions).toHaveLength(1);
    const decision = decisions[0];
    expect(decision).toBeDefined();
    if (decision === undefined) {
      hub.close();
      return;
    }
    expect(approvalFields(decision)).toEqual({
      approval_id: 'a1',
      action: 'push-branch',
      rule: 'GitHub write actions',
      tool: 'github.push',
      decision: 'approved',
      decided_by: 'you',
    });
    expect(decision.session).toBe('cs_0123456789abcdef');
    expect(decision.machine).toBe('laptop');

    hub.close();
  });

  it('emits a denied decision', async () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    hub.inject(approvalRequestRaw('a2'));
    await hub.decide('a2', 'deny');

    const decision = parsedEvents(raws).find((event) => event.kind === 'approval.decision');
    expect(decision).toBeDefined();
    if (decision !== undefined) {
      expect(approvalFields(decision).decision).toBe('denied');
    }

    hub.close();
  });

  it('does not emit a second decision for an already decided request', async () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    hub.inject(approvalRequestRaw('a3'));
    await hub.decide('a3', 'approve');
    await hub.decide('a3', 'deny');

    const decisions = parsedEvents(raws).filter((event) => event.kind === 'approval.decision');
    expect(decisions).toHaveLength(1);
    const decision = decisions[0];
    expect(decision).toBeDefined();
    if (decision !== undefined) {
      expect(approvalFields(decision).decision).toBe('approved');
    }

    hub.close();
  });

  it('uses the request event id when the request has no approval_id', async () => {
    const hub = new MockHub({ loop: false });
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    const request = approvalRequestRaw(undefined);
    const requestId = String(request.id);
    hub.inject(request);
    await hub.decide(requestId, 'approve');

    const decision = parsedEvents(raws).find((event) => event.kind === 'approval.decision');
    expect(decision).toBeDefined();
    if (decision !== undefined) {
      expect(approvalFields(decision).approval_id).toBe(requestId);
    }

    hub.close();
  });

  it('rejects an unknown approval request id', async () => {
    const hub = new MockHub({ loop: false });

    await expect(hub.decide('missing', 'approve')).rejects.toThrow(
      /No approval request with id "missing"/,
    );

    hub.close();
  });

  it('clears every timer and goes offline on close', () => {
    const hub = new MockHub();
    vi.advanceTimersByTime(400);
    expect(hub.status()).toBe('live');

    hub.close();
    expect(hub.status()).toBe('offline');
    expect(vi.getTimerCount()).toBe(0);
  });

  it('notifies status listeners', () => {
    const hub = new MockHub({ loop: false });
    const statuses: string[] = [];
    const unsubscribe = hub.onStatus((status) => {
      statuses.push(status);
    });

    vi.advanceTimersByTime(300);
    expect(statuses).toEqual(['live']);

    unsubscribe();
    hub.close();
  });
});

describe('MockHub auth and pairing', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-11T14:00:00.000Z'));
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('starts signed in as admin', async () => {
    const hub = new MockHub({ loop: false });

    expect(hub.authRequired()).toBe(false);
    await expect(hub.me()).resolves.toEqual({ username: 'admin' });

    hub.close();
  });

  it('signs out locally and reports the change', async () => {
    const hub = new MockHub({ loop: false });
    const changes: boolean[] = [];
    hub.onAuthRequired((required) => {
      changes.push(required);
    });

    await hub.logout();

    expect(hub.authRequired()).toBe(true);
    expect(changes).toEqual([true]);
    await expect(hub.me()).rejects.toMatchObject({
      failure: { kind: 'unauthorized' },
    });

    hub.close();
  });

  it('reports the attempts left and locks after five failures', async () => {
    const hub = new MockHub({ loop: false });

    for (const attemptsLeft of [4, 3, 2, 1]) {
      await expect(hub.login('admin', 'wrong')).rejects.toMatchObject({
        failure: { kind: 'invalid', attemptsLeft },
      });
    }

    await expect(hub.login('admin', 'wrong')).rejects.toMatchObject({
      failure: { kind: 'locked', retryAfterSeconds: 300 },
    });
    await expect(hub.login('admin', 'crucible-demo')).rejects.toMatchObject({
      failure: { kind: 'locked', retryAfterSeconds: 300 },
    });

    vi.advanceTimersByTime(60_000);
    await expect(hub.login('admin', 'crucible-demo')).rejects.toMatchObject({
      failure: { kind: 'locked', retryAfterSeconds: 240 },
    });

    vi.advanceTimersByTime(4 * 60_000);
    await expect(hub.login('admin', 'crucible-demo')).resolves.toBeUndefined();
    expect(hub.authRequired()).toBe(false);
    await expect(hub.me()).resolves.toEqual({ username: 'admin' });

    hub.close();
  });

  it('signs in again after signing out', async () => {
    const hub = new MockHub({ loop: false });

    await hub.logout();
    expect(hub.authRequired()).toBe(true);

    await hub.login('admin', 'crucible-demo');
    expect(hub.authRequired()).toBe(false);

    hub.close();
  });

  it('lists two pending requests oldest first', async () => {
    const hub = new MockHub({ loop: false });

    const requests = await hub.pairRequests();
    expect(requests.map((request) => request.code)).toEqual(['KQ7-M4X', 'HX2-9TB']);
    expect(requests[0]?.name).toBe('workstation');

    hub.close();
  });

  it('approves a request and adds the machine', async () => {
    const hub = new MockHub({ loop: false });

    await hub.approvePair('KQ7-M4X');

    expect((await hub.pairRequests()).map((request) => request.code)).toEqual(['HX2-9TB']);
    const machines = await hub.machines();
    const workstation = machines.find((machine) => machine.name === 'workstation');
    expect(workstation).toBeDefined();
    expect(workstation?.revoked).toBe(false);
    expect(workstation?.internal).toBe(false);

    hub.close();
  });

  it('approves under another name and rejects a taken name', async () => {
    const hub = new MockHub({ loop: false });

    await expect(hub.approvePair('KQ7-M4X', 'laptop')).rejects.toMatchObject({
      failure: { kind: 'name_taken' },
    });
    await expect(hub.approvePair('KQ7-M4X', 'workstation-2')).resolves.toBeUndefined();

    const machines = await hub.machines();
    expect(machines.some((machine) => machine.name === 'workstation-2')).toBe(true);

    hub.close();
  });

  it('drops expired requests from the pending list', async () => {
    const hub = new MockHub({ loop: false });

    vi.advanceTimersByTime(289_000);

    expect((await hub.pairRequests()).map((request) => request.code)).toEqual(['HX2-9TB']);
    await expect(hub.approvePair('KQ7-M4X')).rejects.toMatchObject({
      failure: { kind: 'not_found' },
    });

    hub.close();
  });

  it('denies a request and reports missing requests', async () => {
    const hub = new MockHub({ loop: false });

    await hub.denyPair('KQ7-M4X');
    expect((await hub.pairRequests()).map((request) => request.code)).toEqual(['HX2-9TB']);
    await expect(hub.denyPair('missing')).rejects.toMatchObject({
      failure: { kind: 'not_found' },
    });

    hub.close();
  });

  it('lists hosted terminal sessions with their machine permission', async () => {
    const hub = new MockHub({ loop: false });
    hub.inject(sessionStartRaw('cs_0123456789abcdef', 'laptop'));

    expect(await hub.terminals()).toEqual([
      {
        machine: 'laptop',
        session: 'cs_0123456789abcdef',
        name: 'example-project · 0123',
        harness: 'claude-code',
        cwd: '/work/example-project',
        startedAt: '2026-11-24T14:00:00.000Z',
        views: 0,
        allowed: true,
      },
    ]);

    hub.inject(sessionStartRaw('cs_bbbbbbbbbbbbbbbb', 'spark-02'));
    const spark = (await hub.terminals()).find((info) => info.session === 'cs_bbbbbbbbbbbbbbbb');
    expect(spark?.allowed).toBe(false);

    hub.inject(sessionEndRaw('cs_0123456789abcdef', 'laptop'));
    expect((await hub.terminals()).map((info) => info.session)).toEqual(['cs_bbbbbbbbbbbbbbbb']);

    hub.close();
  });

  it('turns terminal access on and off, and denies it to internal machines', async () => {
    const hub = new MockHub({ loop: false });
    hub.inject(sessionStartRaw('cs_0123456789abcdef', 'spark-02'));

    await hub.setMachineTerminalAllowed('spark-02', true);
    expect((await hub.terminals())[0]?.allowed).toBe(true);

    await hub.setMachineTerminalAllowed('spark-02', false);
    expect((await hub.terminals())[0]?.allowed).toBe(false);

    await expect(hub.setMachineTerminalAllowed('hub', false)).rejects.toMatchObject({
      failure: { kind: 'conflict' },
    });
    await expect(hub.setMachineTerminalAllowed('missing', true)).rejects.toMatchObject({
      failure: { kind: 'not_found' },
    });

    hub.close();
  });

  it('closes open terminal views when access is denied', async () => {
    const hub = new MockHub({ loop: false });
    hub.inject(sessionStartRaw('cs_0123456789abcdef', 'laptop'));
    const channel = hub.terminal('cs_0123456789abcdef');
    vi.advanceTimersByTime(0);
    expect(channel.state()).toBe('open');

    await hub.setMachineTerminalAllowed('laptop', false);

    expect(channel.state()).toBe('closed');
    expect((await hub.terminals())[0]?.allowed).toBe(false);

    hub.close();
  });

  it('revokes a machine but not an internal one', async () => {
    const hub = new MockHub({ loop: false });

    await hub.revokeMachine('spark-01');
    const spark = (await hub.machines()).find((machine) => machine.name === 'spark-01');
    expect(spark?.revoked).toBe(true);

    await expect(hub.revokeMachine('hub')).rejects.toMatchObject({
      failure: { kind: 'conflict' },
    });
    await expect(hub.revokeMachine('missing')).rejects.toMatchObject({
      failure: { kind: 'not_found' },
    });

    hub.close();
  });

  it('removes a revoked machine by id but refuses live, internal and unknown ones', async () => {
    const hub = new MockHub({ loop: false });
    const before = await hub.machines();
    const oldDesktop = before.find((machine) => machine.name === 'old-desktop');
    const laptop = before.find((machine) => machine.name === 'laptop');
    const internal = before.find((machine) => machine.name === 'hub');
    expect(oldDesktop).toBeDefined();
    expect(laptop).toBeDefined();
    expect(internal).toBeDefined();
    if (
      oldDesktop === undefined ||
      laptop === undefined ||
      internal === undefined ||
      oldDesktop.id === undefined ||
      laptop.id === undefined ||
      internal.id === undefined
    ) {
      hub.close();
      return;
    }

    await expect(hub.removeMachine(laptop.id)).rejects.toMatchObject({
      failure: { kind: 'conflict' },
    });
    await expect(hub.removeMachine(internal.id)).rejects.toMatchObject({
      failure: { kind: 'forbidden' },
    });
    await expect(hub.removeMachine(999)).rejects.toMatchObject({
      failure: { kind: 'not_found' },
    });
    await expect(hub.removeMachine(oldDesktop.id)).resolves.toBeUndefined();

    expect((await hub.machines()).some((machine) => machine.id === oldDesktop.id)).toBe(false);

    hub.close();
  });
});
