import type { TerminalChannel, TerminalExit, TerminalState, Unsubscribe } from '../client';
import { appendToOutputBuffer } from '../outputBuffer';
import { decodeFrame, encodeClose, encodeData, encodeResize } from './terminalFrames';

/** The parts of a WebSocket that a terminal view uses. */
export interface TerminalSocket {
  binaryType: string;
  send(data: string | ArrayBufferLike | Blob | ArrayBufferView): void;
  close(code?: number, reason?: string): void;
  addEventListener(
    type: 'open' | 'message' | 'close' | 'error',
    listener: (event: Event) => void,
  ): void;
  removeEventListener(
    type: 'open' | 'message' | 'close' | 'error',
    listener: (event: Event) => void,
  ): void;
}

export type TerminalSocketConstructor = new (url: string) => TerminalSocket;

export interface StreamTerminalOptions {
  readonly machine: string;
  readonly session: string;
  readonly WebSocket: TerminalSocketConstructor;
  readonly location: { readonly protocol: string; readonly host: string };
  /** Injectable for tests; production uses the wall clock. */
  readonly now?: () => number;
}

const RESIZE_DEBOUNCE_MS = 100;
const OPEN_TIMEOUT_MS = 500;
const NORMAL_CLOSE_CODE = 1000;

interface SocketHandlers {
  readonly open: (event: Event) => void;
  readonly message: (event: Event) => void;
  readonly close: (event: Event) => void;
}

function messageBytes(event: Event): Uint8Array | null {
  if (!('data' in event)) {
    return null;
  }
  const data: unknown = event.data;
  if (data instanceof ArrayBuffer) {
    return new Uint8Array(data);
  }
  if (data instanceof Uint8Array) {
    return data;
  }
  return null;
}

/**
 * One browser view of one hosted terminal session. It owns a single WebSocket
 * and keeps no output beyond the xterm queue described by TerminalChannel.
 */
export class StreamTerminalChannel implements TerminalChannel {
  readonly session: string;

  private readonly machine: string;
  private readonly socketConstructor: TerminalSocketConstructor;
  private readonly location: { readonly protocol: string; readonly host: string };
  private readonly now: () => number;
  private readonly outputListeners = new Set<(data: string | Uint8Array) => void>();
  private readonly stateListeners = new Set<(state: TerminalState) => void>();
  private readonly exitListeners = new Set<(exit: TerminalExit) => void>();
  private readonly viewListeners = new Set<(views: number) => void>();
  private readonly decoder = new TextDecoder();

  private currentState: TerminalState = 'attaching';
  private currentError: string | null = null;
  private currentViews = 0;
  private outputQueue = '';
  private socket: TerminalSocket | null = null;
  private handlers: SocketHandlers | null = null;
  private socketOpen = false;
  private openTimer: ReturnType<typeof setTimeout> | null = null;
  private resizeTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingResize: { cols: number; rows: number } | null = null;
  private closedByApp = false;
  private tooSlowRetried = false;

  constructor(options: StreamTerminalOptions) {
    this.session = options.session;
    this.machine = options.machine;
    this.socketConstructor = options.WebSocket;
    this.location = options.location;
    this.now = options.now ?? (() => Date.now());
    this.connect();
  }

  state(): TerminalState {
    return this.currentState;
  }

  error(): string | null {
    return this.currentError;
  }

  onOutput(listener: (data: string | Uint8Array) => void): Unsubscribe {
    const hadListeners = this.outputListeners.size > 0;
    this.outputListeners.add(listener);
    if (!hadListeners && this.outputQueue !== '') {
      const queued = this.outputQueue;
      this.outputQueue = '';
      listener(queued);
    }
    return () => {
      this.outputListeners.delete(listener);
    };
  }

  onState(listener: (state: TerminalState) => void): Unsubscribe {
    this.stateListeners.add(listener);
    return () => {
      this.stateListeners.delete(listener);
    };
  }

  onExit(listener: (exit: TerminalExit) => void): Unsubscribe {
    this.exitListeners.add(listener);
    return () => {
      this.exitListeners.delete(listener);
    };
  }

  onViews(listener: (views: number) => void): Unsubscribe {
    this.viewListeners.add(listener);
    return () => {
      this.viewListeners.delete(listener);
    };
  }

  views(): number {
    return this.currentViews;
  }

  write(data: string): void {
    if (this.currentState !== 'open' || !this.socketOpen) {
      return;
    }
    this.send(encodeData(0, data));
  }

  resize(cols: number, rows: number): void {
    if (
      this.currentState === 'closed' ||
      this.currentState === 'exited' ||
      !Number.isInteger(cols) ||
      !Number.isInteger(rows) ||
      cols < 1 ||
      rows < 1
    ) {
      return;
    }
    this.pendingResize = { cols, rows };
    this.clearResizeTimer();
    this.resizeTimer = setTimeout(() => {
      this.resizeTimer = null;
      this.flushResize();
    }, RESIZE_DEBOUNCE_MS);
  }

  close(): void {
    if (this.closedByApp) {
      return;
    }
    this.closedByApp = true;
    this.clearTimers();
    if (this.socket !== null && this.socketOpen) {
      this.socket.send(encodeClose(0));
    }
    this.endSocket();
    this.setState('closed');
  }

  private url(): string {
    const scheme = this.location.protocol === 'https:' ? 'wss' : 'ws';
    return `${scheme}://${this.location.host}/v1/terminal/${encodeURIComponent(
      this.machine,
    )}/${encodeURIComponent(this.session)}`;
  }

  private connect(): void {
    if (this.closedByApp) {
      return;
    }
    this.socketOpen = false;

    const socket = new this.socketConstructor(this.url());
    socket.binaryType = 'arraybuffer';
    this.socket = socket;

    const onOpen = (): void => {
      this.handleOpen(socket);
    };
    const onMessage = (event: Event): void => {
      this.handleMessage(socket, event);
    };
    const onClose = (): void => {
      this.handleClose(socket);
    };

    this.handlers = { open: onOpen, message: onMessage, close: onClose };
    socket.addEventListener('open', onOpen);
    socket.addEventListener('message', onMessage);
    socket.addEventListener('close', onClose);
  }

  private handleOpen(socket: TerminalSocket): void {
    if (socket !== this.socket || this.closedByApp) {
      return;
    }
    this.socketOpen = true;
    this.flushResize();

    if (this.currentState === 'attaching') {
      this.clearOpenTimer();
      this.openTimer = setTimeout(() => {
        this.openTimer = null;
        if (this.currentState === 'attaching') {
          this.setState('open');
        }
      }, OPEN_TIMEOUT_MS);
    }
  }

  private handleMessage(socket: TerminalSocket, event: Event): void {
    if (socket !== this.socket || this.closedByApp) {
      return;
    }

    const bytes = messageBytes(event);
    if (bytes === null) {
      return;
    }
    const frame = decodeFrame(bytes);
    if (frame === null) {
      return;
    }

    switch (frame.kind) {
      case 'data':
        this.handleData(frame.payload);
        return;
      case 'views':
        this.setViews(frame.views);
        return;
      case 'exit':
        this.handleExit(frame.code);
        return;
      case 'close':
        this.handleRemoteClose();
        return;
      case 'error':
        this.handleError(frame.error);
        return;
      default:
        return;
    }
  }

  private handleData(payload: Uint8Array): void {
    if (this.currentState === 'closed' || this.currentState === 'exited') {
      return;
    }
    if (this.currentState === 'attaching') {
      this.clearOpenTimer();
      this.setState('open');
    }
    this.deliverOutput(this.decoder.decode(payload, { stream: true }));
  }

  private handleExit(code: number | null): void {
    if (this.currentState === 'closed' || this.currentState === 'exited') {
      return;
    }
    this.clearTimers();
    this.setState('exited');
    const exit: TerminalExit = {
      code,
      at: new Date(this.now()).toISOString(),
    };
    for (const listener of [...this.exitListeners]) {
      listener(exit);
    }
    // The view has ended; do not let the socket's close event turn the state
    // into `closed` after the exit has been reported.
    this.endSocket();
  }

  private handleRemoteClose(): void {
    if (this.currentState === 'closed' || this.currentState === 'exited') {
      return;
    }
    this.clearTimers();
    this.setState('closed');
    this.endSocket();
  }

  private handleError(error: string): void {
    this.clearTimers();

    if (error === 'too_slow' && !this.tooSlowRetried) {
      this.tooSlowRetried = true;
      this.endSocket();
      this.setState('attaching');
      this.connect();
      return;
    }

    this.currentError = error;
    this.setState('closed');
    this.endSocket();
  }

  private handleClose(socket: TerminalSocket): void {
    if (socket !== this.socket) {
      return;
    }
    this.socket = null;
    this.socketOpen = false;
    this.handlers = null;
    this.clearTimers();

    if (this.closedByApp || this.currentState === 'closed' || this.currentState === 'exited') {
      return;
    }
    this.setState('closed');
  }

  private setViews(views: number): void {
    if (this.currentViews === views) {
      return;
    }
    this.currentViews = views;
    for (const listener of [...this.viewListeners]) {
      listener(views);
    }
  }

  private deliverOutput(data: string): void {
    if (data === '') {
      return;
    }
    if (this.outputListeners.size === 0) {
      this.outputQueue = appendToOutputBuffer(this.outputQueue, data);
      return;
    }
    for (const listener of [...this.outputListeners]) {
      listener(data);
    }
  }

  private flushResize(): void {
    const pending = this.pendingResize;
    if (pending === null || !this.socketOpen) {
      return;
    }
    this.pendingResize = null;
    this.send(encodeResize(0, pending.cols, pending.rows));
  }

  private send(frame: ArrayBuffer): void {
    if (this.socket !== null && this.socketOpen) {
      this.socket.send(frame);
    }
  }

  private endSocket(): void {
    const socket = this.socket;
    if (socket === null) {
      return;
    }
    this.socket = null;
    this.socketOpen = false;
    this.detach(socket);
    socket.close(NORMAL_CLOSE_CODE);
  }

  private detach(socket: TerminalSocket): void {
    const handlers = this.handlers;
    if (handlers === null) {
      return;
    }
    socket.removeEventListener('open', handlers.open);
    socket.removeEventListener('message', handlers.message);
    socket.removeEventListener('close', handlers.close);
    this.handlers = null;
  }

  private setState(state: TerminalState): void {
    if (this.currentState === state) {
      return;
    }
    this.currentState = state;
    for (const listener of [...this.stateListeners]) {
      listener(state);
    }
  }

  private clearTimers(): void {
    this.clearOpenTimer();
    this.clearResizeTimer();
  }

  private clearOpenTimer(): void {
    if (this.openTimer !== null) {
      clearTimeout(this.openTimer);
      this.openTimer = null;
    }
  }

  private clearResizeTimer(): void {
    if (this.resizeTimer !== null) {
      clearTimeout(this.resizeTimer);
      this.resizeTimer = null;
    }
  }
}

/**
 * A channel for a session whose machine is not known yet (for example when a
 * caller used `terminal(session)` before fetching `terminals()`).
 */
export class ClosedTerminalChannel implements TerminalChannel {
  readonly session: string;
  private readonly reason: string | null;

  constructor(session: string, reason: string | null) {
    this.session = session;
    this.reason = reason;
  }

  state(): TerminalState {
    return 'closed';
  }

  error(): string | null {
    return this.reason;
  }

  onOutput(): Unsubscribe {
    return () => {
      // There is no relay.
    };
  }

  onState(): Unsubscribe {
    return () => {
      // The state never changes.
    };
  }

  onExit(): Unsubscribe {
    return () => {
      // There is no exit event.
    };
  }

  onViews(): Unsubscribe {
    return () => {
      // There are no view updates.
    };
  }

  views(): number {
    return 0;
  }

  write(): void {
    // There is no relay.
  }

  resize(): void {
    // There is no relay.
  }

  close(): void {
    // Already closed.
  }
}
