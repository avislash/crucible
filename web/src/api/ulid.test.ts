import { describe, expect, it } from 'vitest';
import { createUlidFactory, decodeUlidTime, newEventId } from './ulid';

const ULID_PATTERN = /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/i;

describe('ULID', () => {
  it('creates 26-character Crockford base32 identifiers', () => {
    const factory = createUlidFactory(
      () => 0.5,
      () => 1700000000000,
    );
    for (let index = 0; index < 100; index += 1) {
      expect(factory()).toMatch(ULID_PATTERN);
    }
  });

  it('decodes the timestamp back to now()', () => {
    const now = 1700000000123;
    const ulid = createUlidFactory(
      () => 0.25,
      () => now,
    )();
    expect(decodeUlidTime(ulid)).toBe(now);
  });

  it('is strictly increasing for 1000 identifiers in the same millisecond', () => {
    const factory = createUlidFactory(
      () => 0.123,
      () => 1700000000000,
    );
    const ids: string[] = [];
    for (let index = 0; index < 1000; index += 1) {
      ids.push(factory());
    }

    for (let index = 1; index < ids.length; index += 1) {
      const previous = ids[index - 1];
      const current = ids[index];
      expect(previous).toBeDefined();
      expect(current).toBeDefined();
      if (previous !== undefined && current !== undefined) {
        expect(current > previous).toBe(true);
      }
    }
  });

  it('produces event ids with the evt_ prefix', () => {
    expect(newEventId()).toMatch(/^evt_[0-7][0-9A-HJKMNP-TV-Z]{25}$/i);
  });

  it('uses fresh randomness for a new millisecond', () => {
    let now = 1700000000000;
    const factory = createUlidFactory(
      () => 0.75,
      () => now,
    );
    const first = factory();
    now += 1;
    const second = factory();
    expect(first.slice(0, 10)).not.toBe(second.slice(0, 10));
    expect(decodeUlidTime(second)).toBe(now);
  });
});
