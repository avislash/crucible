import {
  HubError,
  hubFailure,
  type ApprovalDecisionAction,
  type ClientRouteMode,
  type ClientStatus,
  type HubClient,
  type HubStatus,
  type PairedMachine,
  type PairRequest,
  type TerminalChannel,
  type TerminalInfo,
  type Unsubscribe,
} from '../client';
import {
  ClosedTerminalChannel,
  StreamTerminalChannel,
  type TerminalSocketConstructor,
} from './streamTerminal';

/** The parts of a WebSocket that the stream client uses. */
export interface HubSocket {
  close(code?: number, reason?: string): void;
  addEventListener(type: 'open' | 'message' | 'close', listener: (event: Event) => void): void;
  removeEventListener(type: 'open' | 'message' | 'close', listener: (event: Event) => void): void;
}

export type HubSocketConstructor = new (url: string) => HubSocket;

export interface StreamHubOptions {
  /** Injectable for tests; production uses `globalThis.WebSocket`. */
  readonly WebSocket?: HubSocketConstructor;
  /** Injectable for tests; production uses `globalThis.WebSocket`. */
  readonly terminalWebSocket?: TerminalSocketConstructor;
  /** Injectable for tests; production uses `globalThis.location`. */
  readonly location?: { readonly protocol: string; readonly host: string };
  /** Injectable for tests; production uses `Math.random`. */
  readonly random?: () => number;
  /** Injectable for tests; production uses `globalThis.fetch`. */
  readonly fetch?: typeof fetch;
}

const INITIAL_BACKOFF_MS = 250;
const MAX_BACKOFF_MS = 5_000;
const JITTER_RATIO = 0.2;
const OPEN_RESET_MS = 10_000;
const TOO_SLOW_CLOSE_CODE = 1013;
const NORMAL_CLOSE_CODE = 1000;
/** A browser reports a rejected upgrade (including a 401) as close code 1006. */
const UPGRADE_FAILED_CLOSE_CODE = 1006;
/** Application-level close code the hub may use when the session is gone. */
const UNAUTHORIZED_CLOSE_CODE = 4401;
const CSRF_HEADER = 'X-Crucible-CSRF';
/** A replayed event this close to now means the stream has caught up. */
const CATCH_UP_RECENT_MS = 5_000;
/** No frames for this long while catching up means the replay has finished. */
const CATCH_UP_IDLE_MS = 2_000;

interface SocketHandlers {
  readonly open: (event: Event) => void;
  readonly message: (event: Event) => void;
  readonly close: (event: Event) => void;
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function closeCodeFrom(event: Event): number | undefined {
  if (!('code' in event)) {
    return undefined;
  }
  return typeof event.code === 'number' ? event.code : undefined;
}

function readString(value: Record<string, unknown>, key: string): string | null {
  const field = value[key];
  return typeof field === 'string' ? field : null;
}

function readNumber(value: Record<string, unknown>, key: string): number | null {
  const field = value[key];
  return typeof field === 'number' && Number.isFinite(field) ? field : null;
}

function readBoolean(value: Record<string, unknown>, key: string): boolean {
  return value[key] === true;
}

async function readJsonObject(response: Response): Promise<Record<string, unknown> | null> {
  try {
    const value: unknown = await response.json();
    return isPlainObject(value) ? value : null;
  } catch {
    return null;
  }
}

async function readJsonArray(response: Response): Promise<readonly unknown[] | null> {
  try {
    const value: unknown = await response.json();
    return Array.isArray(value) ? value : null;
  } catch {
    return null;
  }
}

function toPairRequest(value: unknown): PairRequest | null {
  if (!isPlainObject(value)) {
    return null;
  }
  const id = readString(value, 'id');
  const code = readString(value, 'code');
  const name = readString(value, 'name');
  const machine = readString(value, 'machine');
  const createdAt = readString(value, 'created_at');
  const expiresAt = readString(value, 'expires_at');
  if (
    id === null ||
    code === null ||
    name === null ||
    machine === null ||
    createdAt === null ||
    expiresAt === null
  ) {
    return null;
  }
  return { id, code, name, machine, createdAt, expiresAt };
}

function isRouteMode(value: unknown): value is ClientRouteMode {
  return value === 'proxy' || value === 'base-url' || value === 'off';
}

function readTimestamp(value: Record<string, unknown>, key: string): string | undefined {
  const field = value[key];
  if (typeof field !== 'string' || !Number.isFinite(Date.parse(field))) {
    return undefined;
  }
  return field;
}

function toClientStatus(value: unknown): ClientStatus | undefined {
  if (!isPlainObject(value)) {
    return undefined;
  }
  const routeMode = value.route_mode;
  const relayOk = value.relay_ok;
  const hubReachable = value.hub_reachable;
  const recordingModelCalls = value.recording_model_calls;
  const recordingHookEvents = value.recording_hook_events;
  const caExpiresAt = value.ca_expires_at;
  const caHosts = value.ca_hosts;
  const remoteControlPossible = value.remote_control_possible;
  const version = value.version;
  const uptimeS = value.uptime_s;
  if (
    !isRouteMode(routeMode) ||
    typeof relayOk !== 'boolean' ||
    typeof hubReachable !== 'boolean' ||
    typeof recordingModelCalls !== 'boolean' ||
    typeof recordingHookEvents !== 'boolean' ||
    typeof remoteControlPossible !== 'boolean' ||
    typeof version !== 'string' ||
    typeof uptimeS !== 'number' ||
    !Number.isFinite(uptimeS) ||
    uptimeS < 0 ||
    !Array.isArray(caHosts) ||
    !caHosts.every((host): host is string => typeof host === 'string')
  ) {
    return undefined;
  }
  let caExpiresAtValue: string | null;
  if (caExpiresAt === null) {
    caExpiresAtValue = null;
  } else if (typeof caExpiresAt === 'string' && Number.isFinite(Date.parse(caExpiresAt))) {
    caExpiresAtValue = caExpiresAt;
  } else {
    return undefined;
  }
  return {
    routeMode,
    relayOk,
    hubReachable,
    recordingModelCalls,
    recordingHookEvents,
    caExpiresAt: caExpiresAtValue,
    caHosts,
    remoteControlPossible,
    version,
    uptimeS,
  };
}

function toPairedMachine(value: unknown): PairedMachine | null {
  if (!isPlainObject(value)) {
    return null;
  }
  const id = readNumber(value, 'id');
  const name = readString(value, 'name');
  const machine = readString(value, 'machine');
  const pairedAt = readString(value, 'paired_at');
  if (name === null || machine === null || pairedAt === null) {
    return null;
  }
  const clientStatus = toClientStatus(value.client_status);
  const clientStatusReceivedAt = readTimestamp(value, 'client_status_received_at');
  return {
    ...(id === null ? {} : { id }),
    name,
    machine,
    pairedAt,
    lastSeenAt: readString(value, 'last_seen_at'),
    revoked: readBoolean(value, 'revoked'),
    internal: readBoolean(value, 'internal'),
    allowedTerminal: readBoolean(value, 'allowed_terminal'),
    ...(clientStatus === undefined ? {} : { clientStatus }),
    ...(clientStatusReceivedAt === undefined ? {} : { clientStatusReceivedAt }),
  };
}

function toTerminalInfo(value: unknown): TerminalInfo | null {
  if (!isPlainObject(value)) {
    return null;
  }
  const machine = readString(value, 'machine');
  const session = readString(value, 'session');
  const name = readString(value, 'name');
  const harness = readString(value, 'harness');
  const startedAt = readString(value, 'started_at');
  if (
    machine === null ||
    session === null ||
    name === null ||
    harness === null ||
    startedAt === null
  ) {
    return null;
  }
  return {
    machine,
    session,
    name,
    harness,
    cwd: readString(value, 'cwd') ?? '',
    startedAt,
    views: readNumber(value, 'views') ?? 0,
    allowed: readBoolean(value, 'allowed'),
  };
}

export class StreamHub implements HubClient {
  readonly name = 'hub';

  private readonly socketConstructor: HubSocketConstructor;
  private readonly terminalSocketConstructor: TerminalSocketConstructor;
  private readonly location: { readonly protocol: string; readonly host: string };
  private readonly random: () => number;
  private readonly fetchImpl: typeof fetch;
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly statusListeners = new Set<(status: HubStatus) => void>();
  private readonly catchingUpListeners = new Set<(catching: boolean) => void>();
  private readonly authRequiredListeners = new Set<(required: boolean) => void>();
  private readonly terminalChannels = new Set<StreamTerminalChannel>();
  private terminalMachines = new Map<string, string>();

  private currentStatus: HubStatus = 'connecting';
  private cursor = 0;
  private dropped = 0;
  private socket: HubSocket | null = null;
  private handlers: SocketHandlers | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private openResetTimer: ReturnType<typeof setTimeout> | null = null;
  private catchUpTimer: ReturnType<typeof setTimeout> | null = null;
  private catchingUpValue = false;
  private authRequiredValue = false;
  private socketOpened = false;
  private backoffMs = INITIAL_BACKOFF_MS;
  private tooSlowRetryUsed = false;
  private closedByApp = false;

  constructor(options: StreamHubOptions = {}) {
    this.socketConstructor = options.WebSocket ?? globalThis.WebSocket;
    this.terminalSocketConstructor = options.terminalWebSocket ?? globalThis.WebSocket;
    this.location = options.location ?? globalThis.location;
    this.random = options.random ?? (() => Math.random());
    this.fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.connect();
  }

  status(): HubStatus {
    return this.currentStatus;
  }

  onStatus(listener: (status: HubStatus) => void): Unsubscribe {
    this.statusListeners.add(listener);
    return () => {
      this.statusListeners.delete(listener);
    };
  }

  catchingUp(): boolean {
    return this.catchingUpValue;
  }

  onCatchingUp(listener: (catching: boolean) => void): Unsubscribe {
    this.catchingUpListeners.add(listener);
    return () => {
      this.catchingUpListeners.delete(listener);
    };
  }

  authRequired(): boolean {
    return this.authRequiredValue;
  }

  onAuthRequired(listener: (required: boolean) => void): Unsubscribe {
    this.authRequiredListeners.add(listener);
    return () => {
      this.authRequiredListeners.delete(listener);
    };
  }

  async me(): Promise<{ readonly username: string }> {
    const response = await this.request('/v1/auth/me');
    if (response.status !== 200) {
      throw new HubError({ kind: 'unknown', status: response.status });
    }
    const body = await readJsonObject(response);
    const username = body === null ? null : readString(body, 'username');
    if (username === null) {
      throw new HubError({ kind: 'unknown', status: response.status });
    }
    this.setAuthRequired(false);
    return { username };
  }

  async login(username: string, password: string, remember: boolean): Promise<void> {
    let response: Response;
    try {
      response = await this.fetchImpl('/v1/auth/login', {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ username, password, remember }),
      });
    } catch {
      throw new HubError({ kind: 'network' });
    }

    if (response.status === 204) {
      this.setAuthRequired(false);
      return;
    }

    if (response.status === 401) {
      const body = await readJsonObject(response);
      const attemptsLeft = body === null ? null : readNumber(body, 'attempts_left');
      throw new HubError({ kind: 'invalid', attemptsLeft: attemptsLeft ?? 0 });
    }

    if (response.status === 429) {
      const body = await readJsonObject(response);
      const retryAfterSeconds = body === null ? null : readNumber(body, 'retry_after_s');
      throw new HubError({ kind: 'locked', retryAfterSeconds: retryAfterSeconds ?? 300 });
    }

    throw new HubError({ kind: 'unknown', status: response.status });
  }

  async logout(): Promise<void> {
    try {
      await this.fetchImpl('/v1/auth/logout', {
        method: 'POST',
        credentials: 'same-origin',
      });
    } catch {
      // Local sign-out must work even when the hub cannot be reached.
    }
    this.setAuthRequired(true);
  }

  async pairRequests(): Promise<readonly PairRequest[]> {
    const response = await this.adminRequest('/v1/admin/pair-requests', 'GET');
    if (response.status !== 200) {
      throw new HubError({ kind: 'unknown', status: response.status });
    }
    const body = await readJsonArray(response);
    if (body === null) {
      throw new HubError({ kind: 'unknown', status: response.status });
    }
    const requests: PairRequest[] = [];
    for (const value of body) {
      const request = toPairRequest(value);
      if (request !== null) {
        requests.push(request);
      }
    }
    return requests;
  }

  async approvePair(code: string, name?: string): Promise<void> {
    const path = `/v1/admin/pair-requests/${encodeURIComponent(code)}/approve`;
    const response = await this.adminRequest(
      path,
      'POST',
      name === undefined ? undefined : { name },
    );
    if (response.status === 204) {
      return;
    }
    if (response.status === 404) {
      throw new HubError({ kind: 'not_found' });
    }
    if (response.status === 409) {
      throw new HubError({ kind: 'name_taken' });
    }
    throw new HubError({ kind: 'unknown', status: response.status });
  }

  async denyPair(code: string): Promise<void> {
    const path = `/v1/admin/pair-requests/${encodeURIComponent(code)}/deny`;
    const response = await this.adminRequest(path, 'POST');
    if (response.status === 204) {
      return;
    }
    if (response.status === 404) {
      throw new HubError({ kind: 'not_found' });
    }
    throw new HubError({ kind: 'unknown', status: response.status });
  }

  async machines(): Promise<readonly PairedMachine[]> {
    const response = await this.adminRequest('/v1/admin/machines', 'GET');
    if (response.status !== 200) {
      throw new HubError({ kind: 'unknown', status: response.status });
    }
    const body = await readJsonArray(response);
    if (body === null) {
      throw new HubError({ kind: 'unknown', status: response.status });
    }
    const machines: PairedMachine[] = [];
    for (const value of body) {
      const machine = toPairedMachine(value);
      if (machine !== null) {
        machines.push(machine);
      }
    }
    return machines;
  }

  async revokeMachine(name: string): Promise<void> {
    const path = `/v1/admin/machines/${encodeURIComponent(name)}/revoke`;
    const response = await this.adminRequest(path, 'POST');
    if (response.status === 204) {
      return;
    }
    if (response.status === 404) {
      throw new HubError({ kind: 'not_found' });
    }
    if (response.status === 409) {
      throw new HubError({ kind: 'conflict' });
    }
    throw new HubError({ kind: 'unknown', status: response.status });
  }

  async removeMachine(id: number): Promise<void> {
    const path = `/v1/admin/machines/${encodeURIComponent(String(id))}`;
    const response = await this.adminRequest(path, 'DELETE');
    if (response.status === 204 || response.status === 200) {
      return;
    }
    if (response.status === 409) {
      throw new HubError({ kind: 'conflict' });
    }
    if (response.status === 403) {
      throw new HubError({ kind: 'forbidden' });
    }
    if (response.status === 404) {
      throw new HubError({ kind: 'not_found' });
    }
    throw new HubError({ kind: 'unknown', status: response.status });
  }

  async setMachineTerminalAllowed(name: string, allowed: boolean): Promise<void> {
    const path = `/v1/admin/machines/${encodeURIComponent(name)}/terminal`;
    const response = await this.adminRequest(path, 'POST', { allowed });
    if (response.status === 204) {
      return;
    }
    if (response.status === 404) {
      throw new HubError({ kind: 'not_found' });
    }
    if (response.status === 409) {
      throw new HubError({ kind: 'conflict' });
    }
    throw new HubError({ kind: 'unknown', status: response.status });
  }

  async terminals(): Promise<readonly TerminalInfo[]> {
    const response = await this.request('/v1/terminals');
    if (response.status !== 200) {
      throw new HubError({ kind: 'unknown', status: response.status });
    }
    const body = await readJsonArray(response);
    if (body === null) {
      throw new HubError({ kind: 'unknown', status: response.status });
    }

    const infos: TerminalInfo[] = [];
    const machines = new Map<string, string>();
    for (const value of body) {
      const info = toTerminalInfo(value);
      if (info === null) {
        continue;
      }
      infos.push(info);
      machines.set(info.session, info.machine);
    }
    this.terminalMachines = machines;
    return infos;
  }

  /**
   * The hub has no "recent events" endpoint yet (M4). Replay comes from the
   * stream itself: the first connect uses `after=0`, which replays everything
   * stored into `subscribe`. Returning an empty list keeps the HubProvider
   * backfill harmless in the meantime.
   */
  recent(limit: number): Promise<readonly unknown[]> {
    const count = Math.max(0, Math.floor(limit));
    const events: readonly unknown[] = [];
    return Promise.resolve(events.slice(0, count));
  }

  subscribe(listener: (raw: unknown) => void): Unsubscribe {
    this.eventListeners.add(listener);
    return () => {
      this.eventListeners.delete(listener);
    };
  }

  /**
   * The hub has no approvals endpoint yet (M8), so decisions cannot be sent.
   * The UI shows this message inline and keeps the buttons enabled. Both
   * parameters are intentionally unused until the endpoint exists.
   */
  // eslint-disable-next-line @typescript-eslint/no-unused-vars
  decide(requestId: string, decision: ApprovalDecisionAction): Promise<void> {
    return Promise.reject(new Error("Can't send decisions yet: the hub doesn't support approvals"));
  }

  /** Cancel a pending backoff and connect now. A live or connecting socket is left alone. */
  reconnect(): void {
    if (
      this.closedByApp ||
      this.authRequiredValue ||
      this.currentStatus === 'live' ||
      this.socket !== null
    ) {
      return;
    }
    this.clearReconnectTimer();
    this.connect();
  }

  terminal(session: string, machine?: string): TerminalChannel {
    const resolved = machine ?? this.terminalMachines.get(session);
    if (this.closedByApp || resolved === undefined) {
      // Without a machine the hub has no route to attach to. Callers that
      // have the terminal list pass the machine explicitly.
      return new ClosedTerminalChannel(session, 'not_found');
    }
    const channel = new StreamTerminalChannel({
      machine: resolved,
      session,
      WebSocket: this.terminalSocketConstructor,
      location: this.location,
    });
    this.terminalChannels.add(channel);
    channel.onState((state) => {
      if (state === 'exited' || state === 'closed') {
        this.terminalChannels.delete(channel);
      }
    });
    return channel;
  }

  close(): void {
    if (this.closedByApp) {
      return;
    }
    this.closedByApp = true;
    this.clearReconnectTimer();
    this.clearOpenResetTimer();
    this.endCatchUp();

    const socket = this.socket;
    this.socket = null;
    if (socket !== null) {
      this.detach(socket);
      socket.close(NORMAL_CLOSE_CODE);
    }

    for (const channel of [...this.terminalChannels]) {
      channel.close();
    }
    this.terminalChannels.clear();

    this.setStatus('offline');
    this.eventListeners.clear();
    this.statusListeners.clear();
    this.catchingUpListeners.clear();
    this.authRequiredListeners.clear();
  }

  /** Number of frames rejected because they failed the stream's shape check. */
  droppedFrames(): number {
    return this.dropped;
  }

  private connect(): void {
    if (this.closedByApp) {
      return;
    }
    this.clearReconnectTimer();
    this.socketOpened = false;

    const socket = new this.socketConstructor(this.streamUrl());
    this.socket = socket;

    const onOpen = (): void => {
      this.handleOpen(socket);
    };
    const onMessage = (event: Event): void => {
      this.handleMessage(socket, event);
    };
    const onClose = (event: Event): void => {
      this.handleClose(socket, event);
    };

    this.handlers = { open: onOpen, message: onMessage, close: onClose };
    socket.addEventListener('open', onOpen);
    socket.addEventListener('message', onMessage);
    socket.addEventListener('close', onClose);
  }

  private streamUrl(): string {
    const scheme = this.location.protocol === 'https:' ? 'wss' : 'ws';
    return `${scheme}://${this.location.host}/v1/stream?after=${this.cursor}`;
  }

  private handleOpen(socket: HubSocket): void {
    if (this.socket !== socket || this.closedByApp) {
      return;
    }

    this.socketOpened = true;
    this.setStatus('live');

    // A freshly opened stream replays from the stored cursor; it is catching
    // up until a recent frame arrives or the replay goes quiet.
    this.beginCatchUp();

    // Only a connection that stays up long enough proves the backoff has
    // served its purpose. Reset it after ten seconds open.
    this.clearOpenResetTimer();
    this.openResetTimer = setTimeout(() => {
      this.openResetTimer = null;
      this.backoffMs = INITIAL_BACKOFF_MS;
      this.tooSlowRetryUsed = false;
    }, OPEN_RESET_MS);
  }

  private handleMessage(socket: HubSocket, event: Event): void {
    if (this.socket !== socket || this.closedByApp) {
      return;
    }

    if (!('data' in event) || typeof event.data !== 'string') {
      this.dropped += 1;
      return;
    }

    let parsed: unknown;
    try {
      parsed = JSON.parse(event.data);
    } catch {
      this.dropped += 1;
      return;
    }

    if (!isPlainObject(parsed)) {
      this.dropped += 1;
      return;
    }

    const seq = parsed.seq;
    if (typeof seq !== 'number' || !Number.isInteger(seq) || seq <= 0 || seq <= this.cursor) {
      this.dropped += 1;
      return;
    }

    if (!Object.hasOwn(parsed, 'event')) {
      this.dropped += 1;
      return;
    }

    // Advance the cursor even if the event itself is invalid: the store
    // validates it, and the next resume must not replay it.
    this.cursor = seq;
    const raw = parsed.event;
    this.noteCatchUpFrame(raw);
    for (const listener of [...this.eventListeners]) {
      listener(raw);
    }
  }

  private handleClose(socket: HubSocket, event: Event): void {
    if (this.socket !== socket) {
      return;
    }

    const opened = this.socketOpened;
    this.socketOpened = false;
    this.detach(socket);
    this.socket = null;
    this.clearOpenResetTimer();
    this.endCatchUp();
    this.setStatus('offline');

    if (this.closedByApp) {
      return;
    }

    // A socket that closed before opening may have been rejected by the
    // upgrade with a 401. The browser hides the status, so ask the hub who we
    // are before reconnecting: a 401 flips the sign-in state and stops here.
    const code = closeCodeFrom(event);
    if (code === UNAUTHORIZED_CLOSE_CODE || (!opened && code === UPGRADE_FAILED_CLOSE_CODE)) {
      void this.probeAfterFailedUpgrade();
      return;
    }

    // "Too slow" means the hub dropped us because we fell behind. Resume
    // once without a delay; if it happens again, take the normal backoff.
    if (code === TOO_SLOW_CLOSE_CODE && !this.tooSlowRetryUsed) {
      this.tooSlowRetryUsed = true;
      this.connect();
      return;
    }

    this.scheduleReconnect();
  }

  private scheduleReconnect(): void {
    if (this.closedByApp || this.authRequiredValue || this.socket !== null) {
      return;
    }

    this.clearReconnectTimer();
    const base = this.backoffMs;
    const jitter = 1 + (this.random() * 2 - 1) * JITTER_RATIO;
    const delay = Math.max(0, Math.round(base * jitter));
    this.backoffMs = Math.min(base * 2, MAX_BACKOFF_MS);

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      this.connect();
    }, delay);
  }

  private detach(socket: HubSocket): void {
    const handlers = this.handlers;
    if (handlers === null) {
      return;
    }
    socket.removeEventListener('open', handlers.open);
    socket.removeEventListener('message', handlers.message);
    socket.removeEventListener('close', handlers.close);
    this.handlers = null;
  }

  private beginCatchUp(): void {
    this.clearCatchUpTimer();
    this.setCatchingUp(true);
    this.armCatchUpTimer();
  }

  private endCatchUp(): void {
    this.clearCatchUpTimer();
    this.setCatchingUp(false);
  }

  private armCatchUpTimer(): void {
    this.clearCatchUpTimer();
    this.catchUpTimer = setTimeout(() => {
      this.catchUpTimer = null;
      this.setCatchingUp(false);
    }, CATCH_UP_IDLE_MS);
  }

  private noteCatchUpFrame(raw: unknown): void {
    if (!this.catchingUpValue) {
      return;
    }

    const ts = isPlainObject(raw) && typeof raw.ts === 'string' ? Date.parse(raw.ts) : Number.NaN;
    if (Number.isFinite(ts) && Math.abs(Date.now() - ts) <= CATCH_UP_RECENT_MS) {
      this.clearCatchUpTimer();
      this.setCatchingUp(false);
      return;
    }

    // Replayed frames are still arriving, so the replay has not finished.
    this.armCatchUpTimer();
  }

  private clearCatchUpTimer(): void {
    if (this.catchUpTimer !== null) {
      clearTimeout(this.catchUpTimer);
      this.catchUpTimer = null;
    }
  }

  private setCatchingUp(catching: boolean): void {
    if (this.catchingUpValue === catching) {
      return;
    }
    this.catchingUpValue = catching;
    for (const listener of [...this.catchingUpListeners]) {
      listener(catching);
    }
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  private clearOpenResetTimer(): void {
    if (this.openResetTimer !== null) {
      clearTimeout(this.openResetTimer);
      this.openResetTimer = null;
    }
  }

  private async request(path: string, init: RequestInit = {}): Promise<Response> {
    let response: Response;
    try {
      response = await this.fetchImpl(path, { credentials: 'same-origin', ...init });
    } catch {
      throw new HubError({ kind: 'network' });
    }
    if (response.status === 401) {
      this.setAuthRequired(true);
      throw new HubError({ kind: 'unauthorized' });
    }
    return response;
  }

  private async adminRequest(
    path: string,
    method: 'GET' | 'POST' | 'DELETE',
    body?: unknown,
  ): Promise<Response> {
    const headers: Record<string, string> = { [CSRF_HEADER]: '1' };
    const init: RequestInit = { method, credentials: 'same-origin', headers };
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(body);
    }
    return this.request(path, init);
  }

  private async probeAfterFailedUpgrade(): Promise<void> {
    try {
      await this.me();
    } catch (error) {
      if (hubFailure(error).kind === 'unauthorized') {
        return;
      }
    }
    this.scheduleReconnect();
  }

  private setAuthRequired(required: boolean): void {
    if (this.authRequiredValue === required) {
      return;
    }
    this.authRequiredValue = required;
    if (required) {
      this.disconnectSocket();
    } else if (this.socket === null && !this.closedByApp) {
      this.connect();
    }
    for (const listener of [...this.authRequiredListeners]) {
      listener(required);
    }
  }

  private disconnectSocket(): void {
    this.clearReconnectTimer();
    this.clearOpenResetTimer();
    this.endCatchUp();
    const socket = this.socket;
    this.socket = null;
    this.socketOpened = false;
    if (socket !== null) {
      this.detach(socket);
      socket.close(NORMAL_CLOSE_CODE);
    }
    this.setStatus('offline');
  }

  private setStatus(status: HubStatus): void {
    if (this.currentStatus === status) {
      return;
    }
    this.currentStatus = status;
    for (const listener of [...this.statusListeners]) {
      listener(status);
    }
  }
}
