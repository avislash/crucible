/// <reference types="node" />
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { Profiler } from 'react';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { HubClient, HubStatus, TerminalChannel, Unsubscribe } from '../api/client';
import { SelectionProvider } from '../state/SelectionProvider';
import { HubProvider } from '../state/hub';
import { LiveMap } from './LiveMap';

const ROOT = 'cs_0123456789abcdef';
const ROOT_TWO = 'cs_1111111111111111';
const ROOT_THREE = 'cs_2222222222222222';
const HOSTED_HOOK = 'cs_579c7c71a0beef01';
const HOSTED_GATEWAY = 'cc_c356162f-d0e1-4f6a-9b2c-123456789abc';
const CLAUDE_ID = 'c356162f-d0e1-4f6a-9b2c-123456789abc';
const ID_CHARS = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

let eventCounter = 0;

function nextEventId(): string {
  let value = eventCounter;
  eventCounter += 1;
  let out = '';
  for (let index = 0; index < 26; index += 1) {
    out = `${ID_CHARS[value % 32] ?? '0'}${out}`;
    value = Math.floor(value / 32);
  }
  return `evt_${out}`;
}

function makeEvent(
  overrides: Readonly<Record<string, unknown>>,
): Readonly<Record<string, unknown>> {
  return {
    v: 1,
    id: nextEventId(),
    ts: new Date(Date.now()).toISOString(),
    machine: 'laptop',
    session: ROOT,
    parent_session: null,
    harness: 'claude-code',
    kind: 'session.start',
    source: 'claude',
    target: '',
    data: {},
    ...overrides,
  };
}

class TestClient implements HubClient {
  readonly name = 'test';
  private readonly statusValue: HubStatus = 'live';
  private readonly eventListeners = new Set<(raw: unknown) => void>();
  private readonly statusListeners = new Set<(status: HubStatus) => void>();
  private readonly backfill: readonly unknown[];

  constructor(backfill: readonly unknown[] = []) {
    this.backfill = backfill;
  }

  status(): HubStatus {
    return this.statusValue;
  }

  onStatus(listener: (status: HubStatus) => void): Unsubscribe {
    this.statusListeners.add(listener);
    return () => {
      this.statusListeners.delete(listener);
    };
  }

  recent(limit: number): Promise<readonly unknown[]> {
    return Promise.resolve(this.backfill.slice(-Math.max(0, Math.floor(limit))));
  }

  subscribe(listener: (raw: unknown) => void): Unsubscribe {
    this.eventListeners.add(listener);
    return () => {
      this.eventListeners.delete(listener);
    };
  }

  terminal(session: string): TerminalChannel {
    throw new Error(`terminal ${session} is not used in this test`);
  }

  setMachineTerminalAllowed(): Promise<void> {
    return Promise.resolve();
  }

  terminals(): Promise<never[]> {
    return Promise.resolve([]);
  }

  decide(): Promise<void> {
    return Promise.resolve();
  }

  reconnect(): void {
    // The test client is always live.
  }

  catchingUp(): boolean {
    return false;
  }

  onCatchingUp(): Unsubscribe {
    return () => {
      // The test client never catches up.
    };
  }

  authRequired(): boolean {
    return false;
  }

  onAuthRequired(): Unsubscribe {
    return () => {
      // The test client is always signed in.
    };
  }

  me(): Promise<{ username: string }> {
    return Promise.resolve({ username: 'admin' });
  }

  login(): Promise<void> {
    return Promise.resolve();
  }

  logout(): Promise<void> {
    return Promise.resolve();
  }

  pairRequests(): Promise<never[]> {
    return Promise.resolve([]);
  }

  approvePair(): Promise<void> {
    return Promise.resolve();
  }

  denyPair(): Promise<void> {
    return Promise.resolve();
  }

  machines(): Promise<never[]> {
    return Promise.resolve([]);
  }

  revokeMachine(): Promise<void> {
    return Promise.resolve();
  }

  removeMachine(): Promise<void> {
    return Promise.resolve();
  }

  close(): void {
    this.eventListeners.clear();
    this.statusListeners.clear();
  }

  emit(raw: unknown): void {
    for (const listener of [...this.eventListeners]) {
      listener(raw);
    }
  }
}

function renderMap(client: TestClient): ReturnType<typeof render> {
  return render(
    <SelectionProvider>
      <HubProvider client={client}>
        <LiveMap />
      </HubProvider>
    </SelectionProvider>,
  );
}

async function emitAll(client: TestClient, raws: readonly unknown[]): Promise<void> {
  await act(async () => {
    for (const raw of raws) {
      client.emit(raw);
    }
    await Promise.resolve();
  });
}

function readCss(): string {
  return readFileSync(join(dirname(fileURLToPath(import.meta.url)), 'LiveMap.module.css'), 'utf8');
}

function hostedHookEvent(
  overrides: Readonly<Record<string, unknown>> = {},
): Readonly<Record<string, unknown>> {
  return makeEvent({
    session: HOSTED_HOOK,
    kind: 'session.start',
    source: 'claude',
    data: {
      claude_session_id: CLAUDE_ID,
      cwd: '/home/avi/repos/forge/crucible',
      model: 'claude-opus-5-5',
    },
    ...overrides,
  });
}

function hostedGatewayEvent(
  overrides: Readonly<Record<string, unknown>> = {},
): Readonly<Record<string, unknown>> {
  return makeEvent({
    session: HOSTED_GATEWAY,
    kind: 'model.response',
    source: 'gateway',
    data: {
      claude_session_id: CLAUDE_ID,
      provider: 'anthropic',
      model: 'claude-opus-5-5',
      model_family: 'opus',
      class: 'turn',
      context_tokens: 780076,
      context_window: 1000000,
      tokens_per_s: 55,
    },
    ...overrides,
  });
}

describe('LiveMap', () => {
  it('renders agent cores, stations, model stations and the hub band with names', async () => {
    const client = new TestClient();
    const { container } = renderMap(client);

    await emitAll(client, [
      makeEvent({ kind: 'session.start', data: { model: 'claude-opus-5-5' } }),
      makeEvent({
        kind: 'model.response',
        data: {
          model: 'claude-opus-5-5',
          provider: 'anthropic',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 50,
          cache_write: 0,
          cache_read: 20,
          context_tokens: 124000,
          context_window: 200000,
          tokens_per_s: 55,
        },
      }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1' },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1' },
      }),
    ]);

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'Claude Code · 0123 agent, 62% context' }),
      ).toBeInTheDocument();
    });
    expect(
      screen.getByRole('button', { name: 'Shell (Claude Code · 0123), 1 command' }),
    ).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Anthropic model, 55 tok/s' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /Hub, gateway and MCP/ })).toHaveTextContent(
      'hub · gateway + MCP',
    );

    const svg = container.querySelector('svg');
    expect(svg).not.toBeNull();
    expect(svg).toHaveAttribute('aria-hidden', 'true');
  });

  it('labels the agent with the project folder and short id and keeps the harness badge', async () => {
    const client = new TestClient();
    const { container } = renderMap(client);

    await emitAll(client, [
      makeEvent({
        kind: 'session.start',
        data: { model: 'claude-opus-5-5', cwd: '/home/avi/repos/forge/crucible' },
      }),
      makeEvent({
        kind: 'model.response',
        data: {
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          model_family: 'opus',
          class: 'turn',
          context_tokens: 50000,
          context_window: 200000,
          tokens_in: 1200,
          tokens_out: 150,
          cache_write: 200,
          cache_read: 1024,
          thinking: 40,
          ttft_ms: 640,
          tokens_per_s: 55.2,
        },
      }),
    ]);

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'crucible · 0123 agent, 25% context' }),
      ).toBeInTheDocument();
    });
    expect(screen.getByRole('button', { name: 'Anthropic model, 55 tok/s' })).toBeInTheDocument();
    const core = container.querySelector('button[aria-label="crucible · 0123 agent, 25% context"]');
    expect(core).toHaveTextContent('25%');
    expect(core).toHaveTextContent('crucible · 0123');
    expect(core).toHaveTextContent('Claude Code');
    expect(core).toHaveAttribute('title', 'crucible · 0123');
    const spans = [...(core?.querySelectorAll('span') ?? [])];
    expect(spans.some((span) => span.textContent === 'crucible')).toBe(true);
    expect(spans.some((span) => span.textContent === '0123')).toBe(true);
  });

  it('fits the folder and four-character id on separate lines', () => {
    const css = readCss();
    expect(css).toMatch(/\.coreName\s*\{[^}]*flex-direction:\s*column/);
    expect(css).toMatch(/\.coreId\s*\{[^}]*white-space:\s*nowrap/);
  });

  it('joins hook and gateway events for one hosted session into one agent', async () => {
    const client = new TestClient();
    renderMap(client);

    await emitAll(client, [hostedHookEvent(), hostedGatewayEvent()]);

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'crucible · 579c agent, 78% context' }),
      ).toBeInTheDocument();
    });
    expect(
      screen.getByRole('button', { name: 'crucible · 579c agent, 78% context' }),
    ).toHaveAttribute('title', 'crucible · 579c');
    expect(screen.queryByRole('button', { name: /c356 agent/ })).not.toBeInTheDocument();
  });

  it('joins hosted hook and gateway events when gateway events arrive first', async () => {
    const client = new TestClient();
    renderMap(client);

    await emitAll(client, [hostedGatewayEvent(), hostedHookEvent()]);

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'crucible · 579c agent, 78% context' }),
      ).toBeInTheDocument();
    });
    expect(screen.queryByRole('button', { name: /c356 agent/ })).not.toBeInTheDocument();
  });

  it('keeps an unhosted session on its cc_ id', async () => {
    const client = new TestClient();
    renderMap(client);

    await emitAll(client, [
      makeEvent({
        session: HOSTED_GATEWAY,
        kind: 'session.start',
        data: {
          claude_session_id: CLAUDE_ID,
          cwd: '/work/app',
          model: 'claude-opus-5-5',
        },
      }),
      makeEvent({
        session: HOSTED_GATEWAY,
        kind: 'model.response',
        source: 'gateway',
        data: {
          claude_session_id: CLAUDE_ID,
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          context_tokens: 780076,
          context_window: 1000000,
        },
      }),
    ]);

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'app · c356 agent, 78% context' }),
      ).toBeInTheDocument();
    });
  });

  it('never merges two different hosted sessions', async () => {
    const client = new TestClient();
    renderMap(client);
    const secondClaude = 'aaaaaaaa-aaaa-4aaa-9aaa-aaaaaaaaaaaa';

    await emitAll(client, [
      hostedHookEvent(),
      hostedGatewayEvent(),
      makeEvent({
        session: 'cs_aaaaaaaaaaaaaaaa',
        kind: 'session.start',
        data: {
          claude_session_id: secondClaude,
          cwd: '/work/other',
          model: 'claude-opus-5-5',
        },
      }),
      makeEvent({
        session: `cc_${secondClaude}`,
        kind: 'model.response',
        source: 'gateway',
        data: {
          claude_session_id: secondClaude,
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          class: 'turn',
          context_tokens: 500000,
          context_window: 1000000,
        },
      }),
    ]);

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'crucible · 579c agent, 78% context' }),
      ).toBeInTheDocument();
      expect(
        screen.getByRole('button', { name: 'other · aaaa agent, 50% context' }),
      ).toBeInTheDocument();
    });
  });

  it('keeps showing a dash percentage when context_window is missing', async () => {
    const client = new TestClient();
    const { container } = renderMap(client);

    await emitAll(client, [
      makeEvent({ kind: 'session.start', data: { model: 'claude-opus-5-5' } }),
      makeEvent({
        kind: 'model.response',
        data: {
          provider: 'anthropic',
          model: 'claude-opus-5-5',
          model_family: 'opus',
          class: 'turn',
          context_tokens: 50000,
          tokens_in: 1200,
          tokens_out: 150,
          cache_write: 200,
          cache_read: 1024,
          thinking: 40,
          ttft_ms: 640,
          tokens_per_s: 55.2,
        },
      }),
    ]);

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'Claude Code · 0123 agent, context unknown' }),
      ).toBeInTheDocument();
    });
    const core = container.querySelector(
      'button[aria-label="Claude Code · 0123 agent, context unknown"]',
    );
    expect(core).toHaveTextContent('—%');
  });

  it('keeps an old model.response without provider, model_family or context_window on the map', async () => {
    const client = new TestClient();
    const { container } = renderMap(client);

    await emitAll(client, [
      makeEvent({ kind: 'session.start', data: { model: 'claude-opus-5-5' } }),
      makeEvent({
        kind: 'model.response',
        data: {
          model: 'claude-opus-5-5',
          class: 'turn',
          tokens_in: 100,
          tokens_out: 50,
          tokens_per_s: 20,
        },
      }),
    ]);

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'Claude Code · 0123 agent, context unknown' }),
      ).toBeInTheDocument();
    });
    expect(screen.getByRole('button', { name: 'other model, 20 tok/s' })).toBeInTheDocument();
    const core = container.querySelector(
      'button[aria-label="Claude Code · 0123 agent, context unknown"]',
    );
    expect(core).toHaveTextContent('—%');
  });

  it('toggles aria-pressed for cores and stations through the shared selection', async () => {
    const client = new TestClient();
    renderMap(client);

    await emitAll(client, [
      makeEvent({ kind: 'session.start' }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1' },
      }),
      makeEvent({
        kind: 'tool.end',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1' },
      }),
    ]);

    const agent = await screen.findByRole('button', { name: /Claude Code · 0123 agent/ });
    const station = screen.getByRole('button', { name: /Shell \(Claude Code · 0123\)/ });

    expect(agent).toHaveAttribute('aria-pressed', 'false');
    await userEvent.click(agent);
    expect(agent).toHaveAttribute('aria-pressed', 'true');

    await userEvent.click(station);
    expect(station).toHaveAttribute('aria-pressed', 'true');
    expect(agent).toHaveAttribute('aria-pressed', 'false');

    await userEvent.click(station);
    expect(station).toHaveAttribute('aria-pressed', 'false');
  });

  it('dims nodes that are not linked to the selection', async () => {
    const client = new TestClient();
    renderMap(client);

    await emitAll(client, [
      makeEvent({ kind: 'session.start', session: ROOT }),
      makeEvent({ kind: 'session.start', session: ROOT_TWO }),
      makeEvent({
        kind: 'tool.start',
        session: ROOT,
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1' },
      }),
      makeEvent({
        kind: 'tool.end',
        session: ROOT,
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1' },
      }),
    ]);

    const agents = await screen.findAllByRole('button', { name: /Claude Code · \w{4} agent/ });
    expect(agents).toHaveLength(2);
    const first = agents[0];
    if (first === undefined) {
      return;
    }
    await userEvent.click(first);

    const dimmed = agents.find((agent) => agent.getAttribute('aria-pressed') === 'false');
    expect(dimmed?.style.opacity).toBe('0.3');
    const selected = agents.find((agent) => agent.getAttribute('aria-pressed') === 'true');
    expect(selected?.style.opacity).toBe('1');

    const hub = screen.getByRole('button', { name: /Hub, gateway and MCP/ });
    expect(hub.style.opacity).toBe('0.5');
  });

  it('reuses pulse elements while a spoke stays live', async () => {
    const client = new TestClient();
    const { container } = renderMap(client);

    await emitAll(client, [
      makeEvent({ kind: 'session.start' }),
      makeEvent({
        kind: 'tool.start',
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 't1' },
      }),
    ]);

    await waitFor(() => {
      expect(container.querySelector('[data-pulse]')).not.toBeNull();
    });
    const first = container.querySelector('[data-pulse]');

    await emitAll(client, [makeEvent({ kind: 'prompt', data: { prompt: 'hello' } })]);

    const second = container.querySelector('[data-pulse]');
    expect(second).not.toBeNull();
    expect(second).toBe(first);
  });

  it('batches store updates into a single render', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));

    const client = new TestClient();
    let commits = 0;
    render(
      <Profiler
        id="map"
        onRender={() => {
          commits += 1;
        }}
      >
        <SelectionProvider>
          <HubProvider client={client}>
            <LiveMap />
          </HubProvider>
        </SelectionProvider>
      </Profiler>,
    );

    await act(async () => {
      await Promise.resolve();
    });

    await emitAll(client, [
      makeEvent({ kind: 'session.start', session: ROOT }),
      makeEvent({ kind: 'session.start', session: ROOT_TWO }),
      makeEvent({ kind: 'session.start', session: ROOT_THREE }),
    ]);
    const afterAgents = commits;

    const batch = Array.from({ length: 20 }, (_, index) => {
      const session = index % 3 === 0 ? ROOT : index % 3 === 1 ? ROOT_TWO : ROOT_THREE;
      const tool = index % 2 === 0 ? 'Bash' : 'Read';
      return makeEvent({
        kind: index % 2 === 0 ? 'tool.start' : 'tool.end',
        session,
        target: tool,
        data: { tool, tool_use_id: `batch-${index}` },
      });
    });
    await emitAll(client, batch);

    expect(commits - afterAgents).toBeLessThanOrEqual(1);

    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('stays batched with three agents at 20 events per second for sixty seconds', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-24T14:00:00.000Z'));

    const client = new TestClient();
    let commits = 0;
    render(
      <Profiler
        id="map"
        onRender={() => {
          commits += 1;
        }}
      >
        <SelectionProvider>
          <HubProvider client={client}>
            <LiveMap />
          </HubProvider>
        </SelectionProvider>
      </Profiler>,
    );

    await act(async () => {
      await Promise.resolve();
    });

    await emitAll(client, [
      makeEvent({ kind: 'session.start', session: ROOT }),
      makeEvent({ kind: 'session.start', session: ROOT_TWO }),
      makeEvent({ kind: 'session.start', session: ROOT_THREE }),
    ]);
    const afterAgents = commits;

    for (let second = 0; second < 60; second += 1) {
      const batch = Array.from({ length: 20 }, (_, index) => {
        const session = index % 3 === 0 ? ROOT : index % 3 === 1 ? ROOT_TWO : ROOT_THREE;
        const tool = index % 2 === 0 ? 'Bash' : 'Read';
        return makeEvent({
          kind: index % 2 === 0 ? 'tool.start' : 'tool.end',
          session,
          target: tool,
          data: { tool, tool_use_id: `load-${second}-${index}` },
        });
      });
      await act(async () => {
        vi.advanceTimersByTime(1000);
        for (const raw of batch) {
          client.emit(raw);
        }
        await Promise.resolve();
      });
    }

    // One event batch and at most two useNow ticks per simulated second.
    expect(commits - afterAgents).toBeLessThanOrEqual(60 * 3 + 5);

    vi.clearAllTimers();
    vi.useRealTimers();
  });

  it('keeps a session graph after 6,000 events of other sessions evict its raw events', async () => {
    const client = new TestClient();
    renderMap(client);

    await emitAll(client, [
      makeEvent({ kind: 'session.start', session: ROOT }),
      makeEvent({
        kind: 'tool.start',
        session: ROOT,
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'old-1' },
      }),
      makeEvent({
        kind: 'tool.end',
        session: ROOT,
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'old-1' },
      }),
      makeEvent({
        kind: 'tool.start',
        session: ROOT,
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'old-2' },
      }),
      makeEvent({
        kind: 'tool.end',
        session: ROOT,
        target: 'Bash',
        data: { tool: 'Bash', tool_use_id: 'old-2' },
      }),
      makeEvent({ kind: 'session.start', session: ROOT_TWO }),
      makeEvent({ kind: 'session.start', session: ROOT_THREE }),
    ]);

    const others = Array.from({ length: 6000 }, (_, index) =>
      makeEvent({
        kind: 'prompt',
        session: index % 2 === 0 ? ROOT_TWO : ROOT_THREE,
        data: { prompt: `p${index}` },
      }),
    );
    await act(async () => {
      for (const raw of others) {
        client.emit(raw);
      }
      await Promise.resolve();
    });

    await waitFor(() => {
      expect(
        screen.getByRole('button', { name: 'Shell (Claude Code · 0123), 2 commands' }),
      ).toBeInTheDocument();
    });
  });

  it('declares reduced-motion and hidden-panel behaviour in CSS', () => {
    const css = readCss();

    expect(css).toContain('@media (prefers-reduced-motion: reduce)');
    expect(css).toContain('animation-play-state: paused');
    expect(css).toMatch(/\.pulse\s*\{[^}]*display:\s*none/);
    expect(css).toMatch(/\.liveDot\s*\{[^}]*display:\s*block/);
    expect(css).toMatch(/\.spinner\s*\{[^}]*border-style:\s*solid/);
    expect(css).toMatch(/\.orbit\s*\{[^}]*display:\s*none/);
    expect(css).toMatch(/\.waveWrap\s*\{[^}]*display:\s*none/);
  });
});

afterEach(() => {
  vi.clearAllTimers();
  vi.useRealTimers();
});
