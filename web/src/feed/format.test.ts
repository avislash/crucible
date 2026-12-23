import { describe, expect, it } from 'vitest';
import {
  formatClock,
  formatCompactTokens,
  formatDuration,
  formatGap,
  formatTokens,
} from './format';

describe('formatClock', () => {
  it('formats a UTC timestamp as HH:MM:SS', () => {
    expect(formatClock('2026-11-24T14:02:12.345Z', 'UTC')).toBe('14:02:12');
  });

  it('honours a timestamp offset', () => {
    expect(formatClock('2026-11-24T14:02:12.345+05:30', 'UTC')).toBe('08:32:12');
  });

  it('returns an empty string for an invalid timestamp', () => {
    expect(formatClock('not-a-timestamp', 'UTC')).toBe('');
  });
});

describe('formatDuration', () => {
  it('uses seconds with one decimal below a minute', () => {
    expect(formatDuration(400)).toBe('0.4s');
    expect(formatDuration(2100)).toBe('2.1s');
    expect(formatDuration(59_900)).toBe('59.9s');
  });

  it('uses minutes and padded seconds at a minute or more', () => {
    expect(formatDuration(60_000)).toBe('1m 00s');
    expect(formatDuration(65_000)).toBe('1m 05s');
    expect(formatDuration(720_000)).toBe('12m 00s');
  });
});

describe('formatTokens', () => {
  it('formats small counts as integers', () => {
    expect(formatTokens(0)).toBe('0');
    expect(formatTokens(999)).toBe('999');
  });

  it('formats thousands and millions with one decimal', () => {
    expect(formatTokens(2444)).toBe('2.4k');
    expect(formatTokens(18_200)).toBe('18.2k');
    expect(formatTokens(1_000_000)).toBe('1.0M');
    expect(formatTokens(1_500_000)).toBe('1.5M');
  });

  it('formats billions with one decimal', () => {
    expect(formatTokens(1_000_000_000)).toBe('1.0B');
    expect(formatTokens(2_400_000_000)).toBe('2.4B');
  });
});

describe('formatCompactTokens', () => {
  it('drops a trailing zero decimal but keeps useful precision', () => {
    expect(formatCompactTokens(0)).toBe('0');
    expect(formatCompactTokens(999)).toBe('999');
    expect(formatCompactTokens(2444)).toBe('2.4k');
    expect(formatCompactTokens(2_400_000)).toBe('2.4M');
    expect(formatCompactTokens(731_000_000)).toBe('731M');
    expect(formatCompactTokens(1_500_000_000)).toBe('1.5B');
  });
});

describe('formatGap', () => {
  it('reports minutes for spans of a minute or more', () => {
    expect(
      formatGap({
        dropped: 12,
        from: '2026-11-24T14:00:00.000Z',
        to: '2026-11-24T14:03:00.000Z',
        reason: 'queue',
      }),
    ).toBe('~3 min of events lost');
  });

  it('reports seconds for spans below a minute', () => {
    expect(
      formatGap({
        from: '2026-11-24T14:00:00.000Z',
        to: '2026-11-24T14:00:30.000Z',
      }),
    ).toBe('~30 s of events lost');
  });

  it('falls back to dropped counts and then plain text', () => {
    expect(formatGap({ dropped: 5 })).toBe('5 events lost');
    expect(formatGap({})).toBe('events lost');
    expect(formatGap({ from: 'bad', to: 'bad', dropped: 5 })).toBe('5 events lost');
  });

  it('formats unrecorded model calls per cause and strips a machine suffix', () => {
    expect(
      formatGap({ reason: 'unrecorded', cause: 'missing_token', count: 50 }, 'laptop|unknown'),
    ).toBe('model call not recorded · crucible service on laptop needs a restart or update · ×50');
    expect(
      formatGap({ reason: 'unrecorded', cause: 'invalid_token', count: 2 }, 'laptop|unknown'),
    ).toBe('model call not recorded · machine token not accepted · ×2');
    expect(formatGap({ reason: 'unrecorded', cause: 'revoked', count: 3 }, 'laptop')).toBe(
      'model call not recorded · machine was revoked · ×3',
    );
    expect(formatGap({ reason: 'unrecorded', cause: 'internal_token', count: 4 }, 'laptop')).toBe(
      "model call not recorded · sent with the hub's own token · ×4",
    );
    expect(formatGap({ reason: 'unrecorded', cause: 'lookup_error', count: 5 }, 'laptop')).toBe(
      'model call not recorded · hub could not check the token · ×5',
    );
  });

  it('explains missing_token calls from an unknown machine as a client without a token', () => {
    expect(formatGap({ reason: 'unrecorded', cause: 'missing_token', count: 1 }, 'unknown')).toBe(
      'model call not recorded · a client without a machine token called the gateway · ×1',
    );
    expect(formatGap({ reason: 'unrecorded', cause: 'missing_token', count: 1 }, 'laptop')).toBe(
      'model call not recorded · crucible service on laptop needs a restart or update · ×1',
    );
  });

  it('renders an unrecorded gap with no optional fields', () => {
    expect(formatGap({ reason: 'unrecorded' }, 'laptop|unknown')).toBe(
      'model call not recorded · cause unknown',
    );
  });
});
