import { StreamHub } from './hub/streamHub';
import { MockHub } from './mock/mockHub';

export type HubStatus = 'connecting' | 'live' | 'offline';
export type Unsubscribe = () => void;
export type ApprovalDecisionAction = 'approve' | 'deny';

export type TerminalState = 'attaching' | 'open' | 'exited' | 'closed';

/** A pending pairing request as the hub reports it. */
export interface PairRequest {
  readonly id: string;
  readonly code: string;
  readonly name: string;
  readonly machine: string;
  readonly createdAt: string;
  readonly expiresAt: string;
}

/** How the client on a machine routes model calls. */
export type ClientRouteMode = 'proxy' | 'base-url' | 'off';

/** Relay and client-service health reported by a paired machine. */
export interface ClientStatus {
  readonly routeMode: ClientRouteMode;
  readonly relayOk: boolean;
  readonly hubReachable: boolean;
  readonly recordingModelCalls: boolean;
  readonly recordingHookEvents: boolean;
  readonly caExpiresAt: string | null;
  readonly caHosts: readonly string[];
  readonly remoteControlPossible: boolean;
  readonly version: string;
  readonly uptimeS: number;
}

/** A machine that has paired with the hub. */
export interface PairedMachine {
  /** Absent from hubs older than UI-FIX2; Remove is hidden when missing. */
  readonly id?: number;
  readonly name: string;
  readonly machine: string;
  readonly pairedAt: string;
  readonly lastSeenAt: string | null;
  readonly revoked: boolean;
  readonly internal: boolean;
  readonly allowedTerminal: boolean;
  /** Absent from older hubs or when the hub reported a malformed status. */
  readonly clientStatus?: ClientStatus;
  /** Absent from older hubs or when the timestamp is malformed. */
  readonly clientStatusReceivedAt?: string;
}

/** A hosted terminal session as the hub reports it in `GET /v1/terminals`. */
export interface TerminalInfo {
  readonly machine: string;
  readonly session: string;
  readonly name: string;
  readonly harness: string;
  readonly cwd: string;
  readonly startedAt: string;
  readonly views: number;
  readonly allowed: boolean;
}

/**
 * Typed failure for the auth and admin endpoints. Callers narrow on `kind`;
 * `invalid` and `locked` carry the values the UI needs to explain the failure.
 */
export type HubFailure =
  | { readonly kind: 'invalid'; readonly attemptsLeft: number }
  | { readonly kind: 'locked'; readonly retryAfterSeconds: number }
  | { readonly kind: 'name_taken' }
  | { readonly kind: 'not_found' }
  | { readonly kind: 'forbidden' }
  | { readonly kind: 'unauthorized' }
  | { readonly kind: 'conflict' }
  | { readonly kind: 'network' }
  | { readonly kind: 'unknown'; readonly status: number };

export class HubError extends Error {
  readonly failure: HubFailure;

  constructor(failure: HubFailure) {
    super(failure.kind);
    this.name = 'HubError';
    this.failure = failure;
  }
}

export function hubFailure(error: unknown): HubFailure {
  return error instanceof HubError ? error.failure : { kind: 'network' };
}

export interface TerminalExit {
  readonly code: number | null;
  readonly at: string;
}

export interface TerminalChannel {
  readonly session: string;
  state(): TerminalState;
  /** The relay error that closed the channel, or null. */
  error(): string | null;
  /**
   * Subscribe to terminal output. Output that arrives while the channel has no
   * output listener is queued (in order, capped at 64 KiB and trimmed at a
   * line start). When the first output listener subscribes, that queue is
   * delivered to it synchronously, in order, inside `onOutput`, before any live
   * output. While listeners exist, output goes straight to them, and a listener
   * added later receives only new output. After the last listener unsubscribes,
   * output queues again.
   */
  onOutput(listener: (data: string | Uint8Array) => void): Unsubscribe;
  /** Called on every state change: attaching → open → exited/closed. */
  onState(listener: (state: TerminalState) => void): Unsubscribe;
  onExit(listener: (exit: TerminalExit) => void): Unsubscribe;
  onViews(listener: (views: number) => void): Unsubscribe;
  views(): number;
  write(data: string): void;
  resize(cols: number, rows: number): void;
  close(): void;
}

export interface HubClient {
  readonly name: string;
  status(): HubStatus;
  onStatus(listener: (status: HubStatus) => void): Unsubscribe;
  /** True while the app must show the sign-in page. */
  authRequired(): boolean;
  /** Called when the sign-in requirement changes. */
  onAuthRequired(listener: (required: boolean) => void): Unsubscribe;
  /** The signed-in user, or a rejection when the session is missing. */
  me(): Promise<{ readonly username: string }>;
  /**
   * Sign in. The password is sent once and is never kept by the client; a
   * wrong password rejects with `invalid` (and the attempts left), a locked
   * login with `locked` (and the seconds to wait).
   */
  login(username: string, password: string, remember: boolean): Promise<void>;
  /** Sign out. Local sign-out succeeds even when the hub cannot be reached. */
  logout(): Promise<void>;
  /** Pending pairing requests, oldest first. */
  pairRequests(): Promise<readonly PairRequest[]>;
  /** Approve a pairing request, optionally under a different name. */
  approvePair(code: string, name?: string): Promise<void>;
  denyPair(code: string): Promise<void>;
  /** Every machine that can talk to the hub. */
  machines(): Promise<readonly PairedMachine[]>;
  revokeMachine(name: string): Promise<void>;
  /** Remove a revoked machine by its numeric id. */
  removeMachine(id: number): Promise<void>;
  /** Allow or deny browser terminals on a work machine. */
  setMachineTerminalAllowed(name: string, allowed: boolean): Promise<void>;
  /** Hosted terminal sessions on every connected machine. */
  terminals(): Promise<readonly TerminalInfo[]>;
  recent(limit: number): Promise<readonly unknown[]>;
  subscribe(listener: (raw: unknown) => void): Unsubscribe;
  terminal(session: string, machine?: string): TerminalChannel;
  /** Approve or deny a held action. Nothing is approved by default. */
  decide(requestId: string, decision: ApprovalDecisionAction): Promise<void>;
  /** Retry the connection now, if the client is offline. */
  reconnect(): void;
  /**
   * True while the stream client is replaying buffered events after a
   * (re)connect and has not yet caught up with live events. The mock client is
   * never catching up.
   */
  catchingUp(): boolean;
  /** Called when the catching-up state changes. */
  onCatchingUp(listener: (catching: boolean) => void): Unsubscribe;
  close(): void;
}

export function createHubClient(): HubClient {
  const raw: unknown = import.meta.env.VITE_CRUCIBLE_HUB;
  const configured = typeof raw === 'string' ? raw : 'mock';
  switch (configured) {
    case 'mock':
      return new MockHub();
    case 'hub':
      return new StreamHub();
    default:
      throw new Error(
        `VITE_CRUCIBLE_HUB is set to "${configured}"; supported values are "mock" and "hub"`,
      );
  }
}
