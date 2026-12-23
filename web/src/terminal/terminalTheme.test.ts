import { describe, expect, it } from 'vitest';
import { tokens } from '../styles/tokens';
import { terminalTheme } from './terminalTheme';

describe('terminalTheme', () => {
  it('maps every ANSI slot onto a design token', () => {
    const theme = terminalTheme();

    expect(theme.background).toBe(tokens.color.bgPanel);
    expect(theme.foreground).toBe(tokens.color.textSecondary);
    expect(theme.cursor).toBe(tokens.color.text);
    expect(theme.cursorAccent).toBe(tokens.color.bgPanel);
    expect(theme.selectionBackground).toBe(tokens.color.bgSelected);
    expect(theme.black).toBe(tokens.color.bgTerminal);
    expect(theme.red).toBe(tokens.color.danger);
    expect(theme.green).toBe(tokens.color.ok);
    expect(theme.yellow).toBe(tokens.color.warn);
    expect(theme.blue).toBe(tokens.color.link);
    expect(theme.magenta).toBe(tokens.color.kindSpark);
    expect(theme.cyan).toBe(tokens.color.kindMcp);
    expect(theme.white).toBe(tokens.color.text);
    expect(theme.brightBlack).toBe(tokens.color.textMuted);
    expect(theme.brightRed).toBe(tokens.color.dangerText);
    expect(theme.brightGreen).toBe(tokens.color.ok);
    expect(theme.brightYellow).toBe(tokens.color.warnFg);
    expect(theme.brightBlue).toBe(tokens.color.linkHover);
    expect(theme.brightMagenta).toBe(tokens.color.kindSpark);
    expect(theme.brightCyan).toBe(tokens.color.kindMcp);
    expect(theme.brightWhite).toBe(tokens.color.text);
  });

  it('defines every key', () => {
    const theme = terminalTheme();

    for (const [key, value] of Object.entries(theme)) {
      expect(value, key).toBeTypeOf('string');
      expect(value, key).not.toBe('');
    }
  });
});
