import { useEffect } from 'react';

export interface PollingHandle {
  stop(): void;
}

/**
 * Runs `task` now and then every `intervalMs`, with one timer at a time. The
 * timer is cleared while the page is hidden and the task runs again as soon as
 * the page becomes visible.
 */
export function startPolling(task: () => Promise<void>, intervalMs: number): PollingHandle {
  let timer: ReturnType<typeof setTimeout> | null = null;
  let cancelled = false;
  let running = false;

  const clear = (): void => {
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
  };

  const schedule = (): void => {
    if (cancelled || document.visibilityState === 'hidden') {
      return;
    }
    timer = setTimeout(() => {
      timer = null;
      void run();
    }, intervalMs);
  };

  const run = async (): Promise<void> => {
    if (cancelled || running) {
      return;
    }
    running = true;
    try {
      await task();
    } catch {
      // The task reports its own errors; polling keeps going.
    } finally {
      running = false;
      schedule();
    }
  };

  const onVisibility = (): void => {
    clear();
    if (document.visibilityState === 'visible') {
      void run();
    }
  };

  document.addEventListener('visibilitychange', onVisibility);
  if (document.visibilityState !== 'hidden') {
    void run();
  }

  return {
    stop(): void {
      cancelled = true;
      clear();
      document.removeEventListener('visibilitychange', onVisibility);
    },
  };
}

/** Polls `task` while the component is mounted. */
export function usePolling(task: () => Promise<void>, intervalMs: number): void {
  useEffect(() => {
    const handle = startPolling(task, intervalMs);
    return () => {
      handle.stop();
    };
  }, [task, intervalMs]);
}
