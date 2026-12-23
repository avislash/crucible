import type { HubFailure } from '../api/client';

/** The board's error line, filled with the attempts the hub reported. */
export function invalidMessage(attemptsLeft: number): string {
  const attempts = Math.max(0, Math.floor(attemptsLeft));
  const noun = attempts === 1 ? 'attempt' : 'attempts';
  return `That username and password don't match. ${attempts} ${noun} left before a 5-minute lockout.`;
}

/** A lockout message with the remaining whole minutes. */
export function lockedMessage(retryAfterSeconds: number): string {
  const minutes = Math.max(1, Math.ceil(retryAfterSeconds / 60));
  const noun = minutes === 1 ? 'minute' : 'minutes';
  return `Too many attempts. Try again in ${minutes} ${noun}.`;
}

export function failureMessage(failure: HubFailure): string {
  switch (failure.kind) {
    case 'invalid':
      return invalidMessage(failure.attemptsLeft);
    case 'locked':
      return lockedMessage(failure.retryAfterSeconds);
    case 'unauthorized':
      return 'Your session has ended. Sign in again.';
    default:
      return "Can't reach the hub. Check your connection and try again.";
  }
}
