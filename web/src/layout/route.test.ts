import { describe, expect, it } from 'vitest';
import { href, parseRoute } from './route';

describe('route parsing', () => {
  it('parses the home route from empty and root hashes', () => {
    expect(parseRoute('')).toEqual({ name: 'home' });
    expect(parseRoute('#')).toEqual({ name: 'home' });
    expect(parseRoute('#/')).toEqual({ name: 'home' });
  });

  it('parses the approvals route', () => {
    expect(parseRoute('#/approvals')).toEqual({ name: 'approvals' });
  });

  it('parses the sessions route', () => {
    expect(parseRoute('#/sessions')).toEqual({ name: 'sessions' });
    expect(parseRoute('#/sessions/')).toEqual({ name: 'sessions' });
  });

  it('parses a valid cs_ session route', () => {
    expect(parseRoute('#/sessions/cs_0123456789abcdef')).toEqual({
      name: 'session',
      id: 'cs_0123456789abcdef',
    });
  });

  it('parses a valid cc_ session route', () => {
    expect(parseRoute('#/sessions/cc_00000000-0000-4000-8000-000000000001')).toEqual({
      name: 'session',
      id: 'cc_00000000-0000-4000-8000-000000000001',
    });
  });

  it('falls back to sessions for an invalid session id', () => {
    expect(parseRoute('#/sessions/not-a-session')).toEqual({ name: 'sessions' });
    expect(parseRoute('#/sessions/cs_0123456789ABCDEF')).toEqual({ name: 'sessions' });
  });

  it('parses the machines route', () => {
    expect(parseRoute('#/machines')).toEqual({ name: 'machines' });
  });

  it('parses the login route', () => {
    expect(parseRoute('#/login')).toEqual({ name: 'login' });
    expect(parseRoute('#login')).toEqual({ name: 'login' });
    expect(parseRoute('#/login/extra')).toEqual({ name: 'home' });
  });

  it('falls back to home for unknown hashes', () => {
    expect(parseRoute('#/unknown')).toEqual({ name: 'home' });
    expect(parseRoute('#/sessions/cs_0123456789abcdef/extra')).toEqual({ name: 'home' });
    expect(parseRoute('#/approvals/extra')).toEqual({ name: 'home' });
  });

  it('builds hrefs for every route', () => {
    expect(href({ name: 'home' })).toBe('#/');
    expect(href({ name: 'approvals' })).toBe('#/approvals');
    expect(href({ name: 'sessions' })).toBe('#/sessions');
    expect(href({ name: 'session', id: 'cs_0123456789abcdef' })).toBe(
      '#/sessions/cs_0123456789abcdef',
    );
    expect(href({ name: 'machines' })).toBe('#/machines');
    expect(href({ name: 'login' })).toBe('#/login');
  });
});
