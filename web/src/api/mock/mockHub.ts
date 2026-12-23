import {
  HubError,
  type ApprovalDecisionAction,
  type HubClient,
  type HubStatus,
  type PairedMachine,
  type PairRequest,
  type TerminalExit,
  type TerminalInfo,
  type Unsubscribe,
} from '../client';
import { sessionEventData } from '../data';
import type { CrucibleEvent } from '../event';
import { createUlidFactory } from '../ulid';
import { parseEvent } from '../validate';
import { sessionLabel } from '../../state/sessionLabel';
import {
  appendToOutputBuffer,
  MockTerminalChannel,
  terminalLinesFor,
  type MockTerminalHost,
} from './mockTerminal';
import { approvalData, approvalFields, MOCK_EXIT_CODE } from './provisional';
import { METRIC_TICK_MS, metricTickEvents, SCENARIO, type ScenarioContext } from './scenario';

const CHILD_SESSION_ID = 'cc_00000000-0000-4000-8000-000000000001';
const HISTORY_LIMIT = 500;
const LIVE_DELAY_MS = 300;
const LOOP_DELAY_MS = 1500;

/** PROVISIONAL demo account. The hub creates the real admin in M4. */
const DEMO_USERNAME = 'admin';
const DEMO_PASSWORD = 'crucible-demo';
const MAX_LOGIN_ATTEMPTS = 5;
const LOCKOUT_MS = 5 * 60_000;
const PAIR_TTL_MS = 5 * 60_000;

export interface MockHubOptions {
  readonly seed?: number;
  readonly speed?: number;
  readonly loop?: boolean;
  readonly now?: () => number;
}

interface MockTerminalSession {
  readonly machine: string;
  readonly harness: string;
  readonly cwd: string;
  readonly startedAt: string;
  readonly name: string;
}

function createRandom(seed: number): () => number {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let value = state;
    value = Math.imul(value ^ (value >>> 15), value | 1);
    value ^= value + Math.imul(value ^ (value >>> 7), value | 61);
    return ((value ^ (value >>> 14)) >>> 0) / 4294967296;
  };
}

function createSessionId(random: () => number): string {
  let out = '';
  for (let index = 0; index < 16; index += 1) {
    out += Math.floor(random() * 16).toString(16);
  }
  return `cs_${out}`;
}

export class MockHub implements HubClient {
  readonly name = 'mock';

  private currentStatus: HubStatus = 'connecting';
  private readonly statusListeners = new Set<(status: HubStatus) => void>();
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly history: unknown[] = [];
  private readonly timers = new Set<ReturnType<typeof setTimeout>>();
  private readonly outputBuffers = new Map<string, string>();
  private readonly endedSessions = new Map<string, TerminalExit>();
  private readonly terminalSessions = new Map<string, MockTerminalSession>();
  private readonly openChannels = new Map<string, Set<MockTerminalChannel>>();
  private readonly allChannels = new Set<MockTerminalChannel>();
  private readonly approvals = new Map<
    string,
    { readonly request: CrucibleEvent; decided: boolean }
  >();
  private readonly random: () => number;
  private readonly now: () => number;
  private readonly speed: number;
  private readonly loop: boolean;
  private readonly ulid: () => string;
  private readonly authRequiredListeners = new Set<(required: boolean) => void>();
  private signedIn = true;
  private username = DEMO_USERNAME;
  private loginFailures = 0;
  private lockedUntil: number | null = null;
  private pairRequestStore: PairRequest[];
  private machineStore: PairedMachine[];
  private loopCount = 0;
  private metricTick = 1;
  private metricSessionId: string | null = null;
  private closed = false;

  constructor(options: MockHubOptions = {}) {
    const { seed = 1, speed = 1, loop = true, now = Date.now } = options;
    this.random = createRandom(seed);
    this.now = now;
    this.speed = speed > 0 ? speed : 1;
    this.loop = loop;
    this.ulid = createUlidFactory(this.random, this.now);
    this.pairRequestStore = this.seedPairRequests();
    this.machineStore = this.seedMachines();
    this.schedule(LIVE_DELAY_MS, () => {
      this.setStatus('live');
      this.runLoop();
      this.schedule(METRIC_TICK_MS / this.speed, () => {
        this.runMetrics();
      });
    });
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

  authRequired(): boolean {
    return !this.signedIn;
  }

  onAuthRequired(listener: (required: boolean) => void): Unsubscribe {
    this.authRequiredListeners.add(listener);
    return () => {
      this.authRequiredListeners.delete(listener);
    };
  }

  me(): Promise<{ readonly username: string }> {
    if (!this.signedIn) {
      return Promise.reject(new HubError({ kind: 'unauthorized' }));
    }
    return Promise.resolve({ username: this.username });
  }

  login(username: string, password: string): Promise<void> {
    const now = this.now();

    if (this.lockedUntil !== null && now < this.lockedUntil) {
      return Promise.reject(
        new HubError({
          kind: 'locked',
          retryAfterSeconds: Math.max(1, Math.ceil((this.lockedUntil - now) / 1000)),
        }),
      );
    }
    if (this.lockedUntil !== null) {
      this.lockedUntil = null;
      this.loginFailures = 0;
    }

    if (username !== DEMO_USERNAME || password !== DEMO_PASSWORD) {
      this.loginFailures += 1;
      if (this.loginFailures >= MAX_LOGIN_ATTEMPTS) {
        this.loginFailures = 0;
        this.lockedUntil = now + LOCKOUT_MS;
        return Promise.reject(new HubError({ kind: 'locked', retryAfterSeconds: 300 }));
      }
      return Promise.reject(
        new HubError({ kind: 'invalid', attemptsLeft: MAX_LOGIN_ATTEMPTS - this.loginFailures }),
      );
    }

    this.loginFailures = 0;
    this.lockedUntil = null;
    this.username = username;
    this.setSignedIn(true);
    return Promise.resolve();
  }

  logout(): Promise<void> {
    this.setSignedIn(false);
    return Promise.resolve();
  }

  pairRequests(): Promise<readonly PairRequest[]> {
    const now = this.now();
    this.pairRequestStore = this.pairRequestStore.filter((request) => {
      const expires = Date.parse(request.expiresAt);
      return !Number.isFinite(expires) || expires > now;
    });
    return Promise.resolve(this.pairRequestStore.map((request) => ({ ...request })));
  }

  approvePair(code: string, name?: string): Promise<void> {
    const request = this.findPending(code);
    if (request === undefined) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }

    const chosenName = name === undefined || name === '' ? request.name : name;
    const taken = this.machineStore.some(
      (machine) => !machine.revoked && machine.name === chosenName,
    );
    if (taken) {
      return Promise.reject(new HubError({ kind: 'name_taken' }));
    }

    const now = new Date(this.now()).toISOString();
    this.pairRequestStore = this.pairRequestStore.filter((entry) => entry.code !== code);
    const nextId = Math.max(0, ...this.machineStore.map((machine) => machine.id ?? 0)) + 1;
    this.machineStore = [
      ...this.machineStore,
      {
        id: nextId,
        name: chosenName,
        machine: request.machine,
        pairedAt: now,
        lastSeenAt: now,
        revoked: false,
        internal: false,
        allowedTerminal: false,
      },
    ];
    return Promise.resolve();
  }

  denyPair(code: string): Promise<void> {
    const request = this.findPending(code);
    if (request === undefined) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }
    this.pairRequestStore = this.pairRequestStore.filter((entry) => entry.code !== code);
    return Promise.resolve();
  }

  machines(): Promise<readonly PairedMachine[]> {
    return Promise.resolve(this.machineStore.map((machine) => ({ ...machine })));
  }

  revokeMachine(name: string): Promise<void> {
    const machine = this.machineStore.find((entry) => entry.name === name);
    if (machine === undefined) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }
    if (machine.internal) {
      return Promise.reject(new HubError({ kind: 'conflict' }));
    }
    this.machineStore = this.machineStore.map((entry) =>
      entry.name === name ? { ...entry, revoked: true } : entry,
    );
    this.closeChannelsForMachine(name);
    return Promise.resolve();
  }

  removeMachine(id: number): Promise<void> {
    const machine = this.machineStore.find((entry) => entry.id === id);
    if (machine === undefined) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }
    if (machine.internal) {
      return Promise.reject(new HubError({ kind: 'forbidden' }));
    }
    if (!machine.revoked) {
      return Promise.reject(new HubError({ kind: 'conflict' }));
    }
    this.machineStore = this.machineStore.filter((entry) => entry.id !== id);
    return Promise.resolve();
  }

  setMachineTerminalAllowed(name: string, allowed: boolean): Promise<void> {
    const machine = this.machineStore.find((entry) => entry.name === name);
    if (machine === undefined) {
      return Promise.reject(new HubError({ kind: 'not_found' }));
    }
    if (machine.internal) {
      return Promise.reject(new HubError({ kind: 'conflict' }));
    }
    this.machineStore = this.machineStore.map((entry) =>
      entry.name === name ? { ...entry, allowedTerminal: allowed } : entry,
    );
    if (!allowed) {
      this.closeChannelsForMachine(name);
    }
    return Promise.resolve();
  }

  terminals(): Promise<readonly TerminalInfo[]> {
    const infos: TerminalInfo[] = [];
    for (const [session, info] of this.terminalSessions) {
      const machine = this.machineStore.find(
        (entry) => entry.name === info.machine && !entry.revoked,
      );
      if (machine === undefined) {
        continue;
      }
      infos.push({
        machine: info.machine,
        session,
        name: info.name,
        harness: info.harness,
        cwd: info.cwd,
        startedAt: info.startedAt,
        views: this.openChannels.get(session)?.size ?? 0,
        allowed: machine.allowedTerminal,
      });
    }
    return Promise.resolve(infos);
  }

  recent(limit: number): Promise<readonly unknown[]> {
    const count = Math.max(0, Math.floor(limit));
    if (count === 0) {
      return Promise.resolve([]);
    }
    return Promise.resolve(this.history.slice(-count));
  }

  subscribe(listener: (raw: unknown) => void): Unsubscribe {
    this.eventListeners.add(listener);
    return () => {
      this.eventListeners.delete(listener);
    };
  }

  inject(raw: unknown): void {
    this.trackApproval(raw);
    this.deliver(raw);
    this.applyTerminalFromRaw(raw);
  }

  /**
   * Emits a matching `approval.decision` through the normal event path. The
   * request must have been delivered to this hub first. Deciding an already
   * decided request is a no-op.
   */
  decide(requestId: string, decision: ApprovalDecisionAction): Promise<void> {
    const record = this.approvals.get(requestId);
    if (record === undefined) {
      return Promise.reject(new Error(`No approval request with id "${requestId}"`));
    }
    if (record.decided) {
      return Promise.resolve();
    }

    const request = record.request;
    const fields = approvalFields(request);
    const approvalId =
      fields.approval_id !== undefined && fields.approval_id !== ''
        ? fields.approval_id
        : request.id;

    this.emit({
      v: 1,
      id: `evt_${this.ulid()}`,
      ts: new Date(this.now()).toISOString(),
      machine: request.machine,
      session: request.session,
      parent_session: request.parent_session,
      harness: request.harness,
      kind: 'approval.decision',
      source: request.source,
      target: request.target,
      data: approvalData({
        approval_id: approvalId,
        action: fields.action ?? '',
        rule: fields.rule ?? '',
        tool: fields.tool ?? '',
        decision: decision === 'approve' ? 'approved' : 'denied',
        decided_by: 'you',
      }),
    });

    return Promise.resolve();
  }

  reconnect(): void {
    // The mock is always reachable; there is nothing to retry.
  }

  catchingUp(): boolean {
    // The mock delivers its history immediately, so it never replays.
    return false;
  }

  // eslint-disable-next-line @typescript-eslint/no-unused-vars -- the mock never reports catching up
  onCatchingUp(listener: (catching: boolean) => void): Unsubscribe {
    return () => {
      // The mock never changes its catching-up state.
    };
  }

  terminal(session: string): MockTerminalChannel {
    return new MockTerminalChannel(this.createTerminalHost(session));
  }

  close(): void {
    if (this.closed) {
      return;
    }
    this.closed = true;
    for (const channel of [...this.allChannels]) {
      channel.close();
    }
    for (const timer of this.timers) {
      clearTimeout(timer);
    }
    this.timers.clear();
    this.authRequiredListeners.clear();
    this.setStatus('offline');
  }

  private setSignedIn(signedIn: boolean): void {
    if (this.signedIn === signedIn) {
      return;
    }
    this.signedIn = signedIn;
    for (const listener of [...this.authRequiredListeners]) {
      listener(!signedIn);
    }
  }

  private findPending(code: string): PairRequest | undefined {
    const request = this.pairRequestStore.find((entry) => entry.code === code);
    if (request === undefined) {
      return undefined;
    }
    const expires = Date.parse(request.expiresAt);
    if (Number.isFinite(expires) && expires <= this.now()) {
      this.pairRequestStore = this.pairRequestStore.filter((entry) => entry.code !== code);
      return undefined;
    }
    return request;
  }

  private seedPairRequests(): PairRequest[] {
    const now = this.now();
    return [
      {
        id: 'pr_1',
        code: 'KQ7-M4X',
        name: 'workstation',
        machine: 'workstation',
        createdAt: new Date(now - 120_000).toISOString(),
        expiresAt: new Date(now + PAIR_TTL_MS - 12_000).toISOString(),
      },
      {
        id: 'pr_2',
        code: 'HX2-9TB',
        name: 'spark-03',
        machine: 'spark-03',
        createdAt: new Date(now - 60_000).toISOString(),
        expiresAt: new Date(now + PAIR_TTL_MS + 60_000).toISOString(),
      },
    ];
  }

  private seedMachines(): PairedMachine[] {
    const now = this.now();
    const at = (offsetMs: number): string => new Date(now - offsetMs).toISOString();
    return [
      {
        id: 1,
        name: 'laptop',
        machine: 'laptop',
        pairedAt: at(30 * 86_400_000),
        lastSeenAt: at(10_000),
        revoked: false,
        internal: false,
        allowedTerminal: true,
      },
      {
        id: 2,
        name: 'spark-01',
        machine: 'spark-01',
        pairedAt: at(20 * 86_400_000),
        lastSeenAt: at(20_000),
        revoked: false,
        internal: false,
        allowedTerminal: true,
      },
      {
        id: 3,
        name: 'spark-02',
        machine: 'spark-02',
        pairedAt: at(20 * 86_400_000),
        lastSeenAt: at(4 * 60_000),
        revoked: false,
        internal: false,
        allowedTerminal: false,
      },
      {
        id: 4,
        name: 'hub',
        machine: 'hub',
        pairedAt: at(30 * 86_400_000),
        lastSeenAt: at(0),
        revoked: false,
        internal: true,
        allowedTerminal: true,
      },
      {
        id: 5,
        name: 'old-desktop',
        machine: 'old-desktop',
        pairedAt: at(60 * 86_400_000),
        lastSeenAt: at(12 * 86_400_000),
        revoked: true,
        internal: false,
        allowedTerminal: false,
      },
    ];
  }

  private createTerminalHost(session: string): MockTerminalHost {
    return {
      session,
      schedule: (delayMs, run) => {
        this.schedule(delayMs, run);
      },
      buffer: () => this.outputBuffers.get(session) ?? '',
      endedExit: () => this.endedSessions.get(session) ?? null,
      registerChannel: (channel) => {
        this.allChannels.add(channel);
      },
      registerOpen: (channel) => {
        let channels = this.openChannels.get(session);
        if (channels === undefined) {
          channels = new Set<MockTerminalChannel>();
          this.openChannels.set(session, channels);
        }
        channels.add(channel);
      },
      unregister: (channel) => {
        this.allChannels.delete(channel);
        this.openChannels.get(session)?.delete(channel);
      },
      openCount: () => this.openChannels.get(session)?.size ?? 0,
      notifyViews: () => {
        this.notifyViews(session);
      },
    };
  }

  private closeChannelsForMachine(machine: string): void {
    for (const [session, channels] of [...this.openChannels]) {
      if (this.terminalSessions.get(session)?.machine !== machine) {
        continue;
      }
      for (const channel of [...channels]) {
        channel.close();
      }
    }
  }

  private notifyViews(session: string): void {
    const channels = this.openChannels.get(session);
    if (channels === undefined) {
      return;
    }
    const views = 1 + channels.size;
    for (const channel of [...channels]) {
      channel.notifyViews(views);
    }
  }

  private applyTerminalFromRaw(raw: unknown): void {
    const parsed = parseEvent(raw);
    if (parsed.ok) {
      this.applyTerminal(parsed.event);
    }
  }

  private applyTerminal(event: CrucibleEvent): void {
    const session = event.session;
    if (session === null) {
      return;
    }

    if (event.kind === 'session.start') {
      const data = sessionEventData(event);
      const existing = this.terminalSessions.get(session);
      if (existing === undefined) {
        this.terminalSessions.set(session, {
          machine: event.machine,
          harness: event.harness,
          cwd: data.cwd ?? '',
          startedAt: event.ts,
          name: sessionLabel(session, data.cwd, event.harness),
        });
      } else {
        // A restart under the same id keeps the tab's original name.
        this.terminalSessions.set(session, {
          ...existing,
          machine: event.machine,
          harness: event.harness,
          cwd: data.cwd ?? existing.cwd,
          startedAt: event.ts,
        });
      }
      this.endedSessions.delete(session);
    }

    const text = terminalLinesFor(event);
    if (text !== '') {
      const previous = this.outputBuffers.get(session) ?? '';
      this.outputBuffers.set(session, appendToOutputBuffer(previous, text));
      const channels = this.openChannels.get(session);
      if (channels !== undefined) {
        for (const channel of [...channels]) {
          channel.pushOutput(text);
        }
      }
    }

    if (event.kind === 'session.start') {
      this.endedSessions.delete(session);
    }

    if (event.kind === 'session.end') {
      this.terminalSessions.delete(session);
      const exit: TerminalExit = { code: MOCK_EXIT_CODE, at: event.ts };
      this.endedSessions.set(session, exit);
      const channels = this.openChannels.get(session);
      if (channels !== undefined) {
        for (const channel of [...channels]) {
          channel.pushExit(exit);
        }
      }
    }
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

  private schedule(delayMs: number, run: () => void): void {
    if (this.closed) {
      return;
    }
    const timer = setTimeout(
      () => {
        this.timers.delete(timer);
        if (this.closed) {
          return;
        }
        run();
      },
      Math.max(0, delayMs),
    );
    this.timers.add(timer);
  }

  private runLoop(): void {
    if (this.closed) {
      return;
    }
    this.loopCount += 1;
    const sessionId = createSessionId(this.random);
    this.metricSessionId = sessionId;
    const context: ScenarioContext = {
      machine: 'laptop',
      sessionId,
      childSessionId: CHILD_SESSION_ID,
      loop: this.loopCount,
      nextId: () => `evt_${this.ulid()}`,
      now: this.now,
    };

    let elapsed = 0;
    for (const step of SCENARIO) {
      elapsed += step.afterMs;
      this.schedule(elapsed / this.speed, () => {
        this.emit(step.build(context));
      });
    }

    if (this.loop) {
      this.schedule((elapsed + LOOP_DELAY_MS) / this.speed, () => {
        this.runLoop();
      });
    }
  }

  private runMetrics(): void {
    if (this.closed) {
      return;
    }

    const sessionId = this.metricSessionId;
    if (sessionId !== null) {
      const context: ScenarioContext = {
        machine: 'laptop',
        sessionId,
        childSessionId: CHILD_SESSION_ID,
        loop: this.loopCount,
        nextId: () => `evt_${this.ulid()}`,
        now: this.now,
      };
      for (const raw of metricTickEvents(context, this.metricTick)) {
        this.emit(raw);
      }
      this.metricTick += 1;
    }

    this.schedule(METRIC_TICK_MS / this.speed, () => {
      this.runMetrics();
    });
  }

  private trackApproval(raw: unknown): void {
    const parsed = parseEvent(raw);
    if (!parsed.ok) {
      return;
    }

    const event = parsed.event;
    const fields = approvalFields(event);
    if (event.kind === 'approval.request') {
      const requestId =
        fields.approval_id !== undefined && fields.approval_id !== ''
          ? fields.approval_id
          : event.id;
      this.approvals.set(requestId, { request: event, decided: false });
      return;
    }

    if (event.kind === 'approval.decision') {
      const requestId = fields.approval_id;
      if (requestId === undefined || requestId === '') {
        return;
      }
      const record = this.approvals.get(requestId);
      if (record !== undefined) {
        record.decided = true;
      }
    }
  }

  private emit(raw: unknown): void {
    this.history.push(raw);
    if (this.history.length > HISTORY_LIMIT) {
      this.history.shift();
    }
    this.trackApproval(raw);
    this.deliver(raw);
    this.applyTerminalFromRaw(raw);
  }

  private deliver(raw: unknown): void {
    for (const listener of [...this.eventListeners]) {
      listener(raw);
    }
  }
}
