import { useContext, useEffect, useRef, type ReactElement } from 'react';
import type { TerminalChannel } from '../api/client';
import { TerminalFactoryContext, type TerminalLike } from './terminalContext';
import styles from './XtermView.module.css';

export interface XtermViewProps {
  readonly channel: TerminalChannel;
  readonly dimmed?: boolean;
}

function createTerminal(factory: () => TerminalLike): TerminalLike | null {
  try {
    return factory();
  } catch {
    return null;
  }
}

export function XtermView({ channel, dimmed = false }: XtermViewProps): ReactElement {
  const factory = useContext(TerminalFactoryContext);
  const containerRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    const container = containerRef.current;
    if (container === null) {
      return undefined;
    }

    let disposed = false;
    let cleanup: (() => void) | null = null;

    const open = (create: () => TerminalLike): void => {
      if (disposed) {
        return;
      }

      const terminal = createTerminal(create);
      if (terminal === null) {
        return;
      }

      try {
        terminal.open(container);
      } catch {
        terminal.dispose();
        return;
      }

      const unsubscribeOutput = channel.onOutput((data) => {
        terminal.write(data);
      });
      const dataSubscription = terminal.onData((data) => {
        channel.write(data);
      });

      const fitAndResize = (): void => {
        const size = terminal.fit();
        if (size !== null) {
          channel.resize(size.cols, size.rows);
        }
      };
      fitAndResize();

      let observer: ResizeObserver | null = null;
      if (typeof ResizeObserver !== 'undefined') {
        observer = new ResizeObserver(() => {
          fitAndResize();
        });
        observer.observe(container);
      }

      cleanup = () => {
        observer?.disconnect();
        unsubscribeOutput();
        dataSubscription.dispose();
        terminal.dispose();
      };
    };

    if (factory !== null) {
      open(factory);
    } else {
      // xterm is only fetched when a terminal is actually shown, keeping it
      // out of the first-paint chunk.
      void import('./terminalFactory')
        .then((module) => {
          open(module.createXtermTerminal);
        })
        .catch(() => {
          // The container stays empty when the terminal module cannot load.
        });
    }

    return () => {
      disposed = true;
      cleanup?.();
    };
  }, [channel, factory]);

  const classes = [styles.container, dimmed ? styles.dimmed : undefined]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return <div ref={containerRef} className={classes} />;
}
