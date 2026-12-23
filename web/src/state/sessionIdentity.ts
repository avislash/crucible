import { dataString } from '../api/data';
import type { CrucibleEvent } from '../api/event';

/**
 * Claude session ids link crucible hook events (`cs_…`) with gateway model
 * events (`cc_…`) that belong to the same Claude session. One Claude session
 * id can be reused across several hosted sessions (resumes), so the mapping is
 * resolved by time: a gateway event belongs to the hook session active at its
 * timestamp.
 */
export function normalizeClaudeSessionId(value: string): string {
  // Gateway session ids are `cc_<claude_session_id>`; some gateway events also
  // prefix the data field with `cc_`. Normalize so both sides share one key.
  return value.startsWith('cc_') && value.length > 3 ? value.slice(3) : value;
}

function gatewaySessionClaudeId(session: string): string | undefined {
  if (!session.startsWith('cc_') || session.length <= 3) {
    return undefined;
  }
  return session.slice(3);
}

export function isGatewayEvent(event: CrucibleEvent): boolean {
  return event.source === 'gateway';
}

export function eventTimestamp(event: CrucibleEvent): number | null {
  const value = Date.parse(event.ts);
  return Number.isFinite(value) ? value : null;
}

export function claudeSessionIdOf(event: CrucibleEvent): string | undefined {
  const value = dataString(event, 'claude_session_id');
  return value === undefined || value === '' ? undefined : value;
}

export function claudeSessionIdCandidates(event: CrucibleEvent): readonly string[] {
  const candidates: string[] = [];
  const raw = dataString(event, 'claude_session_id');
  if (raw !== undefined && raw !== '') {
    const normalized = normalizeClaudeSessionId(raw);
    candidates.push(normalized);
    if (raw !== normalized) {
      candidates.push(raw);
    }
  }
  if (event.session !== null) {
    const fromSession = gatewaySessionClaudeId(event.session);
    if (fromSession !== undefined && !candidates.includes(fromSession)) {
      candidates.push(fromSession);
    }
  }
  return candidates;
}

export function primaryClaudeSessionId(event: CrucibleEvent): string | undefined {
  const candidate = claudeSessionIdCandidates(event)[0];
  return candidate === undefined ? undefined : normalizeClaudeSessionId(candidate);
}

export function isCrucibleSessionId(session: string): boolean {
  return session.startsWith('cs_');
}

export interface HookSessionWindow {
  readonly id: string;
  start: number;
  end: number | null;
}

function isLaterWindow(candidate: HookSessionWindow, current: HookSessionWindow): boolean {
  if (candidate.start !== current.start) {
    return candidate.start > current.start;
  }
  return candidate.id > current.id;
}

/**
 * Per-Claude-session list of hook sessions with their start and end times.
 * Lookup is linear in the (small) number of hook sessions started for one
 * Claude id, never in the number of events.
 */
export class ClaudeHookSessionIndex {
  private readonly byClaudeId = new Map<string, Map<string, HookSessionWindow>>();

  addHookEvent(
    claudeId: string,
    sessionId: string,
    kind: CrucibleEvent['kind'],
    ts: number,
    firstTs: number = ts,
  ): { readonly added: boolean } {
    const key = normalizeClaudeSessionId(claudeId);
    let windows = this.byClaudeId.get(key);
    if (windows === undefined) {
      windows = new Map<string, HookSessionWindow>();
      this.byClaudeId.set(key, windows);
    }
    const existing = windows.get(sessionId);
    if (existing === undefined) {
      windows.set(sessionId, {
        id: sessionId,
        start: firstTs,
        end: kind === 'session.end' ? ts : null,
      });
      return { added: true };
    }

    if (firstTs < existing.start) {
      existing.start = firstTs;
    }
    if (kind === 'session.start') {
      if (existing.end === null || ts >= existing.end) {
        existing.end = null;
      }
    } else if (kind === 'session.end') {
      existing.end = existing.end === null ? ts : Math.max(existing.end, ts);
    }
    return { added: false };
  }

  /**
   * The hook session active at `ts`: the latest session started at or before
   * `ts` that has not ended before `ts`. If none is active, the most recent
   * session started at or before `ts`. Undefined when there is no such hook
   * session.
   */
  resolveAt(claudeId: string, ts: number): string | undefined {
    const windows = this.byClaudeId.get(normalizeClaudeSessionId(claudeId));
    if (windows === undefined || windows.size === 0) {
      return undefined;
    }
    let active: HookSessionWindow | undefined;
    let started: HookSessionWindow | undefined;
    for (const window of windows.values()) {
      if (window.start > ts) {
        continue;
      }
      if (started === undefined || isLaterWindow(window, started)) {
        started = window;
      }
      if (window.end === null || window.end >= ts) {
        if (active === undefined || isLaterWindow(window, active)) {
          active = window;
        }
      }
    }
    return (active ?? started)?.id;
  }

  windowFor(claudeId: string, sessionId: string): HookSessionWindow | undefined {
    return this.byClaudeId.get(normalizeClaudeSessionId(claudeId))?.get(sessionId);
  }

  hasSession(sessionId: string): boolean {
    for (const windows of this.byClaudeId.values()) {
      if (windows.has(sessionId)) {
        return true;
      }
    }
    return false;
  }

  latestSession(claudeId: string): string | undefined {
    const windows = this.byClaudeId.get(normalizeClaudeSessionId(claudeId));
    if (windows === undefined) {
      return undefined;
    }
    let latest: HookSessionWindow | undefined;
    for (const window of windows.values()) {
      if (latest === undefined || isLaterWindow(window, latest)) {
        latest = window;
      }
    }
    return latest?.id;
  }
}

interface SessionMeta {
  hasStarted: boolean;
  hasPromptOrTurn: boolean;
  parentRaw: string | null;
}

/**
 * A child of a hosted `cs_` session that starts on its own and has prompts or
 * turns is a relaunched conversation of that hosted session, not a separate
 * agent. Map it onto the hosted session id.
 */
export function isConversationChild(meta: {
  readonly parentSession: string | null;
  readonly hasStarted: boolean;
  readonly hasPromptOrTurn: boolean;
}): boolean {
  return (
    meta.parentSession !== null &&
    meta.parentSession.startsWith('cs_') &&
    meta.hasStarted &&
    meta.hasPromptOrTurn
  );
}

export class SessionIdentityResolver {
  private readonly hooks = new ClaudeHookSessionIndex();
  private readonly rawClaudeIds = new Map<string, string>();
  private readonly fallbackByClaudeId = new Map<string, string>();
  private readonly firstHookEventAt = new Map<string, number>();
  private readonly meta = new Map<string, SessionMeta>();
  private readonly conversationHost = new Map<string, string>();

  observe(event: CrucibleEvent): void {
    if (event.session !== null) {
      const existing = this.meta.get(event.session);
      const meta: SessionMeta = existing ?? {
        hasStarted: false,
        hasPromptOrTurn: false,
        parentRaw: null,
      };
      if (event.kind === 'session.start') {
        meta.hasStarted = true;
      }
      if (event.kind === 'prompt' || event.kind === 'turn.end') {
        meta.hasPromptOrTurn = true;
      }
      if (meta.parentRaw === null && event.parent_session !== null) {
        meta.parentRaw = event.parent_session;
      }
      this.meta.set(event.session, meta);
    }
    if (event.session === null) {
      return;
    }
    const claudeId = primaryClaudeSessionId(event);
    if (claudeId === undefined) {
      return;
    }
    if (!this.rawClaudeIds.has(event.session)) {
      this.rawClaudeIds.set(event.session, claudeId);
    }
    if (isGatewayEvent(event)) {
      if (!this.fallbackByClaudeId.has(claudeId)) {
        this.fallbackByClaudeId.set(claudeId, event.session);
      }
      return;
    }

    const ts = eventTimestamp(event);
    if (ts === null) {
      return;
    }
    const previous = this.firstHookEventAt.get(event.session);
    const firstTs = previous === undefined ? ts : Math.min(previous, ts);
    this.firstHookEventAt.set(event.session, firstTs);
    this.hooks.addHookEvent(claudeId, event.session, event.kind, ts, firstTs);
  }

  finalize(): void {
    for (const [sessionId, meta] of this.meta) {
      if (
        isConversationChild({
          parentSession: meta.parentRaw,
          // The session.start event may have fallen out of the raw event
          // window; prompts or turns with a hosted parent still identify a
          // relaunched conversation.
          hasStarted: meta.hasStarted || meta.hasPromptOrTurn,
          hasPromptOrTurn: meta.hasPromptOrTurn,
        }) &&
        meta.parentRaw !== null &&
        meta.parentRaw !== sessionId
      ) {
        this.conversationHost.set(sessionId, meta.parentRaw);
      }
    }
  }

  private hostedId(session: string): string {
    let current = session;
    for (let depth = 0; depth < 8; depth += 1) {
      const host = this.conversationHost.get(current);
      if (host === undefined || host === current) {
        return current;
      }
      current = host;
    }
    return current;
  }

  resolveEventSession(event: CrucibleEvent): string | null {
    const resolved = this.resolveEventSessionBase(event);
    return resolved === null ? null : this.hostedId(resolved);
  }

  private resolveEventSessionBase(event: CrucibleEvent): string | null {
    const ts = eventTimestamp(event);
    if (event.session === null) {
      if (ts === null) {
        return null;
      }
      for (const claudeId of claudeSessionIdCandidates(event)) {
        const resolved = this.hooks.resolveAt(claudeId, ts);
        if (resolved !== undefined) {
          return resolved;
        }
      }
      return null;
    }
    if (!isGatewayEvent(event)) {
      return event.session;
    }
    if (ts === null) {
      return event.session;
    }
    for (const claudeId of claudeSessionIdCandidates(event)) {
      const resolved = this.hooks.resolveAt(claudeId, ts);
      if (resolved !== undefined) {
        return resolved;
      }
    }
    return event.session;
  }

  resolveSessionId(session: string): string {
    let resolved = session;
    if (!this.hooks.hasSession(session)) {
      const claudeId =
        this.rawClaudeIds.get(session) ??
        (session.startsWith('cc_') ? normalizeClaudeSessionId(session) : undefined);
      if (claudeId !== undefined) {
        const latest = this.hooks.latestSession(claudeId);
        if (latest !== undefined) {
          resolved = latest;
        }
      }
    }
    return this.hostedId(resolved);
  }

  canonicalFor(claudeId: string): string | undefined {
    const normalized = normalizeClaudeSessionId(claudeId);
    return this.hooks.latestSession(normalized) ?? this.fallbackByClaudeId.get(normalized);
  }
}

export function buildSessionIdentityResolver(
  events: readonly CrucibleEvent[],
): SessionIdentityResolver {
  const resolver = new SessionIdentityResolver();
  for (const event of events) {
    resolver.observe(event);
  }
  resolver.finalize();
  return resolver;
}

export function canonicalizeEvent(
  event: CrucibleEvent,
  resolver: SessionIdentityResolver,
): CrucibleEvent {
  const session = resolver.resolveEventSession(event);
  return session === event.session ? event : { ...event, session };
}
