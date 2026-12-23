import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { TerminalState } from '../client';
import {
  decodeFrame,
  encodeData,
  encodeJsonFrame,
  TERMINAL_FRAME,
  type TerminalFrame,
} from './terminalFrames';
import { StreamTerminalChannel, type TerminalSocket } from './streamTerminal';
import { StreamHub, type HubSocket } from './streamHub';

type Listener = (event: Event) => void;

class FakeTerminalSocket implements TerminalSocket {
  static instances: FakeTerminalSocket[] = [];

  readonly url: string;
  binaryType = 'blob';
  readonly sent: (string | ArrayBufferLike | Blob | ArrayBufferView)[] = [];
  readonly closeCalls: { code: number | undefined; reason: string | undefined }[] = [];
  private readonly listeners = new Map<string, Set<Listener>>();

  constructor(url: string) {
    this.url = url;
    FakeTerminalSocket.instances.push(this);
  }

  send(data: string | ArrayBufferLike | Blob | ArrayBufferView): void {
    this.sent.push(data);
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

  message(data: ArrayBuffer | Uint8Array): void {
    this.emit('message', { data } as MessageEvent);
  }

  serverClose(code: number): void {
    this.emit('close', { code, reason: '' } as CloseEvent);
  }

  private emit(type: string, event: Event): void {
    for (const listener of [...(this.listeners.get(type) ?? [])]) {
      listener(event);
    }
  }
}

class FakeStreamSocket implements HubSocket {
  constructor(readonly url: string) {
    // The stream itself is not used in these tests.
  }

  close(): void {
    // Nothing to close.
  }

  addEventListener(): void {
    // The stream never emits.
  }

  removeEventListener(): void {
    // The stream never emits.
  }
}

function socketAt(index: number): FakeTerminalSocket {
  const socket = FakeTerminalSocket.instances[index];
  if (socket === undefined) {
    throw new Error(`no terminal socket at index ${index}`);
  }
  return socket;
}

function frameAt(socket: FakeTerminalSocket, index: number): TerminalFrame | null {
  const data = socket.sent[index];
  if (data instanceof ArrayBuffer) {
    return decodeFrame(new Uint8Array(data));
  }
  if (ArrayBuffer.isView(data)) {
    return decodeFrame(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
  }
  return null;
}

function createChannel(overrides: { now?: () => number } = {}): StreamTerminalChannel {
  FakeTerminalSocket.instances = [];
  return new StreamTerminalChannel({
    machine: 'spark-01',
    session: 'cs_0123456789abcdef',
    WebSocket: FakeTerminalSocket,
    location: { protocol: 'http:', host: 'hub.example:5173' },
    ...(overrides.now === undefined ? {} : { now: overrides.now }),
  });
}

describe('StreamTerminalChannel', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('connects to the machine and session path, using wss over https', () => {
    FakeTerminalSocket.instances = [];
    const channel = new StreamTerminalChannel({
      machine: 'spark 01',
      session: 'cs_0123456789abcdef',
      WebSocket: FakeTerminalSocket,
      location: { protocol: 'https:', host: 'hub.example' },
    });

    expect(socketAt(0).url).toBe('wss://hub.example/v1/terminal/spark%2001/cs_0123456789abcdef');
    expect(socketAt(0).binaryType).toBe('arraybuffer');
    expect(channel.state()).toBe('attaching');
    expect(channel.views()).toBe(0);

    channel.close();
  });

  it('moves from attaching to open after the short timeout', () => {
    const channel = createChannel();
    const states: TerminalState[] = [];
    channel.onState((state) => {
      states.push(state);
    });

    socketAt(0).open();
    vi.advanceTimersByTime(499);
    expect(channel.state()).toBe('attaching');
    vi.advanceTimersByTime(1);
    expect(channel.state()).toBe('open');
    expect(states).toEqual(['open']);

    channel.close();
  });

  it('opens on the first output before the timeout', () => {
    const channel = createChannel();
    socketAt(0).open();
    socketAt(0).message(encodeData(0, 'hello'));

    expect(channel.state()).toBe('open');

    channel.close();
  });

  it('delivers output and queues it until the first listener subscribes', () => {
    const channel = createChannel();
    const first: string[] = [];

    socketAt(0).open();
    socketAt(0).message(encodeData(0, 'before'));
    channel.onOutput((data) => {
      first.push(typeof data === 'string' ? data : '');
    });

    expect(first).toEqual(['before']);

    const live: string[] = [];
    channel.onOutput((data) => {
      live.push(typeof data === 'string' ? data : '');
    });
    socketAt(0).message(encodeData(0, 'after'));

    expect(live).toEqual(['after']);

    channel.close();
  });

  it('writes input as a data frame with stream id 0', () => {
    const channel = createChannel();
    socketAt(0).open();
    vi.advanceTimersByTime(500);

    channel.write('typed');

    const frame = frameAt(socketAt(0), 0);
    expect(frame?.kind).toBe('data');
    if (frame?.kind !== 'data') {
      channel.close();
      return;
    }
    expect(frame.streamId).toBe(0);
    expect([...frame.payload]).toEqual([...new TextEncoder().encode('typed')]);

    channel.close();
  });

  it('debounces resize by 100 ms and sends only the latest size', () => {
    const channel = createChannel();
    socketAt(0).open();

    channel.resize(80, 24);
    vi.advanceTimersByTime(50);
    channel.resize(120, 40);
    vi.advanceTimersByTime(99);
    expect(socketAt(0).sent).toHaveLength(0);

    vi.advanceTimersByTime(1);
    expect(socketAt(0).sent).toHaveLength(1);
    expect(frameAt(socketAt(0), 0)).toEqual({
      kind: 'resize',
      streamId: 0,
      cols: 120,
      rows: 40,
    });

    channel.close();
  });

  it('holds a resize until the socket opens', () => {
    const channel = createChannel();

    channel.resize(80, 24);
    vi.advanceTimersByTime(100);
    expect(socketAt(0).sent).toHaveLength(0);

    socketAt(0).open();
    expect(frameAt(socketAt(0), 0)).toEqual({
      kind: 'resize',
      streamId: 0,
      cols: 80,
      rows: 24,
    });

    channel.close();
  });

  it('reports views from the hub', () => {
    const channel = createChannel();
    const views: number[] = [];
    channel.onViews((count) => {
      views.push(count);
    });

    socketAt(0).open();
    socketAt(0).message(encodeJsonFrame(TERMINAL_FRAME.VIEWS, 0, { views: 3 }));

    expect(channel.views()).toBe(3);
    expect(views).toEqual([3]);

    channel.close();
  });

  it('reports an exit and keeps the exited state', () => {
    const channel = createChannel({ now: () => Date.parse('2026-12-11T14:00:00.000Z') });
    const exits: { code: number | null; at: string }[] = [];
    channel.onExit((exit) => {
      exits.push(exit);
    });

    socketAt(0).open();
    socketAt(0).message(encodeJsonFrame(TERMINAL_FRAME.EXIT, 0, { code: 0 }));

    expect(channel.state()).toBe('exited');
    expect(exits).toEqual([{ code: 0, at: '2026-12-11T14:00:00.000Z' }]);
    expect(socketAt(0).listenerCount()).toBe(0);
    expect(socketAt(0).closeCalls).toHaveLength(1);

    channel.close();
  });

  it('closes on a close frame', () => {
    const channel = createChannel();
    socketAt(0).open();
    socketAt(0).message(encodeJsonFrame(TERMINAL_FRAME.CLOSE, 0, {}));

    expect(channel.state()).toBe('closed');

    channel.close();
  });

  it('closes on socket end', () => {
    const channel = createChannel();
    socketAt(0).open();
    socketAt(0).serverClose(1006);

    expect(channel.state()).toBe('closed');

    channel.close();
  });

  it('keeps the relay error when the hub denies the view', () => {
    const channel = createChannel();
    socketAt(0).open();
    socketAt(0).message(encodeJsonFrame(TERMINAL_FRAME.ERROR, 0, { error: 'machine_offline' }));

    expect(channel.state()).toBe('closed');
    expect(channel.error()).toBe('machine_offline');

    channel.close();
  });

  it('reconnects once after too_slow and closes on a second one', () => {
    const channel = createChannel();
    socketAt(0).open();

    socketAt(0).message(encodeJsonFrame(TERMINAL_FRAME.ERROR, 0, { error: 'too_slow' }));
    expect(FakeTerminalSocket.instances).toHaveLength(2);
    expect(channel.state()).toBe('attaching');
    expect(channel.error()).toBeNull();

    socketAt(1).open();
    socketAt(1).message(encodeJsonFrame(TERMINAL_FRAME.ERROR, 0, { error: 'too_slow' }));

    expect(channel.state()).toBe('closed');
    expect(channel.error()).toBe('too_slow');
    expect(FakeTerminalSocket.instances).toHaveLength(2);

    channel.close();
  });

  it('sends close and closes the socket once', () => {
    const channel = createChannel();
    socketAt(0).open();

    channel.close();
    channel.close();

    expect(frameAt(socketAt(0), 0)).toEqual({ kind: 'close', streamId: 0 });
    expect(socketAt(0).closeCalls).toHaveLength(1);
    expect(socketAt(0).listenerCount()).toBe(0);
    expect(channel.state()).toBe('closed');
  });

  it('ignores input and resize after closing', () => {
    const channel = createChannel();
    socketAt(0).open();
    channel.close();
    const sent = socketAt(0).sent.length;

    channel.write('ignored');
    channel.resize(80, 24);
    vi.advanceTimersByTime(100);

    expect(socketAt(0).sent).toHaveLength(sent);
  });
});

describe('StreamHub terminal channel', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('opens a terminal socket for the session machine', () => {
    FakeTerminalSocket.instances = [];
    const hub = new StreamHub({
      WebSocket: FakeStreamSocket,
      terminalWebSocket: FakeTerminalSocket,
      location: { protocol: 'http:', host: 'hub.example:5173' },
      random: () => 0.5,
    });

    const channel = hub.terminal('cs_0123456789abcdef', 'spark-01');

    expect(socketAt(0).url).toBe('ws://hub.example:5173/v1/terminal/spark-01/cs_0123456789abcdef');
    expect(channel.state()).toBe('attaching');

    hub.close();
    expect(channel.state()).toBe('closed');
  });

  it('uses the machine from the last terminal list when none is passed', async () => {
    FakeTerminalSocket.instances = [];
    const hub = new StreamHub({
      WebSocket: FakeStreamSocket,
      terminalWebSocket: FakeTerminalSocket,
      location: { protocol: 'http:', host: 'hub.example:5173' },
      random: () => 0.5,
      fetch: () =>
        Promise.resolve(
          new Response(
            JSON.stringify([
              {
                machine: 'spark-02',
                session: 'cs_0123456789abcdef',
                name: 'claude',
                harness: 'claude-code',
                cwd: '/work/example',
                started_at: '2026-12-11T14:00:00.000Z',
                views: 1,
                allowed: true,
              },
            ]),
            { status: 200, headers: { 'Content-Type': 'application/json' } },
          ),
        ),
    });

    const infos = await hub.terminals();
    expect(infos).toEqual([
      {
        machine: 'spark-02',
        session: 'cs_0123456789abcdef',
        name: 'claude',
        harness: 'claude-code',
        cwd: '/work/example',
        startedAt: '2026-12-11T14:00:00.000Z',
        views: 1,
        allowed: true,
      },
    ]);

    hub.terminal('cs_0123456789abcdef');
    expect(socketAt(0).url).toBe('ws://hub.example:5173/v1/terminal/spark-02/cs_0123456789abcdef');

    hub.close();
  });

  it('returns a closed channel when the machine is unknown', () => {
    FakeTerminalSocket.instances = [];
    const hub = new StreamHub({
      WebSocket: FakeStreamSocket,
      terminalWebSocket: FakeTerminalSocket,
      location: { protocol: 'http:', host: 'hub.example:5173' },
      random: () => 0.5,
    });

    const channel = hub.terminal('cs_0123456789abcdef');

    expect(channel.state()).toBe('closed');
    expect(channel.error()).toBe('not_found');
    expect(FakeTerminalSocket.instances).toHaveLength(0);

    hub.close();
  });
});
