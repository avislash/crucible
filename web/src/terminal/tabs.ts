export interface TerminalTab {
  readonly id: string;
  readonly label: string;
  readonly machine: string;
  readonly ended: boolean;
  readonly allowed: boolean;
}

export interface SessionInfo {
  readonly id: string;
  readonly label: string;
  readonly machine: string;
  readonly active: boolean;
  readonly allowed: boolean;
}

function tabFor(session: SessionInfo): TerminalTab {
  return {
    id: session.id,
    label: session.label,
    machine: session.machine,
    ended: !session.active,
    allowed: session.allowed,
  };
}

/**
 * Derives the terminal tabs from the sessions the hub reports. A tab is kept
 * for a session that has ended only if it was open before and the user has not
 * closed it; an active session always gets a tab, even if it was closed while
 * it was ended earlier.
 */
export function openTabs(
  previous: readonly TerminalTab[],
  sessions: readonly SessionInfo[],
  closed: ReadonlySet<string>,
): readonly TerminalTab[] {
  const previousIds = new Set(previous.map((tab) => tab.id));
  const tabs: TerminalTab[] = [];

  for (const session of sessions) {
    if (session.active) {
      tabs.push(tabFor(session));
    } else if (previousIds.has(session.id) && !closed.has(session.id)) {
      tabs.push(tabFor(session));
    }
  }

  return tabs;
}

export function selectTabId(tabs: readonly TerminalTab[], selected: string | null): string | null {
  if (selected !== null && tabs.some((tab) => tab.id === selected)) {
    return selected;
  }
  return tabs[0]?.id ?? null;
}

export function tabsEqual(left: readonly TerminalTab[], right: readonly TerminalTab[]): boolean {
  if (left.length !== right.length) {
    return false;
  }
  return left.every((tab, index) => {
    const other = right[index];
    if (other === undefined) {
      return false;
    }
    return (
      tab.id === other.id &&
      tab.label === other.label &&
      tab.machine === other.machine &&
      tab.ended === other.ended &&
      tab.allowed === other.allowed
    );
  });
}
