import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { HubStatus } from '../client';
import { StreamHub, type HubSocket, type StreamHubOptions } from './streamHub';

type Listener = (event: Event) => void;

class FakeSocket implements HubSocket {
  static instances: FakeSocket[] = [];

  readonly url: string;
  readonly closeCalls: { code: number | undefined; reason: string | undefined }[] = [];
  private readonly listeners = new Map<string, Set<Listener>>();

  constructor(url: string) {
    this.url = url;
    FakeSocket.instances.push(this);
  }

  close(code?: number, reason?: string): void {
    this.closeCalls.push({ code, reason });
  }

  addEventListener(type: string, listener: Listener): void {
    let listeners = this.listeners.get(type);
    if (listeners === undefined) {
      listeners = new Set<Listener>();
      this.listeners.set(type, listeners);
    }
    listeners.add(listener);
  }

  removeEventListener(type: string, listener: Listener): void {
    this.listeners.get(type)?.delete(listener);
  }

  listenerCount(): number {
    let total = 0;
    for (const listeners of this.listeners.values()) {
      total += listeners.size;
    }
    return total;
  }

  open(): void {
    this.emit('open', new Event('open'));
  }

  message(data: unknown): void {
    this.emit('message', { data } as MessageEvent);
  }

  serverClose(code: number, reason = ''): void {
    this.emit('close', { code, reason } as CloseEvent);
  }

  private emit(type: string, event: Event): void {
    for (const listener of [...(this.listeners.get(type) ?? [])]) {
      listener(event);
    }
  }
}

function socketAt(index: number): FakeSocket {
  const socket = FakeSocket.instances[index];
  if (socket === undefined) {
    throw new Error(`no socket at index ${index}`);
  }
  return socket;
}

function createHub(overrides: Partial<StreamHubOptions> = {}): StreamHub {
  FakeSocket.instances = [];
  return new StreamHub({
    WebSocket: FakeSocket,
    location: { protocol: 'http:', host: 'hub.example:5173' },
    random: () => 0.5,
    ...overrides,
  });
}

interface FetchCall {
  readonly url: string;
  readonly init: RequestInit | undefined;
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function emptyResponse(status = 204): Response {
  return new Response(null, { status });
}

function requestUrl(input: RequestInfo | URL): string {
  if (typeof input === 'string') {
    return input;
  }
  return input instanceof URL ? input.href : input.url;
}

function recordingFetch(response: Response, calls: FetchCall[]): typeof fetch {
  return (input, init) => {
    calls.push({ url: requestUrl(input), init });
    return Promise.resolve(response);
  };
}

function requestBody(call: FetchCall | undefined): unknown {
  const body = call?.init?.body;
  return typeof body === 'string' ? (JSON.parse(body) as unknown) : null;
}

describe('StreamHub', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('connects to the same-origin stream with after=0', () => {
    const hub = createHub();

    expect(hub.status()).toBe('connecting');
    expect(FakeSocket.instances).toHaveLength(1);
    expect(socketAt(0).url).toBe('ws://hub.example:5173/v1/stream?after=0');

    hub.close();
  });

  it('uses wss when the page is served over https', () => {
    const hub = createHub({ location: { protocol: 'https:', host: 'hub.example' } });

    expect(socketAt(0).url).toBe('wss://hub.example/v1/stream?after=0');

    hub.close();
  });

  it('reports connecting, live, offline and live again, without duplicates', () => {
    const hub = createHub();
    const statuses: HubStatus[] = [];
    hub.onStatus((status) => {
      statuses.push(status);
    });

    socketAt(0).open();
    expect(hub.status()).toBe('live');
    expect(statuses).toEqual(['live']);

    // A second open on the same socket is not a status change.
    socketAt(0).open();
    expect(statuses).toEqual(['live']);

    socketAt(0).serverClose(1011);
    expect(hub.status()).toBe('offline');

    vi.advanceTimersByTime(250);
    expect(statuses).toEqual(['live', 'offline']);

    socketAt(1).open();
    expect(statuses).toEqual(['live', 'offline', 'live']);

    hub.close();
  });

  it('is catching up from open until two seconds pass without frames', () => {
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));
    const hub = createHub();
    const states: boolean[] = [];
    hub.onCatchingUp((catching) => {
      states.push(catching);
    });

    expect(hub.catchingUp()).toBe(false);

    socketAt(0).open();
    expect(hub.catchingUp()).toBe(true);
    expect(states).toEqual([true]);

    vi.advanceTimersByTime(1999);
    expect(hub.catchingUp()).toBe(true);

    vi.advanceTimersByTime(1);
    expect(hub.catchingUp()).toBe(false);
    expect(states).toEqual([true, false]);

    hub.close();
  });

  it('stops catching up when a frame is within five seconds of now', () => {
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));
    const hub = createHub();
    socketAt(0).open();

    socketAt(0).message(
      JSON.stringify({
        seq: 1,
        event: { id: 'recent', ts: new Date(Date.now() - 4_000).toISOString() },
      }),
    );

    expect(hub.catchingUp()).toBe(false);

    hub.close();
  });

  it('stays catching up while old frames arrive and restarts on reconnect', () => {
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));
    const hub = createHub();
    socketAt(0).open();

    socketAt(0).message(
      JSON.stringify({
        seq: 1,
        event: { id: 'old', ts: new Date(Date.now() - 60_000).toISOString() },
      }),
    );
    expect(hub.catchingUp()).toBe(true);

    vi.advanceTimersByTime(1999);
    expect(hub.catchingUp()).toBe(true);

    socketAt(0).message(
      JSON.stringify({
        seq: 2,
        event: { id: 'old-again', ts: new Date(Date.now() - 50_000).toISOString() },
      }),
    );
    vi.advanceTimersByTime(1999);
    expect(hub.catchingUp()).toBe(true);

    vi.advanceTimersByTime(1);
    expect(hub.catchingUp()).toBe(false);

    socketAt(0).serverClose(1011);
    vi.advanceTimersByTime(250);
    socketAt(1).open();
    expect(hub.catchingUp()).toBe(true);

    hub.close();
    expect(hub.catchingUp()).toBe(false);
  });

  it('delivers events in stream order', () => {
    const hub = createHub();
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    const socket = socketAt(0);
    socket.open();
    socket.message(JSON.stringify({ seq: 1, event: { id: 'one' } }));
    socket.message(JSON.stringify({ seq: 2, event: { id: 'two' } }));

    expect(raws).toEqual([{ id: 'one' }, { id: 'two' }]);
    expect(hub.droppedFrames()).toBe(0);

    hub.close();
  });

  it('resumes with after=<last seq> and drops duplicates', () => {
    const hub = createHub();
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    const first = socketAt(0);
    first.open();
    first.message(JSON.stringify({ seq: 1, event: { id: 'one' } }));
    first.message(JSON.stringify({ seq: 2, event: { id: 'two' } }));
    first.serverClose(1011);

    expect(hub.status()).toBe('offline');
    vi.advanceTimersByTime(249);
    expect(FakeSocket.instances).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(FakeSocket.instances).toHaveLength(2);
    expect(socketAt(1).url).toBe('ws://hub.example:5173/v1/stream?after=2');

    socketAt(1).open();
    socketAt(1).message(JSON.stringify({ seq: 2, event: { id: 'duplicate' } }));
    socketAt(1).message(JSON.stringify({ seq: 1, event: { id: 'older' } }));
    socketAt(1).message(JSON.stringify({ seq: 3, event: { id: 'three' } }));

    expect(raws).toEqual([{ id: 'one' }, { id: 'two' }, { id: 'three' }]);
    expect(hub.droppedFrames()).toBe(2);

    hub.close();
  });

  it('backs off 250, 500, 1000, 2000, 4000 and then 5000 ms', () => {
    const hub = createHub();
    const delays = [250, 500, 1000, 2000, 4000, 5000, 5000];
    let count = 1;

    for (const delay of delays) {
      socketAt(count - 1).serverClose(1011);
      vi.advanceTimersByTime(delay - 1);
      expect(FakeSocket.instances).toHaveLength(count);
      vi.advanceTimersByTime(1);
      expect(FakeSocket.instances).toHaveLength(count + 1);
      count += 1;
    }

    hub.close();
  });

  it('applies ±20% jitter to the backoff', () => {
    const low = createHub({ random: () => 0 });
    socketAt(0).serverClose(1011);
    vi.advanceTimersByTime(199);
    expect(FakeSocket.instances).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(FakeSocket.instances).toHaveLength(2);
    low.close();

    const high = createHub({ random: () => 1 });
    socketAt(0).serverClose(1011);
    vi.advanceTimersByTime(299);
    expect(FakeSocket.instances).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(FakeSocket.instances).toHaveLength(2);
    high.close();
  });

  it('resets the backoff after ten seconds open', () => {
    const hub = createHub();

    socketAt(0).serverClose(1011);
    vi.advanceTimersByTime(250);
    socketAt(1).serverClose(1011);
    vi.advanceTimersByTime(500);
    expect(FakeSocket.instances).toHaveLength(3);

    socketAt(2).open();
    vi.advanceTimersByTime(10_000);
    socketAt(2).serverClose(1011);

    // Backoff is back to its initial 250 ms.
    vi.advanceTimersByTime(249);
    expect(FakeSocket.instances).toHaveLength(3);
    vi.advanceTimersByTime(1);
    expect(FakeSocket.instances).toHaveLength(4);

    hub.close();
  });

  it('does not reset the backoff before ten seconds open', () => {
    const hub = createHub();

    socketAt(0).serverClose(1011);
    vi.advanceTimersByTime(250);
    socketAt(1).serverClose(1011);
    vi.advanceTimersByTime(500);
    expect(FakeSocket.instances).toHaveLength(3);

    socketAt(2).open();
    vi.advanceTimersByTime(9_999);
    socketAt(2).serverClose(1011);

    // The backoff had reached 1000 ms and must still be 1000 ms.
    vi.advanceTimersByTime(999);
    expect(FakeSocket.instances).toHaveLength(3);
    vi.advanceTimersByTime(1);
    expect(FakeSocket.instances).toHaveLength(4);

    hub.close();
  });

  it('reconnects immediately once on "too slow", then follows the backoff', () => {
    const hub = createHub();

    socketAt(0).open();
    socketAt(0).serverClose(1013, 'too slow');
    expect(FakeSocket.instances).toHaveLength(2);
    expect(hub.status()).toBe('offline');

    socketAt(1).serverClose(1013, 'too slow');
    expect(FakeSocket.instances).toHaveLength(2);
    vi.advanceTimersByTime(249);
    expect(FakeSocket.instances).toHaveLength(2);
    vi.advanceTimersByTime(1);
    expect(FakeSocket.instances).toHaveLength(3);

    hub.close();
  });

  it('drops malformed frames and never delivers them', () => {
    const hub = createHub();
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    const socket = socketAt(0);
    socket.open();

    const frames = [
      'not json',
      JSON.stringify({ event: { id: 'missing-seq' } }),
      JSON.stringify({ seq: '1', event: { id: 'string-seq' } }),
      JSON.stringify({ seq: 1.5, event: { id: 'float-seq' } }),
      JSON.stringify({ seq: 0, event: { id: 'zero-seq' } }),
      JSON.stringify({ seq: -1, event: { id: 'negative-seq' } }),
      JSON.stringify({ seq: 1 }),
      JSON.stringify([1, { id: 'array' }]),
      JSON.stringify(null),
    ];

    for (const frame of frames) {
      socket.message(frame);
    }
    socket.message(new ArrayBuffer(8));

    expect(raws).toEqual([]);
    expect(hub.droppedFrames()).toBe(frames.length + 1);

    hub.close();
  });

  it('drops a frame whose seq is not greater than the cursor', () => {
    const hub = createHub();
    const raws: unknown[] = [];
    hub.subscribe((raw) => {
      raws.push(raw);
    });

    const socket = socketAt(0);
    socket.open();
    socket.message(JSON.stringify({ seq: 5, event: { id: 'five' } }));
    socket.message(JSON.stringify({ seq: 5, event: { id: 'again' } }));
    socket.message(JSON.stringify({ seq: 4, event: { id: 'four' } }));
    socket.message(JSON.stringify({ seq: 6, event: { id: 'six' } }));

    expect(raws).toEqual([{ id: 'five' }, { id: 'six' }]);
    expect(hub.droppedFrames()).toBe(2);

    hub.close();
  });

  it('close() closes with 1000, removes listeners and stops reconnecting', () => {
    const hub = createHub();
    const socket = socketAt(0);
    socket.open();

    hub.close();

    expect(hub.status()).toBe('offline');
    expect(socket.closeCalls).toEqual([{ code: 1000, reason: undefined }]);
    expect(socket.listenerCount()).toBe(0);

    vi.advanceTimersByTime(60_000);
    expect(FakeSocket.instances).toHaveLength(1);

    // Idempotent.
    hub.close();
    expect(socket.closeCalls).toHaveLength(1);
  });

  it('close() cancels a pending reconnect', () => {
    const hub = createHub();
    socketAt(0).serverClose(1011);

    hub.close();
    vi.advanceTimersByTime(60_000);

    expect(FakeSocket.instances).toHaveLength(1);
  });

  it('returns an already closed terminal channel', () => {
    const hub = createHub();
    const channel = hub.terminal('cs_0123456789abcdef');
    const seen: (string | Uint8Array)[] = [];

    expect(channel.session).toBe('cs_0123456789abcdef');
    expect(channel.state()).toBe('closed');
    expect(channel.views()).toBe(0);

    const offOutput = channel.onOutput((data) => {
      seen.push(data);
    });
    const offState = channel.onState(() => {
      seen.push('state');
    });
    const offExit = channel.onExit(() => {
      seen.push('exit');
    });
    const offViews = channel.onViews(() => {
      seen.push('views');
    });

    channel.write('hello');
    channel.resize(80, 24);
    channel.close();
    offOutput();
    offState();
    offExit();
    offViews();

    expect(seen).toEqual([]);
    expect(channel.state()).toBe('closed');

    hub.close();
  });

  it('rejects decisions until the hub has an approvals endpoint', async () => {
    const hub = createHub();

    await expect(hub.decide('a1', 'approve')).rejects.toThrow(
      "Can't send decisions yet: the hub doesn't support approvals",
    );
    await expect(hub.decide('a1', 'deny')).rejects.toThrow(
      "Can't send decisions yet: the hub doesn't support approvals",
    );

    hub.close();
  });

  it('reconnect() connects immediately when offline', () => {
    const hub = createHub();

    socketAt(0).serverClose(1011);
    expect(hub.status()).toBe('offline');
    expect(FakeSocket.instances).toHaveLength(1);

    hub.reconnect();

    expect(FakeSocket.instances).toHaveLength(2);
    expect(socketAt(1).url).toBe('ws://hub.example:5173/v1/stream?after=0');

    hub.close();
  });

  it('reconnect() is a no-op while live or connecting', () => {
    const connecting = createHub();
    connecting.reconnect();
    expect(FakeSocket.instances).toHaveLength(1);
    connecting.close();

    const live = createHub();
    socketAt(0).open();
    live.reconnect();
    expect(FakeSocket.instances).toHaveLength(1);
    live.close();
  });

  it('recent() is empty until the hub has a recent-events endpoint', async () => {
    const hub = createHub();

    await expect(hub.recent(10)).resolves.toEqual([]);

    hub.close();
  });

  it('never writes to the console', () => {
    const methods = ['log', 'info', 'warn', 'error', 'debug'] as const;
    const spies = methods.map((method) => vi.spyOn(console, method));

    const hub = createHub();
    const socket = socketAt(0);
    socket.open();
    socket.message('{');
    socket.message(JSON.stringify({ seq: 1, event: {} }));
    socket.serverClose(1013, 'too slow');
    socketAt(1).serverClose(1011);
    vi.advanceTimersByTime(250);
    hub.close();

    for (const spy of spies) {
      expect(spy).not.toHaveBeenCalled();
    }
  });
});

describe('StreamHub auth and admin', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('me() reports the signed-in user', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({
      fetch: recordingFetch(jsonResponse({ username: 'admin' }), calls),
    });

    await expect(hub.me()).resolves.toEqual({ username: 'admin' });
    expect(calls[0]?.url).toBe('/v1/auth/me');
    expect(calls[0]?.init?.credentials).toBe('same-origin');
    expect(hub.authRequired()).toBe(false);

    hub.close();
  });

  it('a 401 on me() flips authRequired, closes the stream and stops reconnecting', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({
      fetch: recordingFetch(jsonResponse({ error: 'unauthorized' }, 401), calls),
    });
    const socket = socketAt(0);
    socket.open();
    const states: boolean[] = [];
    hub.onAuthRequired((required) => {
      states.push(required);
    });

    await expect(hub.me()).rejects.toMatchObject({
      failure: { kind: 'unauthorized' },
    });
    expect(hub.authRequired()).toBe(true);
    expect(states).toEqual([true]);
    expect(hub.status()).toBe('offline');
    expect(socket.closeCalls).toEqual([{ code: 1000, reason: undefined }]);

    vi.advanceTimersByTime(60_000);
    expect(FakeSocket.instances).toHaveLength(1);

    hub.close();
  });

  it('login() posts the credentials once, with credentials same-origin', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({ fetch: recordingFetch(emptyResponse(204), calls) });

    await hub.login('admin', 'crucible-demo', true);

    expect(calls).toHaveLength(1);
    expect(calls[0]?.url).toBe('/v1/auth/login');
    expect(calls[0]?.init?.method).toBe('POST');
    expect(calls[0]?.init?.credentials).toBe('same-origin');
    expect(requestBody(calls[0])).toEqual({
      username: 'admin',
      password: 'crucible-demo',
      remember: true,
    });
    expect(hub.authRequired()).toBe(false);

    hub.close();
  });

  it('login() reports the attempts left on an invalid password', async () => {
    const hub = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'invalid', attempts_left: 4 }, 401)),
    });

    await expect(hub.login('admin', 'wrong', false)).rejects.toMatchObject({
      failure: { kind: 'invalid', attemptsLeft: 4 },
    });
    // A failed sign-in is not a missing session; the sign-in page stays put.
    expect(hub.authRequired()).toBe(false);

    hub.close();
  });

  it('login() reports the lockout seconds', async () => {
    const hub = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'locked', retry_after_s: 287 }, 429)),
    });

    await expect(hub.login('admin', 'wrong', false)).rejects.toMatchObject({
      failure: { kind: 'locked', retryAfterSeconds: 287 },
    });

    hub.close();
  });

  it('logout() signs out locally, closes the stream and stops reconnecting', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({ fetch: recordingFetch(emptyResponse(204), calls) });
    const socket = socketAt(0);
    socket.open();

    await hub.logout();

    expect(calls[0]?.url).toBe('/v1/auth/logout');
    expect(calls[0]?.init?.method).toBe('POST');
    expect(hub.authRequired()).toBe(true);
    expect(hub.status()).toBe('offline');
    expect(socket.closeCalls).toEqual([{ code: 1000, reason: undefined }]);

    vi.advanceTimersByTime(60_000);
    expect(FakeSocket.instances).toHaveLength(1);

    hub.close();
  });

  it('pairRequests() maps the API fields and sends the CSRF header', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({
      fetch: recordingFetch(
        jsonResponse([
          {
            id: 'pr_1',
            code: 'KQ7-M4X',
            name: 'workstation',
            machine: 'workstation',
            created_at: '2026-12-11T14:00:00.000Z',
            expires_at: '2026-12-11T14:04:48.000Z',
          },
        ]),
        calls,
      ),
    });

    await expect(hub.pairRequests()).resolves.toEqual([
      {
        id: 'pr_1',
        code: 'KQ7-M4X',
        name: 'workstation',
        machine: 'workstation',
        createdAt: '2026-12-11T14:00:00.000Z',
        expiresAt: '2026-12-11T14:04:48.000Z',
      },
    ]);
    expect(calls[0]?.url).toBe('/v1/admin/pair-requests');
    expect(calls[0]?.init?.headers).toMatchObject({ 'X-Crucible-CSRF': '1' });

    hub.close();
  });

  it('approvePair() sends an optional name and maps name_taken and not_found', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({ fetch: recordingFetch(emptyResponse(204), calls) });

    await hub.approvePair('KQ7-M4X', 'workstation-2');
    expect(calls[0]?.url).toBe('/v1/admin/pair-requests/KQ7-M4X/approve');
    expect(calls[0]?.init?.method).toBe('POST');
    expect(calls[0]?.init?.headers).toMatchObject({
      'X-Crucible-CSRF': '1',
      'Content-Type': 'application/json',
    });
    expect(requestBody(calls[0])).toEqual({ name: 'workstation-2' });

    await hub.approvePair('KQ7-M4X');
    expect(requestBody(calls[1])).toBeNull();

    hub.close();

    const taken = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'name_taken' }, 409)),
    });
    await expect(taken.approvePair('KQ7-M4X')).rejects.toMatchObject({
      failure: { kind: 'name_taken' },
    });
    taken.close();

    const missing = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'not_found' }, 404)),
    });
    await expect(missing.approvePair('KQ7-M4X')).rejects.toMatchObject({
      failure: { kind: 'not_found' },
    });
    missing.close();
  });

  it('denyPair() maps a missing request', async () => {
    const hub = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'not_found' }, 404)),
    });

    await expect(hub.denyPair('KQ7-M4X')).rejects.toMatchObject({
      failure: { kind: 'not_found' },
    });

    hub.close();
  });

  it('machines() maps the API fields', async () => {
    const hub = createHub({
      fetch: () =>
        Promise.resolve(
          jsonResponse([
            {
              id: 7,
              name: 'laptop',
              machine: 'laptop',
              paired_at: '2026-11-01T10:00:00.000Z',
              last_seen_at: null,
              revoked: false,
              internal: false,
            },
          ]),
        ),
    });

    await expect(hub.machines()).resolves.toEqual([
      {
        id: 7,
        name: 'laptop',
        machine: 'laptop',
        pairedAt: '2026-11-01T10:00:00.000Z',
        lastSeenAt: null,
        revoked: false,
        internal: false,
        allowedTerminal: false,
      },
    ]);

    hub.close();
  });

  it('machines() maps client_status and client_status_received_at when present', async () => {
    const hub = createHub({
      fetch: () =>
        Promise.resolve(
          jsonResponse([
            {
              id: 7,
              name: 'laptop',
              machine: 'laptop',
              paired_at: '2026-11-01T10:00:00.000Z',
              last_seen_at: '2026-11-02T10:00:00.000Z',
              revoked: false,
              internal: false,
              allowed_terminal: true,
              client_status: {
                route_mode: 'proxy',
                relay_ok: true,
                hub_reachable: true,
                recording_model_calls: true,
                recording_hook_events: false,
                ca_expires_at: '2027-01-15T12:00:00.000Z',
                ca_hosts: ['api.anthropic.com'],
                remote_control_possible: true,
                version: '0.4.2',
                uptime_s: 4321,
              },
              client_status_received_at: '2026-11-02T10:00:01.000Z',
            },
          ]),
        ),
    });

    await expect(hub.machines()).resolves.toEqual([
      {
        id: 7,
        name: 'laptop',
        machine: 'laptop',
        pairedAt: '2026-11-01T10:00:00.000Z',
        lastSeenAt: '2026-11-02T10:00:00.000Z',
        revoked: false,
        internal: false,
        allowedTerminal: true,
        clientStatus: {
          routeMode: 'proxy',
          relayOk: true,
          hubReachable: true,
          recordingModelCalls: true,
          recordingHookEvents: false,
          caExpiresAt: '2027-01-15T12:00:00.000Z',
          caHosts: ['api.anthropic.com'],
          remoteControlPossible: true,
          version: '0.4.2',
          uptimeS: 4321,
        },
        clientStatusReceivedAt: '2026-11-02T10:00:01.000Z',
      },
    ]);

    hub.close();
  });

  it('machines() accepts an older hub without client status fields', async () => {
    const hub = createHub({
      fetch: () =>
        Promise.resolve(
          jsonResponse([
            {
              name: 'laptop',
              machine: 'laptop',
              paired_at: '2026-11-01T10:00:00.000Z',
              last_seen_at: null,
              revoked: false,
              internal: false,
            },
          ]),
        ),
    });

    await expect(hub.machines()).resolves.toEqual([
      {
        name: 'laptop',
        machine: 'laptop',
        pairedAt: '2026-11-01T10:00:00.000Z',
        lastSeenAt: null,
        revoked: false,
        internal: false,
        allowedTerminal: false,
      },
    ]);

    hub.close();
  });

  it('machines() treats a malformed client_status as missing and keeps the row', async () => {
    const base = {
      name: 'laptop',
      machine: 'laptop',
      paired_at: '2026-11-01T10:00:00.000Z',
      last_seen_at: null,
      revoked: false,
      internal: false,
    };
    const goodStatus = {
      route_mode: 'proxy',
      relay_ok: true,
      hub_reachable: true,
      recording_model_calls: true,
      recording_hook_events: true,
      ca_expires_at: null,
      ca_hosts: ['api.anthropic.com'],
      remote_control_possible: true,
      version: '0.4.2',
      uptime_s: 10,
    };
    const malformedStatuses: readonly unknown[] = [
      'proxy',
      {},
      { ...goodStatus, route_mode: 'tunnel' },
      { ...goodStatus, relay_ok: 'true' },
      { ...goodStatus, hub_reachable: 1 },
      { ...goodStatus, recording_model_calls: null },
      { ...goodStatus, recording_hook_events: 'yes' },
      { ...goodStatus, ca_expires_at: 'not-a-date' },
      { ...goodStatus, ca_hosts: ['api.anthropic.com', 42] },
      { ...goodStatus, remote_control_possible: 'yes' },
      { ...goodStatus, version: 4 },
      { ...goodStatus, uptime_s: '10' },
      { ...goodStatus, uptime_s: -1 },
    ];
    for (const status of malformedStatuses) {
      const hub = createHub({
        fetch: () => Promise.resolve(jsonResponse([{ ...base, client_status: status }])),
      });

      const machines = await hub.machines();
      expect(machines).toHaveLength(1);
      expect(machines[0]?.name).toBe('laptop');
      expect(machines[0]?.clientStatus).toBeUndefined();

      hub.close();
    }
  });

  it('machines() ignores a malformed client_status_received_at', async () => {
    const hub = createHub({
      fetch: () =>
        Promise.resolve(
          jsonResponse([
            {
              name: 'laptop',
              machine: 'laptop',
              paired_at: '2026-11-01T10:00:00.000Z',
              last_seen_at: null,
              revoked: false,
              internal: false,
              client_status_received_at: 'yesterday',
            },
          ]),
        ),
    });

    const machines = await hub.machines();
    expect(machines).toHaveLength(1);
    expect(machines[0]?.clientStatusReceivedAt).toBeUndefined();

    hub.close();
  });

  it('machines() keeps rows from an older hub that sends no id', async () => {
    const hub = createHub({
      fetch: () =>
        Promise.resolve(
          jsonResponse([
            {
              name: 'laptop',
              machine: 'laptop',
              paired_at: '2026-11-01T10:00:00.000Z',
              last_seen_at: null,
              revoked: false,
              internal: false,
            },
          ]),
        ),
    });

    await expect(hub.machines()).resolves.toEqual([
      {
        name: 'laptop',
        machine: 'laptop',
        pairedAt: '2026-11-01T10:00:00.000Z',
        lastSeenAt: null,
        revoked: false,
        internal: false,
        allowedTerminal: false,
      },
    ]);

    hub.close();
  });

  it('revokeMachine() maps not_found and the internal-machine conflict', async () => {
    const hub = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'not_found' }, 404)),
    });
    await expect(hub.revokeMachine('missing')).rejects.toMatchObject({
      failure: { kind: 'not_found' },
    });
    hub.close();

    const internal = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'conflict' }, 409)),
    });
    await expect(internal.revokeMachine('hub')).rejects.toMatchObject({
      failure: { kind: 'conflict' },
    });
    internal.close();
  });

  it('removeMachine() uses DELETE with the CSRF header and maps the answers', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({
      fetch: recordingFetch(emptyResponse(204), calls),
    });

    await expect(hub.removeMachine(17)).resolves.toBeUndefined();
    expect(calls[0]?.url).toBe('/v1/admin/machines/17');
    expect(calls[0]?.init?.method).toBe('DELETE');
    expect(calls[0]?.init?.headers).toMatchObject({ 'X-Crucible-CSRF': '1' });
    hub.close();

    const ok = createHub({ fetch: () => Promise.resolve(jsonResponse({ ok: true }, 200)) });
    await expect(ok.removeMachine(17)).resolves.toBeUndefined();
    ok.close();

    const cases: readonly [number, string][] = [
      [409, 'conflict'],
      [403, 'forbidden'],
      [404, 'not_found'],
      [500, 'unknown'],
    ];
    for (const [status, kind] of cases) {
      const failing = createHub({
        fetch: () => Promise.resolve(jsonResponse({ error: 'failed' }, status)),
      });
      await expect(failing.removeMachine(17)).rejects.toMatchObject({ failure: { kind } });
      failing.close();
    }
  });

  it('a 401 on an admin call flips authRequired', async () => {
    const hub = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'unauthorized' }, 401)),
    });

    await expect(hub.machines()).rejects.toMatchObject({
      failure: { kind: 'unauthorized' },
    });
    expect(hub.authRequired()).toBe(true);

    hub.close();
  });

  it('a rejected stream upgrade probes me() and stops when it is a 401', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({
      fetch: recordingFetch(jsonResponse({ error: 'unauthorized' }, 401), calls),
    });

    socketAt(0).serverClose(1006);
    await vi.advanceTimersByTimeAsync(0);

    expect(calls[0]?.url).toBe('/v1/auth/me');
    expect(hub.authRequired()).toBe(true);

    vi.advanceTimersByTime(60_000);
    expect(FakeSocket.instances).toHaveLength(1);

    hub.close();
  });

  it('a 4401 close on an open stream probes me() and flips authRequired', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({
      fetch: recordingFetch(jsonResponse({ error: 'unauthorized' }, 401), calls),
    });

    socketAt(0).open();
    socketAt(0).serverClose(4401);
    await vi.advanceTimersByTimeAsync(0);

    expect(calls[0]?.url).toBe('/v1/auth/me');
    expect(hub.authRequired()).toBe(true);

    vi.advanceTimersByTime(60_000);
    expect(FakeSocket.instances).toHaveLength(1);

    hub.close();
  });

  it('a rejected stream upgrade reconnects when me() still succeeds', async () => {
    const calls: FetchCall[] = [];
    const hub = createHub({
      fetch: recordingFetch(jsonResponse({ username: 'admin' }), calls),
    });

    socketAt(0).serverClose(1006);
    await vi.advanceTimersByTimeAsync(0);

    expect(hub.authRequired()).toBe(false);
    expect(calls[0]?.url).toBe('/v1/auth/me');

    vi.advanceTimersByTime(249);
    expect(FakeSocket.instances).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(FakeSocket.instances).toHaveLength(2);

    hub.close();
  });

  it('works with the default browser fetch, which rejects a detached this', async () => {
    const calls: string[] = [];
    let loginCalls = 0;
    const browserFetch = function (this: unknown, input: RequestInfo | URL): Promise<Response> {
      if (this !== globalThis && this !== undefined) {
        throw new TypeError("Failed to execute 'fetch' on 'Window': Illegal invocation");
      }
      const url = requestUrl(input);
      calls.push(url);
      if (url === '/v1/auth/login') {
        loginCalls += 1;
        if (loginCalls === 1) {
          return Promise.resolve(emptyResponse(204));
        }
        return Promise.resolve(jsonResponse({ error: 'invalid', attempts_left: 3 }, 401));
      }
      if (url === '/v1/auth/me') {
        return Promise.resolve(jsonResponse({ error: 'unauthorized' }, 401));
      }
      return Promise.reject(new Error(`unexpected request: ${url}`));
    };
    vi.stubGlobal('fetch', browserFetch);

    const hub = createHub();

    await expect(hub.login('admin', 'correct', false)).resolves.toBeUndefined();
    expect(hub.authRequired()).toBe(false);

    await expect(hub.login('admin', 'wrong', false)).rejects.toMatchObject({
      failure: { kind: 'invalid', attemptsLeft: 3 },
    });
    expect(hub.authRequired()).toBe(false);

    await expect(hub.me()).rejects.toMatchObject({
      failure: { kind: 'unauthorized' },
    });
    expect(hub.authRequired()).toBe(true);
    expect(calls).toEqual(['/v1/auth/login', '/v1/auth/login', '/v1/auth/me']);

    hub.close();
  });

  it('never writes to the console during auth and admin calls', async () => {
    const methods = ['log', 'info', 'warn', 'error', 'debug'] as const;
    const spies = methods.map((method) => vi.spyOn(console, method));
    const hub = createHub({
      fetch: () => Promise.resolve(jsonResponse({ error: 'invalid', attempts_left: 4 }, 401)),
    });

    await expect(hub.login('admin', 'wrong', false)).rejects.toMatchObject({
      failure: { kind: 'invalid', attemptsLeft: 4 },
    });
    await expect(hub.pairRequests()).rejects.toMatchObject({
      failure: { kind: 'unauthorized' },
    });
    hub.close();

    for (const spy of spies) {
      expect(spy).not.toHaveBeenCalled();
    }
  });
});
