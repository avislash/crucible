import { describe, expect, it } from 'vitest';
import { failureMessage, invalidMessage, lockedMessage } from './derive';

describe('login messages', () => {
  it('fills the board error with the attempts left', () => {
    expect(invalidMessage(4)).toBe(
      "That username and password don't match. 4 attempts left before a 5-minute lockout.",
    );
    expect(invalidMessage(1)).toBe(
      "That username and password don't match. 1 attempt left before a 5-minute lockout.",
    );
    expect(invalidMessage(0)).toBe(
      "That username and password don't match. 0 attempts left before a 5-minute lockout.",
    );
  });

  it('rounds the lockout up to whole minutes', () => {
    expect(lockedMessage(300)).toBe('Too many attempts. Try again in 5 minutes.');
    expect(lockedMessage(61)).toBe('Too many attempts. Try again in 2 minutes.');
    expect(lockedMessage(30)).toBe('Too many attempts. Try again in 1 minute.');
    expect(lockedMessage(0)).toBe('Too many attempts. Try again in 1 minute.');
  });

  it('maps typed failures to a message', () => {
    expect(failureMessage({ kind: 'invalid', attemptsLeft: 2 })).toBe(
      "That username and password don't match. 2 attempts left before a 5-minute lockout.",
    );
    expect(failureMessage({ kind: 'locked', retryAfterSeconds: 120 })).toBe(
      'Too many attempts. Try again in 2 minutes.',
    );
    expect(failureMessage({ kind: 'unauthorized' })).toBe('Your session has ended. Sign in again.');
    expect(failureMessage({ kind: 'network' })).toBe(
      "Can't reach the hub. Check your connection and try again.",
    );
    expect(failureMessage({ kind: 'name_taken' })).toBe(
      "Can't reach the hub. Check your connection and try again.",
    );
  });
});
