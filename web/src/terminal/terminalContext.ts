import { createContext } from 'react';

export interface TerminalLike {
  open(el: HTMLElement): void;
  write(data: string | Uint8Array): void;
  onData(cb: (data: string) => void): { dispose(): void };
  fit(): { cols: number; rows: number } | null;
  focus(): void;
  dispose(): void;
}

/**
 * Tests and embeds can provide a factory. A null value means the view loads
 * xterm lazily the first time a terminal is shown.
 */
export const TerminalFactoryContext = createContext<(() => TerminalLike) | null>(null);
