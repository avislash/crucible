import { describe, expect, it } from 'vitest';
import { MAX_SESSION_FOLDER_LENGTH, harnessDisplayName, sessionLabel } from './sessionLabel';

describe('sessionLabel', () => {
  it('uses the project folder and the short session id', () => {
    expect(
      sessionLabel('cs_3f2a0123456789ab', '/home/avi/repos/forge/crucible', 'claude-code'),
    ).toBe('crucible · 3f2a');
    expect(
      sessionLabel('cc_9c1d0000-0000-4000-8000-000000000001', '/work/app', 'claude-code'),
    ).toBe('app · 9c1d');
  });

  it('ignores a trailing slash and understands Windows paths', () => {
    expect(sessionLabel('cs_3f2a0123456789ab', '/work/crucible/', 'claude-code')).toBe(
      'crucible · 3f2a',
    );
    expect(sessionLabel('cs_3f2a0123456789ab', 'C:\\work\\crucible', 'claude-code')).toBe(
      'crucible · 3f2a',
    );
  });

  it('falls back to the harness name when there is no cwd', () => {
    expect(sessionLabel('cs_3f2a0123456789ab', undefined, 'claude-code')).toBe(
      'Claude Code · 3f2a',
    );
    expect(sessionLabel('cs_3f2a0123456789ab', undefined, 'hermes')).toBe('Hermes · 3f2a');
    expect(sessionLabel('cs_3f2a0123456789ab', undefined, '')).toBe('Agent · 3f2a');
  });

  it('falls back to the harness name for the root folder', () => {
    expect(sessionLabel('cs_3f2a0123456789ab', '/', 'claude-code')).toBe('Claude Code · 3f2a');
    expect(sessionLabel('cs_3f2a0123456789ab', '///', 'hermes')).toBe('Hermes · 3f2a');
  });

  it('truncates a long folder name with an ellipsis', () => {
    const label = sessionLabel(
      'cs_3f2a0123456789ab',
      '/work/a-very-long-project-folder-name',
      'claude-code',
    );
    expect(MAX_SESSION_FOLDER_LENGTH).toBe(16);
    expect(label).toBe('a-very-long-pro… · 3f2a');
    expect(label).toContain('…');
    expect(label.length).toBeLessThan('a-very-long-project-folder-name · 3f2a'.length);
  });

  it('display names harnesses consistently', () => {
    expect(harnessDisplayName('claude-code')).toBe('Claude Code');
    expect(harnessDisplayName('hermes')).toBe('Hermes');
    expect(harnessDisplayName('')).toBe('Agent');
    expect(harnessDisplayName('other')).toBe('Other');
  });
});
