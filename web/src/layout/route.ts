import { useCallback, useMemo, useSyncExternalStore } from 'react';

const CS_SESSION_PATTERN = /^cs_[0-9a-f]{16}$/;
const CC_SESSION_PATTERN = /^cc_[A-Za-z0-9_-]{1,128}$/;

export type Route =
  | { readonly name: 'home' }
  | { readonly name: 'approvals' }
  | { readonly name: 'sessions' }
  | { readonly name: 'session'; readonly id: string }
  | { readonly name: 'machines' }
  | { readonly name: 'login' };

function isSessionId(value: string): boolean {
  return CS_SESSION_PATTERN.test(value) || CC_SESSION_PATTERN.test(value);
}

export function parseRoute(hash: string): Route {
  const path = hash.startsWith('#') ? hash.slice(1) : hash;
  const parts = path.split('/').filter((part) => part !== '');
  const [first, second, ...rest] = parts;

  if (first === undefined || rest.length > 0) {
    return { name: 'home' };
  }

  if (first === 'approvals') {
    return second === undefined ? { name: 'approvals' } : { name: 'home' };
  }

  if (first === 'machines') {
    return second === undefined ? { name: 'machines' } : { name: 'home' };
  }

  if (first === 'login') {
    return second === undefined ? { name: 'login' } : { name: 'home' };
  }

  if (first === 'sessions') {
    if (second === undefined) {
      return { name: 'sessions' };
    }
    return isSessionId(second) ? { name: 'session', id: second } : { name: 'sessions' };
  }

  return { name: 'home' };
}

export function href(route: Route): string {
  switch (route.name) {
    case 'home':
      return '#/';
    case 'approvals':
      return '#/approvals';
    case 'sessions':
      return '#/sessions';
    case 'session':
      return `#/sessions/${route.id}`;
    case 'machines':
      return '#/machines';
    case 'login':
      return '#/login';
  }
}

export function useRoute(): Route {
  const subscribe = useCallback((onStoreChange: () => void) => {
    window.addEventListener('hashchange', onStoreChange);
    return () => {
      window.removeEventListener('hashchange', onStoreChange);
    };
  }, []);

  const getSnapshot = useCallback(() => window.location.hash, []);

  const hash = useSyncExternalStore(subscribe, getSnapshot);
  return useMemo(() => parseRoute(hash), [hash]);
}
