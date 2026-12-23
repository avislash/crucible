import type { ITheme } from '@xterm/xterm';
import { tokens } from '../styles/tokens';

/**
 * PROVISIONAL terminal palette. It maps the app's design tokens onto xterm's
 * ANSI slots; revisit when the owner's terminal design defines its own colours.
 */
export function terminalTheme(): ITheme {
  const color = tokens.color;
  return {
    background: color.bgPanel,
    foreground: color.textSecondary,
    cursor: color.text,
    cursorAccent: color.bgPanel,
    selectionBackground: color.bgSelected,
    black: color.bgTerminal,
    red: color.danger,
    green: color.ok,
    yellow: color.warn,
    blue: color.link,
    magenta: color.kindSpark,
    cyan: color.kindMcp,
    white: color.text,
    brightBlack: color.textMuted,
    brightRed: color.dangerText,
    brightGreen: color.ok,
    brightYellow: color.warnFg,
    brightBlue: color.linkHover,
    brightMagenta: color.kindSpark,
    brightCyan: color.kindMcp,
    brightWhite: color.text,
  };
}
