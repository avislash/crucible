/// <reference types="node" />
import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';

function read(relativePath: string): string {
  return readFileSync(new URL(relativePath, import.meta.url), 'utf8');
}

// The built-output test touched a cold Vite cache on its first run in a fresh
// copy; give it room well beyond the default timeout.
const BUILD_TEST_TIMEOUT_MS = 30_000;

const CSP_HEADER =
  "default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'";

describe('Content Security Policy', () => {
  it('documents the exact header the hub must send', () => {
    const document = read('../CSP.md');
    expect(document).toContain(`Content-Security-Policy: ${CSP_HEADER}`);
  });

  it(
    'builds an index.html with no inline scripts or styles',
    () => {
      const html = read('../dist/index.html');
      const scripts = [...html.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)];

      expect(scripts.length).toBeGreaterThan(0);
      for (const [, attributes, body] of scripts) {
        expect(attributes).toMatch(/\bsrc="[^"]+"/);
        expect(body?.trim() ?? '').toBe('');
      }

      expect(html).not.toMatch(/<style\b/i);
      expect(html).not.toMatch(/\sstyle\s*=/i);
      expect(html).not.toMatch(/\son[a-z]+\s*=/i);
    },
    BUILD_TEST_TIMEOUT_MS,
  );

  it('keeps the source index.html free of inline scripts and styles', () => {
    const html = read('../index.html');
    expect(html).not.toMatch(/<style\b/i);
    expect(html).not.toMatch(/\sstyle\s*=/i);
    expect(html).not.toMatch(/<script\b(?![^>]*\bsrc=)[^>]*>/i);
  });
});
