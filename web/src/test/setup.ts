import '@testing-library/jest-dom/vitest';
import { cleanup } from '@testing-library/react';
import { afterEach, beforeAll } from 'vitest';
import { preloadRoutes } from '../layout/routePreload';

beforeAll(async () => {
  await preloadRoutes();
});

type ChangeListener = (event: MediaQueryListEvent) => void;

const matchesByQuery = new Map<string, boolean>();
const listenersByQuery = new Map<string, Set<ChangeListener>>();
const listsByQuery = new Map<string, MediaQueryList>();

function listenersFor(query: string): Set<ChangeListener> {
  let listeners = listenersByQuery.get(query);
  if (listeners === undefined) {
    listeners = new Set<ChangeListener>();
    listenersByQuery.set(query, listeners);
  }
  return listeners;
}

function createMediaQueryList(query: string): MediaQueryList {
  const listeners = listenersFor(query);
  return {
    get matches(): boolean {
      return matchesByQuery.get(query) ?? false;
    },
    media: query,
    onchange: null,
    // The legacy MediaQueryList interface still requires these two members.
    // eslint-disable-next-line @typescript-eslint/no-deprecated
    addListener: (callback) => {
      if (callback !== null) {
        listeners.add(callback as ChangeListener);
      }
    },
    // eslint-disable-next-line @typescript-eslint/no-deprecated
    removeListener: (callback) => {
      if (callback !== null) {
        listeners.delete(callback as ChangeListener);
      }
    },
    addEventListener: (type: string, callback: EventListenerOrEventListenerObject | null): void => {
      if (type === 'change' && typeof callback === 'function') {
        listeners.add(callback);
      }
    },
    removeEventListener: (
      type: string,
      callback: EventListenerOrEventListenerObject | null,
    ): void => {
      if (type === 'change' && typeof callback === 'function') {
        listeners.delete(callback);
      }
    },
    dispatchEvent: () => true,
  };
}

function getMediaQueryList(query: string): MediaQueryList {
  let list = listsByQuery.get(query);
  if (list === undefined) {
    list = createMediaQueryList(query);
    listsByQuery.set(query, list);
  }
  return list;
}

window.matchMedia = (query: string): MediaQueryList => getMediaQueryList(query);

export function setMediaQueryMatches(query: string, matches: boolean): void {
  matchesByQuery.set(query, matches);
  const event = { matches, media: query } as MediaQueryListEvent;
  for (const listener of [...listenersFor(query)]) {
    listener(event);
  }
}

export function resetMediaQueryMatches(): void {
  matchesByQuery.clear();
  for (const listeners of listenersByQuery.values()) {
    listeners.clear();
  }
  listenersByQuery.clear();
  listsByQuery.clear();
}

afterEach(() => {
  cleanup();
  resetMediaQueryMatches();
});
