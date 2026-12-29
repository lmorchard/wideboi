import { describe, expect, it } from 'vitest';
import { consumeLinkToken, parseDeepLinkPane } from './token';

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
