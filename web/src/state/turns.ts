import { promptEventData } from '../api/data';
import type { CrucibleEvent } from '../api/event';
import { isInternalSubagent, promptId, promptOrigin } from '../api/mock/provisional';
import { buildSessionIdentityResolver } from './sessionIdentity';

export type TurnOrigin = 'user' | 'agent' | 'shell' | 'unknown';
export type TurnStatus = 'running' | 'done' | 'interrupted' | 'ended';

export interface Turn {
  readonly id: string;
  readonly session: string;
  readonly origin: TurnOrigin;
  readonly prompt?: string;
  readonly startedAt: string;
  readonly endedAt?: string;
  readonly status: TurnStatus;
  readonly eventIds: readonly string[];
}

interface MutableTurn {
  id: string;
  session: string;
  origin: TurnOrigin;
  prompt: string | undefined;
  startedAt: string;
  endedAt: string | undefined;
  status: TurnStatus;
  eventIds: string[];
}

function turnKey(session: string, id: string): string {
  return `${session}\u0000${id}`;
}

function toTurn(turn: MutableTurn): Turn {
  return {
    id: turn.id,
    session: turn.session,
    origin: turn.origin,
    startedAt: turn.startedAt,
    status: turn.status,
    eventIds: [...turn.eventIds],
    ...(turn.prompt === undefined ? {} : { prompt: turn.prompt }),
    ...(turn.endedAt === undefined ? {} : { endedAt: turn.endedAt }),
  };
}

export function selectTurns(events: readonly CrucibleEvent[]): readonly Turn[] {
  const turns: MutableTurn[] = [];
  const byKey = new Map<string, MutableTurn>();
  const runningBySession = new Map<string, MutableTurn[]>();
  const resolver = buildSessionIdentityResolver(events);

  function markRunning(turn: MutableTurn): void {
    let list = runningBySession.get(turn.session);
    if (list === undefined) {
      list = [];
      runningBySession.set(turn.session, list);
    }
    list.push(turn);
  }

  function unmarkRunning(turn: MutableTurn): void {
    const list = runningBySession.get(turn.session);
    if (list === undefined) {
      return;
    }
    const index = list.indexOf(turn);
    if (index >= 0) {
      list.splice(index, 1);
    }
    if (list.length === 0) {
      runningBySession.delete(turn.session);
    }
  }

  function createTurn(
    session: string,
    id: string,
    origin: TurnOrigin,
    status: TurnStatus,
    timestamp: string,
  ): MutableTurn {
    const turn: MutableTurn = {
      id,
      session,
      origin,
      prompt: undefined,
      startedAt: timestamp,
      endedAt: undefined,
      status,
      eventIds: [],
    };
    turns.push(turn);
    byKey.set(turnKey(session, id), turn);
    if (status === 'running') {
      markRunning(turn);
    }
    return turn;
  }

  function interruptRunning(
    session: string,
    timestamp: string,
    exceptId: string | undefined,
  ): void {
    const list = runningBySession.get(session);
    if (list === undefined) {
      return;
    }

    if (exceptId === undefined) {
      for (const turn of list) {
        turn.status = 'interrupted';
        turn.endedAt = timestamp;
      }
      runningBySession.delete(session);
      return;
    }

    const remaining: MutableTurn[] = [];
    for (const turn of list) {
      if (turn.id === exceptId) {
        remaining.push(turn);
        continue;
      }
      turn.status = 'interrupted';
      turn.endedAt = timestamp;
    }

    if (remaining.length === 0) {
      runningBySession.delete(session);
    } else {
      runningBySession.set(session, remaining);
    }
  }

  function latestRunning(session: string): MutableTurn | undefined {
    const list = runningBySession.get(session);
    if (list === undefined) {
      return undefined;
    }
    return list[list.length - 1];
  }

  function appendWithoutPromptId(event: CrucibleEvent, session: string): void {
    const running = latestRunning(session);
    if (running !== undefined) {
      running.eventIds.push(event.id);
      return;
    }
    const turn = createTurn(session, `implicit:${event.id}`, 'unknown', 'running', event.ts);
    turn.eventIds.push(event.id);
  }

  for (const event of events) {
    if (
      event.kind === 'gap' ||
      event.kind === 'session.start' ||
      event.kind === 'metric' ||
      isInternalSubagent(event)
    ) {
      continue;
    }

    const session = resolver.resolveEventSession(event);
    if (session === null) {
      continue;
    }
    const id = promptId(event);

    if (event.kind === 'session.end') {
      const list = runningBySession.get(session);
      if (list !== undefined) {
        for (const turn of list) {
          turn.status = 'ended';
          turn.endedAt = event.ts;
        }
        runningBySession.delete(session);
      }
      continue;
    }

    if (event.kind === 'prompt') {
      interruptRunning(session, event.ts, id);
      const origin = promptOrigin(event);
      const promptText = promptEventData(event).prompt;

      if (id === undefined) {
        const turn = createTurn(session, `implicit:${event.id}`, origin, 'running', event.ts);
        if (promptText !== undefined) {
          turn.prompt = promptText;
        }
        turn.eventIds.push(event.id);
      } else {
        const existing = byKey.get(turnKey(session, id));
        if (existing === undefined) {
          const turn = createTurn(session, id, origin, 'running', event.ts);
          if (promptText !== undefined) {
            turn.prompt = promptText;
          }
          turn.eventIds.push(event.id);
        } else {
          existing.origin = origin;
          if (promptText !== undefined) {
            existing.prompt = promptText;
          }
          existing.eventIds.push(event.id);
        }
      }
      continue;
    }

    if (event.kind === 'turn.end') {
      if (id === undefined) {
        const running = latestRunning(session);
        if (running !== undefined) {
          running.status = 'done';
          running.endedAt = event.ts;
          running.eventIds.push(event.id);
          unmarkRunning(running);
        } else {
          const turn = createTurn(session, `implicit:${event.id}`, 'shell', 'done', event.ts);
          turn.endedAt = event.ts;
          turn.eventIds.push(event.id);
        }
      } else {
        const existing = byKey.get(turnKey(session, id));
        if (existing === undefined) {
          const turn = createTurn(session, id, 'shell', 'done', event.ts);
          turn.endedAt = event.ts;
          turn.eventIds.push(event.id);
        } else {
          existing.status = 'done';
          existing.endedAt = event.ts;
          existing.eventIds.push(event.id);
          unmarkRunning(existing);
        }
      }
      continue;
    }

    if (id !== undefined) {
      const existing = byKey.get(turnKey(session, id));
      if (existing === undefined) {
        const turn = createTurn(session, id, 'unknown', 'running', event.ts);
        turn.eventIds.push(event.id);
      } else {
        existing.eventIds.push(event.id);
      }
    } else {
      appendWithoutPromptId(event, session);
    }
  }

  return turns.map(toTurn);
}
