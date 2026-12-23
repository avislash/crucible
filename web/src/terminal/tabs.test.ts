import { describe, expect, it } from 'vitest';
import { openTabs, selectTabId, tabsEqual, type SessionInfo, type TerminalTab } from './tabs';

function session(
  id: string,
  active: boolean,
  label = id,
  machine = 'laptop',
  allowed = true,
): SessionInfo {
  return { id, label, machine, active, allowed };
}

function tab(id: string, ended: boolean, allowed = true): TerminalTab {
  return { id, label: id, machine: 'laptop', ended, allowed };
}

describe('openTabs', () => {
  it('keeps one tab per active session in order of first appearance', () => {
    const tabs = openTabs(
      [],
      [session('a', true), session('b', true), session('c', true)],
      new Set(),
    );

    expect(tabs.map((entry) => entry.id)).toEqual(['a', 'b', 'c']);
    expect(tabs.every((entry) => !entry.ended)).toBe(true);
  });

  it('keeps an ended tab until the user closes it', () => {
    const previous = [tab('a', false), tab('b', false)];
    const tabs = openTabs(previous, [session('a', false), session('b', true)], new Set());

    expect(tabs.map((entry) => entry.id)).toEqual(['a', 'b']);
    expect(tabs[0]?.ended).toBe(true);
    expect(tabs[1]?.ended).toBe(false);
  });

  it('does not reopen a tab the user closed for an ended session', () => {
    const previous = [tab('a', false)];
    const tabs = openTabs(previous, [session('a', false)], new Set(['a']));

    expect(tabs).toEqual([]);
  });

  it('gives a session that becomes active again a tab even if it was closed', () => {
    const tabs = openTabs([], [session('a', true)], new Set(['a']));

    expect(tabs.map((entry) => entry.id)).toEqual(['a']);
    expect(tabs[0]?.ended).toBe(false);
  });

  it('updates the label and machine from the session', () => {
    const tabs = openTabs([], [session('a', true, 'claude', 'spark-01')], new Set());

    expect(tabs[0]).toEqual({
      id: 'a',
      label: 'claude',
      machine: 'spark-01',
      ended: false,
      allowed: true,
    });
  });
});

describe('selectTabId', () => {
  it('keeps a selected tab that still exists', () => {
    expect(selectTabId([tab('a', false), tab('b', false)], 'b')).toBe('b');
  });

  it('falls back to the first tab when the selection is gone', () => {
    expect(selectTabId([tab('a', false), tab('b', false)], 'gone')).toBe('a');
  });

  it('returns null when there are no tabs', () => {
    expect(selectTabId([], null)).toBeNull();
    expect(selectTabId([], 'a')).toBeNull();
  });
});

describe('tabsEqual', () => {
  it('compares every field', () => {
    expect(tabsEqual([tab('a', false)], [tab('a', false)])).toBe(true);
    expect(tabsEqual([tab('a', false)], [tab('a', true)])).toBe(false);
    expect(tabsEqual([tab('a', false)], [tab('b', false)])).toBe(false);
    expect(tabsEqual([tab('a', false)], [tab('a', false, false)])).toBe(false);
    expect(tabsEqual([tab('a', false)], [])).toBe(false);
  });
});
