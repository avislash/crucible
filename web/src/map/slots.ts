import { MAX_ROOT_AGENTS } from './windows';

/**
 * Stable map slot per root session. Slots are position indices in the map
 * layout, not activity ranks: a visible session keeps its slot until it is no
 * longer visible, and a newly visible session fills a free slot.
 */
export type SlotAssignment = Readonly<Record<string, number>>;

export interface SlotCandidate {
  readonly id: string;
  readonly startedAt: number | null;
}

function compareCandidates(left: SlotCandidate, right: SlotCandidate): number {
  const leftStart = left.startedAt ?? Number.POSITIVE_INFINITY;
  const rightStart = right.startedAt ?? Number.POSITIVE_INFINITY;
  if (leftStart !== rightStart) {
    return leftStart - rightStart;
  }
  return left.id.localeCompare(right.id);
}

function validSlot(value: number | undefined): value is number {
  return value !== undefined && Number.isInteger(value) && value >= 0 && value < MAX_ROOT_AGENTS;
}

/**
 * Pure slot assignment. Without a previous assignment (fresh page load) slots
 * are assigned deterministically by session start time, then id. With a
 * previous assignment every still-visible session keeps its slot; sessions
 * that became visible take the free slots left by sessions that left.
 */
export function assignSlots(
  visible: readonly SlotCandidate[],
  previous: SlotAssignment | undefined,
): SlotAssignment {
  const ordered = [...visible].sort(compareCandidates);
  const slots: Record<string, number> = {};
  const used = new Set<number>();

  if (previous === undefined) {
    ordered.forEach((candidate, index) => {
      if (index < MAX_ROOT_AGENTS) {
        slots[candidate.id] = index;
        used.add(index);
      }
    });
    return slots;
  }

  const pending: SlotCandidate[] = [];
  for (const candidate of ordered) {
    const previousSlot = Object.hasOwn(previous, candidate.id) ? previous[candidate.id] : undefined;
    if (validSlot(previousSlot) && !used.has(previousSlot)) {
      slots[candidate.id] = previousSlot;
      used.add(previousSlot);
    } else {
      pending.push(candidate);
    }
  }

  const free: number[] = [];
  for (let slot = 0; slot < MAX_ROOT_AGENTS; slot += 1) {
    if (!used.has(slot)) {
      free.push(slot);
    }
  }

  pending.forEach((candidate, index) => {
    const slot = free[index];
    if (slot !== undefined) {
      slots[candidate.id] = slot;
    }
  });

  return slots;
}
