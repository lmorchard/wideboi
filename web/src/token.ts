// Keep a link credential only in the current page's memory. The fragment is
// preferred for new links; query tokens are accepted for older links.
export function consumeLinkToken(location: Location, history: History): string {
  const url = new URL(location.href);
  const fragment = new URLSearchParams(url.hash.slice(1));
  const token = fragment.get('token') ?? url.searchParams.get('token') ?? '';
  let changed = false;

  if (url.searchParams.has('token')) {
    url.searchParams.delete('token');
    changed = true;
  }
  if (fragment.has('token')) {
    fragment.delete('token');
    url.hash = fragment.toString();
    changed = true;
  }
  if (changed) {
    history.replaceState(history.state, '', url.href);
  }
  return token;
}

// Parse a positive numeric ?pane=<id> deep-link parameter from window.location.search.
export function parseDeepLinkPane(search: string): number {
  const raw = new URLSearchParams(search).get('pane');
  if (!raw || !/^\d+$/.test(raw.trim())) return 0;
  const id = Number(raw.trim());
  return Number.isSafeInteger(id) && id > 0 ? id : 0;
}

// True when a non-empty link token was passed in the URL query string.
export function hasQueryToken(search: string): boolean {
  return Boolean(new URLSearchParams(search).get('token'));
}

const STORED_TOKEN_KEY = 'wideboi:token';

function getTokenStorage(): Storage | null {
  try {
    if (typeof localStorage !== 'undefined') return localStorage;
  } catch {
    // localStorage may be unavailable or blocked
  }
  return null;
}

export function loadStoredToken(): string {
  const storage = getTokenStorage();
  if (!storage) return '';
  try {
    return storage.getItem(STORED_TOKEN_KEY) ?? '';
  } catch {
    return '';
  }
}

export function saveStoredToken(token: string): void {
  const storage = getTokenStorage();
  if (!storage) return;
  try {
    if (token) {
      storage.setItem(STORED_TOKEN_KEY, token);
    } else {
      storage.removeItem(STORED_TOKEN_KEY);
    }
  } catch {
    // ignore quota/disabled errors
  }
}

export function clearStoredToken(): void {
  saveStoredToken('');
}
