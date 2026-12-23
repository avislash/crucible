import { beforeEach, describe, expect, it } from 'vitest';
import {
  CLEARED_FAILURES_STORAGE_KEY,
  DISMISSED_FAILURE_LIMIT,
  clearAllClearedFailuresForTests,
  clearFailuresUpTo,
  dismissFailure,
  getClearedFailureState,
  isFailureSeen,
  reloadClearedFailuresForTests,
  restoreFailure,
} from './clearedFailures';

beforeEach(() => {
  localStorage.clear();
  clearAllClearedFailuresForTests();
});

describe('cleared failure storage', () => {
  it('reads the legacy clear-point format', () => {
    localStorage.setItem(
      CLEARED_FAILURES_STORAGE_KEY,
      JSON.stringify({ 'agent:cs_aaaaaaaaaaaaaaaa': { ts: 1_000, id: 'evt_a' } }),
    );
    reloadClearedFailuresForTests();

    const state = getClearedFailureState();
    expect(state.points['agent:cs_aaaaaaaaaaaaaaaa']).toEqual({ ts: 1_000, id: 'evt_a' });
    expect(state.dismissed.size).toBe(0);
  });

  it('dismisses and restores one failure id and persists it', () => {
    dismissFailure('evt_one');

    expect(getClearedFailureState().dismissed.has('evt_one')).toBe(true);
    expect(localStorage.getItem(CLEARED_FAILURES_STORAGE_KEY)).toContain('evt_one');

    reloadClearedFailuresForTests();
    expect(getClearedFailureState().dismissed.has('evt_one')).toBe(true);

    restoreFailure('evt_one');
    expect(getClearedFailureState().dismissed.has('evt_one')).toBe(false);
    reloadClearedFailuresForTests();
    expect(getClearedFailureState().dismissed.has('evt_one')).toBe(false);
  });

  it('keeps the newest 5,000 dismissed ids', () => {
    const existing = Array.from({ length: DISMISSED_FAILURE_LIMIT }, (_, index) => `evt_${index}`);
    localStorage.setItem(
      CLEARED_FAILURES_STORAGE_KEY,
      JSON.stringify({ clears: {}, dismissed: existing }),
    );
    reloadClearedFailuresForTests();

    dismissFailure('evt_newest');

    const state = getClearedFailureState();
    expect(state.dismissed.size).toBe(DISMISSED_FAILURE_LIMIT);
    expect(state.dismissed.has('evt_0')).toBe(false);
    expect(state.dismissed.has('evt_1')).toBe(true);
    expect(state.dismissed.has('evt_newest')).toBe(true);
    const raw = localStorage.getItem(CLEARED_FAILURES_STORAGE_KEY) ?? '';
    const parsed = JSON.parse(raw) as { readonly dismissed?: readonly string[] };
    expect(parsed.dismissed).toContain('evt_newest');
    expect(parsed.dismissed).toContain(`evt_${DISMISSED_FAILURE_LIMIT - 1}`);
  });

  it('keeps dismissed ids next to node clear points', () => {
    clearFailuresUpTo('agent:cs_aaaaaaaaaaaaaaaa', 2_000, 'evt_b');
    dismissFailure('evt_c');

    const state = getClearedFailureState();
    expect(state.points['agent:cs_aaaaaaaaaaaaaaaa']).toEqual({ ts: 2_000, id: 'evt_b' });
    expect(state.dismissed.has('evt_c')).toBe(true);
    expect(
      isFailureSeen(1_000, 'evt_a', state.points['agent:cs_aaaaaaaaaaaaaaaa'], state.dismissed),
    ).toBe(true);
    expect(isFailureSeen(3_000, 'evt_c', undefined, state.dismissed)).toBe(true);
    expect(isFailureSeen(3_000, 'evt_d', undefined, state.dismissed)).toBe(false);
  });
});
