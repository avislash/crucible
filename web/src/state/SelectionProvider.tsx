import { useCallback, useMemo, useState, type ReactElement, type ReactNode } from 'react';
import { nodeKey, type NodeRef } from './nodes';
import {
  SelectionContext,
  type FeedMode,
  type FeedView,
  type Pane,
  type SelectionContextValue,
} from './selection';

export interface SelectionProviderProps {
  readonly children: ReactNode;
}

function sameView(left: FeedView, right: FeedView): boolean {
  if (left.feedMode !== right.feedMode) {
    return false;
  }
  if (left.selected === null || right.selected === null) {
    return left.selected === null && right.selected === null;
  }
  return nodeKey(left.selected) === nodeKey(right.selected);
}

export function SelectionProvider({ children }: SelectionProviderProps): ReactElement {
  const [selected, setSelected] = useState<NodeRef | null>(null);
  const [approval, setApproval] = useState<string | null>(null);
  const [pane, setPane] = useState<Pane>('feed');
  const [feedMode, setFeedMode] = useState<FeedMode>('selection');
  const [showClearedFailures, setShowClearedFailures] = useState(false);
  const [inspectedCall, setInspectedCall] = useState<string | null>(null);
  const [history, setHistory] = useState<readonly FeedView[]>([]);

  const pushCurrent = useCallback(
    (next: FeedView): void => {
      if (!sameView({ selected, feedMode }, next)) {
        setHistory((previous) => [...previous, { selected, feedMode }]);
      }
    },
    [selected, feedMode],
  );

  const resetFilters = useCallback((): void => {
    setFeedMode('selection');
    setShowClearedFailures(false);
  }, []);

  const select = useCallback(
    (node: NodeRef): void => {
      pushCurrent({ selected: node, feedMode: 'selection' });
      setSelected(node);
      setApproval(null);
      setInspectedCall(null);
      resetFilters();
      setPane('inspector');
    },
    [pushCurrent, resetFilters],
  );

  const selectNode = select;

  const toggle = useCallback(
    (node: NodeRef): void => {
      const next = selected !== null && nodeKey(selected) === nodeKey(node) ? null : node;
      pushCurrent({ selected: next, feedMode: 'selection' });
      setSelected(next);
      setApproval(null);
      setInspectedCall(null);
      resetFilters();
      setPane(next === null ? 'feed' : 'inspector');
    },
    [selected, pushCurrent, resetFilters],
  );

  const pickNode = useCallback(
    (node: NodeRef, mode: FeedMode = 'selection'): void => {
      pushCurrent({ selected: node, feedMode: mode });
      setSelected(node);
      setApproval(null);
      setInspectedCall(null);
      setFeedMode(mode);
      setShowClearedFailures(false);
    },
    [pushCurrent],
  );

  const selectApproval = useCallback(
    (key: string | null): void => {
      pushCurrent({ selected: null, feedMode: 'selection' });
      setApproval(key);
      setSelected(null);
      setInspectedCall(null);
      resetFilters();
      setPane(key === null ? 'feed' : 'inspector');
    },
    [pushCurrent, resetFilters],
  );

  const clear = useCallback((): void => {
    setSelected(null);
    setApproval(null);
    setInspectedCall(null);
    resetFilters();
    setPane('feed');
    setHistory([]);
  }, [resetFilters]);

  const showFailures = useCallback(
    (node: NodeRef): void => {
      const target: FeedView = { selected: node, feedMode: 'node-failures' };
      if (!sameView({ selected, feedMode }, target)) {
        const nodeView: FeedView = { selected: node, feedMode: 'selection' };
        const additions: FeedView[] = [];
        if (!sameView({ selected, feedMode }, nodeView)) {
          additions.push({ selected, feedMode });
          additions.push(nodeView);
        } else {
          additions.push({ selected, feedMode });
        }
        setHistory((previous) => [...previous, ...additions]);
      }
      setSelected(node);
      setApproval(null);
      setInspectedCall(null);
      setFeedMode('node-failures');
      setShowClearedFailures(false);
      setPane('feed');
    },
    [selected, feedMode],
  );

  const showAllFailures = useCallback((): void => {
    pushCurrent({ selected: null, feedMode: 'all-failures' });
    setSelected(null);
    setApproval(null);
    setInspectedCall(null);
    setFeedMode('all-failures');
    setShowClearedFailures(false);
    setPane('feed');
  }, [pushCurrent]);

  const resetFailuresFilter = useCallback((): void => {
    const target: FeedView = { selected, feedMode: 'selection' };
    const top = history[history.length - 1];
    if (top !== undefined && sameView(top, target)) {
      setHistory((previous) => previous.slice(0, -1));
    }
    setFeedMode('selection');
    setShowClearedFailures(false);
    setInspectedCall(null);
  }, [selected, history]);

  const back = useCallback((): void => {
    if (history.length === 0) {
      return;
    }
    const target = history[history.length - 1];
    if (target === undefined) {
      return;
    }
    setHistory((previous) => previous.slice(0, -1));
    setSelected(target.selected);
    setFeedMode(target.feedMode);
    setApproval(null);
    setInspectedCall(null);
    setShowClearedFailures(false);
    setPane('feed');
  }, [history]);

  const inspectCall = useCallback((key: string | null): void => {
    setInspectedCall(key);
    setApproval(null);
    if (key === null) {
      setPane('feed');
    } else {
      setPane('inspector');
    }
  }, []);

  const backTarget = history[history.length - 1] ?? null;

  const value = useMemo<SelectionContextValue>(
    () => ({
      selected,
      approval,
      pane,
      feedMode,
      showClearedFailures,
      inspectedCall,
      canGoBack: history.length > 0,
      backTarget,
      select,
      toggle,
      selectNode,
      pickNode,
      selectApproval,
      clear,
      setPane,
      showFailures,
      showAllFailures,
      resetFailuresFilter,
      setShowClearedFailures,
      inspectCall,
      back,
    }),
    [
      selected,
      approval,
      pane,
      feedMode,
      showClearedFailures,
      inspectedCall,
      history,
      backTarget,
      select,
      toggle,
      selectNode,
      pickNode,
      selectApproval,
      clear,
      showFailures,
      showAllFailures,
      resetFailuresFilter,
      inspectCall,
      back,
    ],
  );

  return <SelectionContext.Provider value={value}>{children}</SelectionContext.Provider>;
}
