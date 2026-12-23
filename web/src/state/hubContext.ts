import { createContext, useContext } from 'react';
import type { HubClient } from '../api/client';
import type { EventStore } from './eventStore';

export interface HubContextValue {
  readonly client: HubClient;
  readonly store: EventStore;
}

export const HubContext = createContext<HubContextValue | null>(null);

export function useHubContext(): HubContextValue {
  const context = useContext(HubContext);
  if (context === null) {
    throw new Error('hub hooks must be used inside a HubProvider');
  }
  return context;
}
