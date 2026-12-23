import type { TerminalChannel, TerminalExit, TerminalState, Unsubscribe } from '../client';
import { promptEventData, sessionEventData, toolEventData, turnEndEventData } from '../data';
import type { CrucibleEvent } from '../event';
import { appendToOutputBuffer as appendOutput } from '../outputBuffer';

export { OUTPUT_BUFFER_LIMIT, appendToOutputBuffer } from '../outputBuffer';

const DIM = '\x1b[2m';
const RESET = '\x1b[0m';
const BLUE = '\x1b[34m';
const GREEN = '\x1b[32m';
const RED = '\x1b[31m';

const SHORT_ARG_KEYS = ['command', 'file_path', 'description', 'query', 'pattern'] as const;
const SHORT_ARG_LIMIT = 48;

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function shortArg(input: unknown): string {
  if (!isRecord(input)) {
    return '';
  }
  for (const key of SHORT_ARG_KEYS) {
    const value = input[key];
    if (typeof value === 'string' && value !== '') {
      return value.length > SHORT_ARG_LIMIT ? `${value.slice(0, SHORT_ARG_LIMIT - 1)}…` : value;
    }
  }
  return '';
}

/**
 * The fake terminal text a scenario event adds to a session's output buffer.
 * Every line ends with `\r\n`; colours are ANSI SGR codes.
 */
export function terminalLinesFor(event: CrucibleEvent): string {
  switch (event.kind) {
    case 'session.start': {
      const data = sessionEventData(event);
      const prompt = `${DIM}~/example-project $ claude${RESET}\r\n`;
      const banner =
        data.model === undefined
          ? `${DIM}Claude Code · via hub${RESET}\r\n`
          : `${DIM}Claude Code · ${data.model} · via hub${RESET}\r\n`;
      return prompt + banner;
    }
    case 'prompt': {
      const prompt = promptEventData(event).prompt;
      if (prompt === undefined) {
        return '';
      }
      return `${BLUE}>${RESET} ${prompt}\r\n`;
    }
    case 'tool.start': {
      const data = toolEventData(event);
      if (data.tool === undefined) {
        return '';
      }
      const arg = shortArg(data.input);
      const line = arg === '' ? data.tool : `${data.tool} ${arg}`;
      return `${GREEN}●${RESET} ${line}\r\n`;
    }
    case 'tool.end': {
      const data = toolEventData(event);
      if (data.error === undefined) {
        return '';
      }
      return `${RED}  └ failed${RESET}\r\n`;
    }
    case 'turn.end': {
      const message = turnEndEventData(event).last_assistant_message;
      if (message === undefined) {
        return '';
      }
      return `${message}\r\n`;
    }
    default:
      return '';
  }
}

export interface TerminalSize {
  readonly cols: number;
  readonly rows: number;
}

export interface MockTerminalHost {
  readonly session: string;
  schedule(delayMs: number, run: () => void): void;
  buffer(): string;
  endedExit(): TerminalExit | null;
  registerChannel(channel: MockTerminalChannel): void;
  registerOpen(channel: MockTerminalChannel): void;
  unregister(channel: MockTerminalChannel): void;
  openCount(): number;
  notifyViews(): void;
}

function isPrintable(char: string): boolean {
  const code = char.codePointAt(0) ?? 0;
  return code >= 0x20 && code !== 0x7f;
}

export class MockTerminalChannel implements TerminalChannel {
  readonly session: string;

  private currentState: TerminalState = 'attaching';
  private readonly outputListeners = new Set<(data: string | Uint8Array) => void>();
  private readonly stateListeners = new Set<(state: TerminalState) => void>();
  private readonly exitListeners = new Set<(exit: TerminalExit) => void>();
  private readonly viewListeners = new Set<(views: number) => void>();
  private outputQueue = '';
  private typedLine = '';
  private size: TerminalSize | null = null;
  private readonly host: MockTerminalHost;

  constructor(host: MockTerminalHost) {
    this.host = host;
    this.session = host.session;
    host.registerChannel(this);
    host.schedule(0, () => {
      this.attach();
    });
  }

  state(): TerminalState {
    return this.currentState;
  }

  error(): string | null {
    return null;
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
    return 1 + this.host.openCount();
  }

  write(data: string): void {
    if (this.currentState !== 'open') {
      return;
    }
    let echo = '';
    for (const char of data) {
      if (char === '\r') {
        echo += `\r\n${DIM}(mock) sent to the agent: ${this.typedLine}${RESET}\r\n`;
        this.typedLine = '';
      } else if (char === '\x7f') {
        echo += '\b \b';
        if (this.typedLine.length > 0) {
          this.typedLine = this.typedLine.slice(0, -1);
        }
      } else if (isPrintable(char)) {
        echo += char;
        this.typedLine += char;
      }
    }
    if (echo !== '') {
      this.deliverOutput(echo);
    }
  }

  resize(cols: number, rows: number): void {
    if (!Number.isInteger(cols) || !Number.isInteger(rows) || cols < 1 || rows < 1) {
      return;
    }
    this.size = { cols, rows };
  }

  lastSize(): TerminalSize | null {
    return this.size;
  }

  close(): void {
    if (this.currentState === 'closed') {
      return;
    }
    const wasOpen = this.currentState === 'open';
    this.setState('closed');
    this.host.unregister(this);
    if (wasOpen) {
      this.host.notifyViews();
    }
  }

  pushOutput(data: string): void {
    if (this.currentState !== 'open') {
      return;
    }
    this.deliverOutput(data);
  }

  pushExit(exit: TerminalExit): void {
    if (this.currentState !== 'open') {
      return;
    }
    this.setState('exited');
    this.host.unregister(this);
    for (const listener of [...this.exitListeners]) {
      listener(exit);
    }
    this.host.notifyViews();
  }

  notifyViews(views: number): void {
    for (const listener of [...this.viewListeners]) {
      listener(views);
    }
  }

  private attach(): void {
    if (this.currentState !== 'attaching') {
      return;
    }
    this.setState('open');
    this.host.registerOpen(this);
    const buffer = this.host.buffer();
    if (buffer !== '') {
      this.deliverOutput(buffer);
    }
    this.host.notifyViews();
    const exit = this.host.endedExit();
    if (exit !== null) {
      this.pushExit(exit);
    }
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

  private deliverOutput(data: string): void {
    if (this.outputListeners.size === 0) {
      this.outputQueue = appendOutput(this.outputQueue, data);
      return;
    }
    for (const listener of [...this.outputListeners]) {
      listener(data);
    }
  }
}
