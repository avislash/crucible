import type { CrucibleEvent } from '../api/event';
import { sessionEventData } from '../api/data';
import { buildSessionIdentityResolver, eventTimestamp, isGatewayEvent } from './sessionIdentity';
import {
  accumulateSessionModel,
  emptySessionModelState,
  modelDisplay,
  type SessionModelState,
} from './sessionModel';
import { sessionLabel } from './sessionLabel';

export interface SessionSummary {
  readonly id: string;
  readonly machine: string;
  readonly harness: string;
  readonly parentSession: string | null;
  readonly cwd?: string;
  readonly model?: string;
  readonly startedAt?: string;
  readonly endedAt?: string;
  readonly lastEventAt: string;
  readonly active: boolean;
}

interface MutableSession {
  id: string;
  machine: string;
  harness: string;
  parentSession: string | null;
  cwd: string | undefined;
  modelState: SessionModelState;
  startedAt: string | undefined;
  endedAt: string | undefined;
  lastEventAt: string;
  active: boolean;
}

function toSummary(session: MutableSession): SessionSummary {
  const model = modelDisplay(session.modelState).model;
  return {
    id: session.id,
    machine: session.machine,
    harness: session.harness,
    parentSession: session.parentSession,
    lastEventAt: session.lastEventAt,
    active: session.active,
    ...(session.cwd === undefined ? {} : { cwd: session.cwd }),
    ...(model === null ? {} : { model }),
    ...(session.startedAt === undefined ? {} : { startedAt: session.startedAt }),
    ...(session.endedAt === undefined ? {} : { endedAt: session.endedAt }),
  };
}

export function selectSessions(events: readonly CrucibleEvent[]): readonly SessionSummary[] {
  const sessions = new Map<string, MutableSession>();
  const resolver = buildSessionIdentityResolver(events);

  for (const event of events) {
    if (event.kind === 'gap') {
      continue;
    }
    const eventSession = resolver.resolveEventSession(event);
    if (eventSession === null) {
      continue;
    }

    const resolvedParent =
      event.parent_session === null ? null : resolver.resolveSessionId(event.parent_session);
    let session = sessions.get(eventSession);
    if (session === undefined) {
      session = {
        id: eventSession,
        machine: event.machine,
        harness: event.harness,
        parentSession: resolvedParent === eventSession ? null : resolvedParent,
        cwd: undefined,
        modelState: emptySessionModelState(),
        startedAt: undefined,
        endedAt: undefined,
        lastEventAt: event.ts,
        active: true,
      };
      sessions.set(eventSession, session);
    }

    if (
      session.parentSession === null &&
      resolvedParent !== null &&
      resolvedParent !== eventSession
    ) {
      session.parentSession = resolvedParent;
    }

    if (event.ts > session.lastEventAt) {
      session.lastEventAt = event.ts;
    }

    accumulateSessionModel(session.modelState, event, eventTimestamp(event) ?? 0, {
      gateway: isGatewayEvent(event),
    });

    if (event.kind === 'session.start') {
      const data = sessionEventData(event);
      session.startedAt = event.ts;
      session.endedAt = undefined;
      session.active = true;
      if (data.cwd !== undefined) {
        session.cwd = data.cwd;
      }
    }

    if (event.kind === 'session.end') {
      session.endedAt = event.ts;
      session.active = false;
    }
  }

  return [...sessions.values()].map(toSummary);
}

export function selectActiveSessions(events: readonly CrucibleEvent[]): readonly SessionSummary[] {
  return selectSessions(events).filter((session) => session.active);
}

export function selectMachines(events: readonly CrucibleEvent[]): readonly string[] {
  const machines = new Set<string>();
  for (const event of events) {
    machines.add(event.machine);
  }
  return [...machines].sort();
}

interface SessionLabelSource {
  cwd: string | undefined;
  harness: string;
}

export function selectSessionLabels(events: readonly CrucibleEvent[]): ReadonlyMap<string, string> {
  const sources = new Map<string, SessionLabelSource>();
  const order: string[] = [];
  const resolver = buildSessionIdentityResolver(events);

  for (const event of events) {
    if (event.kind === 'gap') {
      continue;
    }
    const eventSession = resolver.resolveEventSession(event);
    if (eventSession === null) {
      continue;
    }

    let source = sources.get(eventSession);
    if (source === undefined) {
      source = { cwd: undefined, harness: event.harness };
      sources.set(eventSession, source);
      order.push(eventSession);
    }

    source.harness = event.harness;
    if (event.kind === 'session.start') {
      const data = sessionEventData(event);
      if (data.cwd !== undefined) {
        source.cwd = data.cwd;
      }
    }
  }

  const labels = new Map<string, string>();
  for (const session of order) {
    const source = sources.get(session);
    if (source === undefined) {
      continue;
    }
    labels.set(session, sessionLabel(session, source.cwd, source.harness));
  }

  return labels;
}
