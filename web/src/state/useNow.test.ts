import { act, render, screen } from '@testing-library/react';
import { createElement, type ReactElement } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { useNow } from './useNow';

const BASE_TIME = Date.parse('2026-11-24T14:00:00.000Z');

function Probe(): ReactElement {
  const now = useNow();
  return createElement('span', { 'data-testid': 'now' }, now);
}

function shownNow(): string {
  return screen.getByTestId('now').textContent;
}

describe('useNow', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(BASE_TIME));
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('advances the value with the timer chain', () => {
    render(createElement(Probe));
    expect(shownNow()).toBe(String(BASE_TIME));

    act(() => {
      vi.advanceTimersByTime(1000);
    });
    expect(shownNow()).toBe(String(BASE_TIME + 1000));

    act(() => {
      vi.advanceTimersByTime(2000);
    });
    expect(shownNow()).toBe(String(BASE_TIME + 3000));
  });

  it('clears every timer on unmount', () => {
    const { unmount } = render(createElement(Probe));
    expect(vi.getTimerCount()).toBeGreaterThan(0);

    unmount();
    expect(vi.getTimerCount()).toBe(0);
  });
});
