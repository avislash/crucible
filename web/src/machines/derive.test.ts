import { describe, expect, it } from 'vitest';
import type { PairedMachine } from '../api/client';
import {
  capabilitiesFor,
  formatCountdown,
  machineActionError,
  pairedDate,
  pairOutcome,
  seenState,
  sortMachines,
  visibleMachines,
} from './derive';

const NOW = Date.parse('2026-12-11T14:00:00.000Z');

function at(offsetMs: number): string {
  return new Date(NOW - offsetMs).toISOString();
}

function machine(overrides: Partial<PairedMachine> = {}): PairedMachine {
  return {
    id: 1,
    name: 'laptop',
    machine: 'laptop',
    pairedAt: '2026-11-01T10:00:00.000Z',
    lastSeenAt: at(10_000),
    revoked: false,
    internal: false,
    allowedTerminal: true,
    ...overrides,
  };
}

describe('seenState', () => {
  it('shows a machine seen within a minute as fresh', () => {
    expect(seenState(at(0), NOW)).toEqual({ text: 'now', fresh: true });
    expect(seenState(at(59_000), NOW)).toEqual({ text: 'now', fresh: true });
    expect(seenState(at(60_000), NOW)).toEqual({ text: 'now', fresh: true });
  });

  it('shows older machines as amber ages', () => {
    expect(seenState(at(61_000), NOW)).toEqual({ text: '1 min ago', fresh: false });
    expect(seenState(at(3 * 60_000), NOW)).toEqual({ text: '3 min ago', fresh: false });
    expect(seenState(at(2 * 3_600_000), NOW)).toEqual({ text: '2 h ago', fresh: false });
    expect(seenState(at(12 * 86_400_000), NOW)).toEqual({ text: '12 days ago', fresh: false });
    expect(seenState(at(86_400_000), NOW)).toEqual({ text: '1 day ago', fresh: false });
  });

  it('handles a missing or invalid timestamp', () => {
    expect(seenState(null, NOW)).toEqual({ text: 'never', fresh: false });
    expect(seenState('not a date', NOW)).toEqual({ text: 'never', fresh: false });
  });
});

describe('formatCountdown', () => {
  it('counts down in minutes and seconds', () => {
    expect(formatCountdown(new Date(NOW + 288_000).toISOString(), NOW)).toBe('4:48');
    expect(formatCountdown(new Date(NOW + 65_000).toISOString(), NOW)).toBe('1:05');
    expect(formatCountdown(new Date(NOW + 5_000).toISOString(), NOW)).toBe('0:05');
  });

  it('marks an expired or invalid deadline', () => {
    expect(formatCountdown(new Date(NOW).toISOString(), NOW)).toBe('expired');
    expect(formatCountdown(new Date(NOW - 1).toISOString(), NOW)).toBe('expired');
    expect(formatCountdown('not a date', NOW)).toBe('—');
  });
});

describe('capabilitiesFor', () => {
  it('labels work machines as running agents', () => {
    expect(capabilitiesFor(machine())).toEqual([{ label: 'runs agents', tone: 'default' }]);
  });

  it('labels internal machines as internal services', () => {
    expect(capabilitiesFor(machine({ internal: true }))).toEqual([
      { label: 'internal service', tone: 'default' },
    ]);
  });

  it('adds a revoked chip', () => {
    expect(capabilitiesFor(machine({ revoked: true }))).toEqual([
      { label: 'runs agents', tone: 'default' },
      { label: 'revoked', tone: 'danger' },
    ]);
  });
});

describe('pairedDate', () => {
  it('formats the pairing date as YYYY-MM-DD', () => {
    expect(pairedDate('2026-11-01T10:00:00.000Z')).toBe('2026-11-01');
    expect(pairedDate('2026-12-11T23:30:00.000Z')).toBe('2026-12-11');
  });

  it('returns a dash for an invalid date', () => {
    expect(pairedDate('not a date')).toBe('—');
  });
});

describe('visibleMachines', () => {
  it('hides revoked machines by default', () => {
    const live = machine({ name: 'live' });
    const revoked = machine({ name: 'dead', revoked: true });
    expect(visibleMachines([live, revoked], false).map((entry) => entry.name)).toEqual(['live']);
  });

  it('shows live machines before revoked ones when revealing them', () => {
    const liveA = machine({ name: 'live-a' });
    const deadA = machine({ name: 'dead-a', revoked: true });
    const liveB = machine({ name: 'live-b' });
    const deadB = machine({ name: 'dead-b', revoked: true });

    expect(visibleMachines([deadA, liveA, deadB, liveB], true).map((entry) => entry.name)).toEqual([
      'live-a',
      'live-b',
      'dead-a',
      'dead-b',
    ]);
  });

  it('sorts a copy without changing the input order', () => {
    const dead = machine({ name: 'dead', revoked: true });
    const live = machine({ name: 'live' });
    const input = [dead, live];

    expect(sortMachines(input).map((entry) => entry.name)).toEqual(['live', 'dead']);
    expect(input.map((entry) => entry.name)).toEqual(['dead', 'live']);
  });
});

describe('machineActionError', () => {
  it('explains each revoke failure inline', () => {
    expect(machineActionError({ kind: 'unauthorized' }, 'revoke')).toBe(
      'Your session expired. Sign in again.',
    );
    expect(machineActionError({ kind: 'not_found' }, 'revoke')).toBe(
      'This machine is no longer paired.',
    );
    expect(machineActionError({ kind: 'conflict' }, 'revoke')).toBe(
      "Internal machines can't be revoked here.",
    );
    expect(machineActionError({ kind: 'network' }, 'revoke')).toBe(
      "Couldn't revoke the machine. Check the connection and try again.",
    );
  });

  it('explains each terminal-access failure inline', () => {
    expect(machineActionError({ kind: 'unauthorized' }, 'terminal')).toBe(
      'Your session expired. Sign in again.',
    );
    expect(machineActionError({ kind: 'not_found' }, 'terminal')).toBe(
      'This machine is no longer paired.',
    );
    expect(machineActionError({ kind: 'conflict' }, 'terminal')).toBe(
      "Internal machines can't change terminal access.",
    );
    expect(machineActionError({ kind: 'network' }, 'terminal')).toBe(
      "Couldn't change terminal access. Check the connection and try again.",
    );
  });

  it('explains each remove failure inline', () => {
    expect(machineActionError({ kind: 'unauthorized' }, 'remove')).toBe(
      'Your session expired. Sign in again.',
    );
    expect(machineActionError({ kind: 'not_found' }, 'remove')).toBe(
      'This machine is no longer paired.',
    );
    expect(machineActionError({ kind: 'conflict' }, 'remove')).toBe(
      'Only revoked machines can be removed. Revoke it first.',
    );
    expect(machineActionError({ kind: 'forbidden' }, 'remove')).toBe(
      "Internal machines can't be removed.",
    );
    expect(machineActionError({ kind: 'network' }, 'remove')).toBe(
      "Couldn't remove the machine. Check the connection and try again.",
    );
  });

  it('treats forbidden as the same refusal as conflict for revoke and terminal', () => {
    expect(machineActionError({ kind: 'forbidden' }, 'revoke')).toBe(
      "Internal machines can't be revoked here.",
    );
    expect(machineActionError({ kind: 'forbidden' }, 'terminal')).toBe(
      "Internal machines can't change terminal access.",
    );
  });

  it('falls back to a generic message for unexpected failures', () => {
    expect(machineActionError({ kind: 'unknown', status: 500 }, 'revoke')).toBe(
      "Couldn't revoke the machine. Try again.",
    );
    expect(machineActionError({ kind: 'unknown', status: 500 }, 'terminal')).toBe(
      "Couldn't change terminal access. Try again.",
    );
    expect(machineActionError({ kind: 'unknown', status: 500 }, 'remove')).toBe(
      "Couldn't remove the machine. Try again.",
    );
  });
});

describe('pairOutcome', () => {
  it('describes an approval', () => {
    expect(pairOutcome('approved', 'workstation')).toEqual({
      title: 'Paired',
      body: 'workstation can now run agents and report to this hub.',
      tone: 'ok',
    });
  });

  it('describes a rejection', () => {
    expect(pairOutcome('rejected', 'workstation')).toEqual({
      title: 'Rejected',
      body: 'The request was refused; the code can no longer be used.',
      tone: 'danger',
    });
  });
});
