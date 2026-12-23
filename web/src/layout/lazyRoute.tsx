import { createElement, type ComponentType, type ReactElement } from 'react';

type LoadedComponent = ComponentType<Record<string, unknown>>;

const loaded = new Map<string, LoadedComponent>();
const pending = new Map<string, Promise<LoadedComponent>>();

function load<P extends object>(
  key: string,
  loader: () => Promise<ComponentType<P>>,
): Promise<LoadedComponent> {
  let promise = pending.get(key);
  if (promise === undefined) {
    promise = loader().then((component) => {
      const stored = component as unknown as LoadedComponent;
      loaded.set(key, stored);
      return stored;
    });
    pending.set(key, promise);
  }
  return promise;
}

/** Load a route module before it is needed (used by tests). */
export function preloadRoute<P extends object>(
  key: string,
  loader: () => Promise<ComponentType<P>>,
): Promise<void> {
  return load(key, loader).then(() => undefined);
}

/**
 * A route-level code-split component. It suspends until its module has loaded
 * and renders synchronously once it is in the module cache, which keeps tests
 * that preload routes synchronous.
 */
export function lazyRoute<P extends object>(
  key: string,
  loader: () => Promise<ComponentType<P>>,
): ComponentType<P> {
  function LazyRoute(props: P): ReactElement {
    const component = loaded.get(key);
    if (component === undefined) {
      // Suspense expects a thenable to be thrown, not an Error.
      // eslint-disable-next-line @typescript-eslint/only-throw-error
      throw load(key, loader);
    }
    return createElement(component as unknown as ComponentType<P>, props);
  }

  return LazyRoute;
}
