/// <reference types="node" />
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import process from 'node:process';
import { describe, expect, it } from 'vitest';
import { tokens } from './tokens';

function channel(value: number): number {
  const scaled = value / 255;
  return scaled <= 0.04045 ? scaled / 12.92 : Math.pow((scaled + 0.055) / 1.055, 2.4);
}

function luminance(hex: string): number {
  const value = hex.replace('#', '');
  const red = Number.parseInt(value.slice(0, 2), 16);
  const green = Number.parseInt(value.slice(2, 4), 16);
  const blue = Number.parseInt(value.slice(4, 6), 16);
  return 0.2126 * channel(red) + 0.7152 * channel(green) + 0.0722 * channel(blue);
}

function contrast(left: string, right: string): number {
  const a = luminance(left);
  const b = luminance(right);
  return (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
}

function machineRowCss(): string {
  return readFileSync(resolve(process.cwd(), 'src/machines/MachineRow.module.css'), 'utf8');
}

describe('terminal access switch contrast', () => {
  it('meets 3:1 for the switch parts against their neighbours', () => {
    // Off track against the panel, and the thumb against the off track.
    expect(contrast(tokens.color.borderStrong, tokens.color.bgPanel)).toBeGreaterThanOrEqual(3);
    expect(contrast(tokens.color.text, tokens.color.borderStrong)).toBeGreaterThanOrEqual(3);

    // On track against the panel, and the thumb against the on track.
    expect(contrast(tokens.color.ok, tokens.color.bgPanel)).toBeGreaterThanOrEqual(3);
    expect(contrast(tokens.color.bgApp, tokens.color.ok)).toBeGreaterThanOrEqual(3);
  });

  it('meets 4.5:1 for the Off and On labels', () => {
    expect(contrast(tokens.color.textSecondary, tokens.color.bgPanel)).toBeGreaterThanOrEqual(4.5);
    expect(contrast(tokens.color.ok, tokens.color.bgPanel)).toBeGreaterThanOrEqual(4.5);
  });

  it('uses those tokens and a focus ring in the switch styles', () => {
    const css = machineRowCss();
    expect(css).toContain('background: var(--border-strong);');
    expect(css).toContain('background: var(--ok);');
    expect(css).toContain('background: var(--text);');
    expect(css).toContain('background: var(--bg-app);');
    expect(css).toContain('.terminalToggle:focus-visible');
    expect(css).toContain('outline: 2px solid var(--link);');
  });
});
