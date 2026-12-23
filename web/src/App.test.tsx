import { render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from './App';
import { setMediaQueryMatches } from './test/setup';

describe('App', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    setMediaQueryMatches('(max-width: 767.98px)', false);
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('renders with the real hub client and unmounts cleanly', () => {
    const { unmount } = render(<App />);

    expect(screen.getByRole('region', { name: 'Hardware' })).toBeInTheDocument();
    expect(screen.getByRole('region', { name: 'Agent terminals' })).toBeInTheDocument();

    unmount();

    expect(screen.queryByRole('region', { name: 'Hardware' })).not.toBeInTheDocument();
  });
});
