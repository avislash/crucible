import { createContext, useContext } from 'react';
import type { NodeRef } from './nodes';

export type Pane = 'inspector' | 'feed';
export type FeedMode = 'selection' | 'all-failures' | 'node-failures';

export interface FeedView {
  readonly selected: NodeRef | null;
  readonly feedMode: FeedMode;
}

export interface SelectionContextValue {
  readonly selected: NodeRef | null;
  /** The key of a held approval row selected in the command feed. */
  readonly approval: string | null;
  readonly pane: Pane;
  readonly feedMode: FeedMode;
  readonly showClearedFailures: boolean;
  /** The feed row key whose input/output is open in the inspector. */
  readonly inspectedCall: string | null;
  readonly canGoBack: boolean;
  readonly backTarget: FeedView | null;
  readonly select: (node: NodeRef) => void;
  readonly toggle: (node: NodeRef) => void;
  readonly selectNode: (node: NodeRef) => void;
  readonly pickNode: (node: NodeRef, mode?: FeedMode) => void;
  readonly selectApproval: (key: string | null) => void;
  readonly clear: () => void;
  readonly setPane: (pane: Pane) => void;
  readonly showFailures: (node: NodeRef) => void;
  readonly showAllFailures: () => void;
  readonly resetFailuresFilter: () => void;
  readonly setShowClearedFailures: (show: boolean) => void;
  readonly inspectCall: (key: string | null) => void;
  readonly back: () => void;
}

export const SelectionContext = createContext<SelectionContextValue | null>(null);

export function useSelection(): SelectionContextValue {
  const context = useContext(SelectionContext);
  if (context === null) {
    throw new Error('useSelection must be used inside a SelectionProvider');
  }
  return context;
}

export function useOptionalSelection(): SelectionContextValue | null {
  return useContext(SelectionContext);
}
