import { describe, expect, it } from 'vitest';
import tokensCss from './tokens.css?raw';
import { contextColor, cssTokens, meterWidth, tokens } from './tokens';

function parseCssVariables(css: string): Map<string, string> {
  const variables = new Map<string, string>();
  const pattern = /--([a-z0-9-]+)\s*:\s*([^;]+);/gi;
  for (const match of css.matchAll(pattern)) {
    const name = match[1];
    const value = match[2];
    if (name !== undefined && value !== undefined) {
      variables.set(`--${name}`, value.trim());
    }
  }
  return variables;
}

function normalize(value: string): string {
  return /^#[0-9a-f]{6}$/i.test(value) ? value.toLowerCase() : value;
}

describe('design tokens', () => {
  it('keeps tokens.css and tokens.ts in sync', () => {
    const cssVariables = parseCssVariables(tokensCss);
    expect(new Set(cssVariables.keys())).toEqual(new Set(Object.keys(cssTokens)));

    for (const [name, cssValue] of cssVariables) {
      const tsValue = cssTokens[name];
      expect(tsValue, name).toBeDefined();
      expect(normalize(tsValue ?? ''), name).toBe(normalize(cssValue));
    }
  });

  it('exposes the owner-provided values through the nested object', () => {
    expect(tokens.color.bgApp).toBe('#0B0E13');
    expect(tokens.color.text).toBe('#E6E9EE');
    expect(tokens.color.kindSpark).toBe('#F2A65A');
    expect(tokens.font.sans).toBe('Inter, system-ui, sans-serif');
    expect(tokens.font.mono).toBe("'JetBrains Mono', monospace");
    expect(tokens.fontSize.fs13).toBe('13px');
    expect(tokens.radius.panel).toBe('10px');
    expect(tokens.space.space8).toBe('8px');
    expect(tokens.motion.blinkDuration).toBe('1.6s');
  });

  it('chooses the context color at the documented thresholds', () => {
    expect(contextColor(0)).toBe('var(--text)');
    expect(contextColor(69)).toBe('var(--text)');
    expect(contextColor(70)).toBe('var(--warn)');
    expect(contextColor(89)).toBe('var(--warn)');
    expect(contextColor(90)).toBe('var(--danger)');
    expect(contextColor(100)).toBe('var(--danger)');
    expect(contextColor(-5)).toBe(contextColor(0));
    expect(contextColor(150)).toBe(contextColor(100));
  });

  it('clamps meter widths to 2..100', () => {
    expect(meterWidth(0)).toBe(2);
    expect(meterWidth(1)).toBe(2);
    expect(meterWidth(2)).toBe(2);
    expect(meterWidth(50)).toBe(50);
    expect(meterWidth(100)).toBe(100);
    expect(meterWidth(120)).toBe(100);
  });
});
