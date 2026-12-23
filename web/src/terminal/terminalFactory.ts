import '@xterm/xterm/css/xterm.css';
import { FitAddon } from '@xterm/addon-fit';
import { Terminal } from '@xterm/xterm';
import { terminalTheme } from './terminalTheme';
import type { TerminalLike } from './terminalContext';

export { TerminalFactoryContext, type TerminalLike } from './terminalContext';

export function createXtermTerminal(): TerminalLike {
  const terminal = new Terminal({
    fontFamily: "'JetBrains Mono', monospace",
    fontSize: 12,
    lineHeight: 1.35,
    cursorBlink: false,
    scrollback: 5000,
    theme: terminalTheme(),
    allowProposedApi: false,
    linkHandler: {
      activate: () => {
        // Terminal output is untrusted; links must never open or navigate anywhere.
      },
    },
  });
  const fitAddon = new FitAddon();
  terminal.loadAddon(fitAddon);

  return {
    open: (el) => {
      terminal.open(el);
    },
    write: (data) => {
      terminal.write(data);
    },
    onData: (cb) => terminal.onData(cb),
    fit: () => {
      const proposed = fitAddon.proposeDimensions();
      if (proposed === undefined) {
        return null;
      }
      fitAddon.fit();
      return { cols: terminal.cols, rows: terminal.rows };
    },
    focus: () => {
      terminal.focus();
    },
    dispose: () => {
      fitAddon.dispose();
      terminal.dispose();
    },
  };
}
