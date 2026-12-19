import { describe, expect, it } from 'vitest';
import { clearStoredToken, consumeLinkToken, hasQueryToken, loadStoredToken, parseDeepLinkPane, saveStoredToken } from './token';

describe('consumeLinkToken', () => {
  it.each([
    ['fragment', 'http://localhost:8080/?view=wide#token=secret123', 'http://localhost:8080/?view=wide'],
    ['legacy query', 'http://localhost:8080/?view=wide&token=secret123#pane', 'http://localhost:8080/?view=wide#pane'],
  ])('removes a %s credential from browser history', (_name, href, cleanHref) => {
    const location = { href } as Location;
    const state = { existing: true };
    const calls: unknown[][] = [];
    const history = {
      state,
      replaceState: (...args: unknown[]) => calls.push(args),
    } as unknown as History;

    expect(consumeLinkToken(location, history)).toBe('secret123');
    expect(calls).toEqual([[state, '', cleanHref]]);
    expect(JSON.stringify(calls)).not.toContain('secret123');
  });
});

describe('parseDeepLinkPane', () => {
  it('parses positive numeric pane IDs and ignores invalid values', () => {
    expect(parseDeepLinkPane('?pane=3')).toBe(3);
    expect(parseDeepLinkPane('?pane=28&token=abc')).toBe(28);
    expect(parseDeepLinkPane('')).toBe(0);
    expect(parseDeepLinkPane('?pane=0')).toBe(0);
    expect(parseDeepLinkPane('?pane=-1')).toBe(0);
    expect(parseDeepLinkPane('?pane=abc')).toBe(0);
    expect(parseDeepLinkPane('?pane=3abc')).toBe(0);
  });
});

describe('hasQueryToken', () => {
  it('detects a non-empty token in the query string', () => {
    expect(hasQueryToken('?token=secret')).toBe(true);
    expect(hasQueryToken('?pane=3&token=secret')).toBe(true);
    expect(hasQueryToken('?token=')).toBe(false);
    expect(hasQueryToken('?pane=3')).toBe(false);
    expect(hasQueryToken('')).toBe(false);
  });
});

describe('stored token helpers', () => {
  it('saves, loads, and clears the token in localStorage', () => {
    let store: Record<string, string> = {};
    (globalThis as unknown as { localStorage: Storage }).localStorage = {
      getItem: (k: string) => store[k] ?? null,
      setItem: (k: string, v: string) => { store[k] = String(v); },
      removeItem: (k: string) => { delete store[k]; },
      clear: () => { store = {}; },
      key: () => null,
      length: 0,
    };

    expect(loadStoredToken()).toBe('');
    saveStoredToken('persisted-secret');
    expect(loadStoredToken()).toBe('persisted-secret');
    clearStoredToken();
    expect(loadStoredToken()).toBe('');
  });
});
