import { useEffect, useState } from 'react';
import type { TerminalChannel, TerminalState } from '../api/client';
import { useHubClient } from '../state/hub';

export interface TerminalChannelState {
  readonly session: string;
  readonly channel: TerminalChannel;
  readonly state: TerminalState;
}

/**
 * Opens the terminal channel for a session while the session screen is
 * mounted. The channel is an external resource, so it lives in an effect and
 * is closed on unmount rather than created during render. A session on a
 * machine without terminal access gets no channel.
 */
export function useTerminalChannel(
  session: string,
  machine: string,
  allowed = true,
): TerminalChannelState | null {
  const client = useHubClient();
  const [channelState, setChannelState] = useState<TerminalChannelState | null>(null);

  useEffect(() => {
    if (!allowed) {
      // The channel is an external resource tied to the session.
      // eslint-disable-next-line react-hooks/set-state-in-effect -- the channel is an external resource created per session
      setChannelState(null);
      return undefined;
    }

    const channel = client.terminal(session, machine);
    setChannelState({ session, channel, state: channel.state() });

    const unsubscribe = channel.onState((state) => {
      setChannelState((previous) => {
        if (previous?.session !== session || previous.channel !== channel) {
          return previous;
        }
        return { session, channel, state };
      });
    });

    return () => {
      unsubscribe();
      channel.close();
    };
  }, [client, session, machine, allowed]);

  return channelState !== null && channelState.session === session ? channelState : null;
}
