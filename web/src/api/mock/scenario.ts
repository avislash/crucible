import type { EventKind, Span } from '../event';
import { approvalData, contextData, metricData, modelData } from './provisional';

export interface ScenarioContext {
  readonly machine: string;
  readonly sessionId: string;
  readonly childSessionId: string;
  readonly loop: number;
  readonly nextId: () => string;
  readonly now: () => number;
}

export interface ScenarioStep {
  readonly afterMs: number;
  readonly build: (context: ScenarioContext) => Readonly<Record<string, unknown>>;
}

interface EventInit {
  readonly kind: EventKind;
  readonly session: string | null;
  readonly parentSession?: string | null;
  readonly machine?: string;
  readonly target?: string;
  readonly span?: Span;
  readonly data: Readonly<Record<string, unknown>>;
}

function buildEvent(context: ScenarioContext, init: EventInit): Readonly<Record<string, unknown>> {
  const event: Record<string, unknown> = {
    v: 1,
    id: context.nextId(),
    ts: new Date(context.now()).toISOString(),
    machine: init.machine ?? context.machine,
    session: init.session,
    parent_session: init.parentSession ?? null,
    harness: 'claude-code',
    kind: init.kind,
    source: 'claude',
    target: init.target ?? '',
    data: init.data,
  };
  if (init.span !== undefined) {
    event.span = init.span;
  }
  return event;
}

function spanFor(context: ScenarioContext, spanId: string): Span {
  return {
    trace_id: `trace-demo-${context.loop}`,
    span_id: spanId,
  };
}

function promptFor(context: ScenarioContext, suffix: string): string {
  return `prompt_demo_${context.loop}_${suffix}`;
}

function withPromptId(
  data: Readonly<Record<string, unknown>>,
  promptId: string,
): Readonly<Record<string, unknown>> {
  return { ...data, prompt_id: promptId };
}

function toolUseId(context: ScenarioContext, suffix: string): string {
  return `toolu_demo_${context.loop}_${suffix}`;
}

function approvalId(context: ScenarioContext, suffix: string): string {
  return `approval_demo_${context.loop}_${suffix}`;
}

function agentId(context: ScenarioContext, suffix: string): string {
  return `agent_demo_${context.loop}_${suffix}`;
}

function internalAgentId(context: ScenarioContext, suffix: string): string {
  return `agent_internal_${context.loop}_${suffix}`;
}

/**
 * PROVISIONAL metric names and values until the hub's event contract and the
 * machine registry (M6) define them. The hub reports CPU, RAM and disk and no
 * power; the client and both sparks report GPU, memory, temperature and power.
 */
export const METRIC_TICK_MS = 1000;

interface HostMetricProfile {
  readonly host: string;
  readonly cpu: number;
  readonly memory: number;
  readonly gpu?: number;
  readonly temperature?: number;
  readonly power?: number;
  readonly disk?: number;
}

const HOST_METRICS: readonly HostMetricProfile[] = [
  { host: 'laptop', cpu: 37.2, memory: 12.4, gpu: 4.1, temperature: 61.5, power: 38.0 },
  { host: 'hub', cpu: 14.6, memory: 6.3, disk: 184.2 },
  { host: 'spark-01', cpu: 22.8, memory: 41.7, gpu: 63.4, temperature: 58.2, power: 91.3 },
  { host: 'spark-02', cpu: 19.4, memory: 39.2, gpu: 71.8, temperature: 60.1, power: 96.7 },
];

interface MetricReading {
  readonly name: string;
  readonly value: number;
  readonly unit: string;
}

function vary(base: number, tick: number, spread: number): number {
  const offset = Math.sin((tick + base) / 3) * spread;
  return Math.round((base + offset) * 10) / 10;
}

function readingsFor(profile: HostMetricProfile, tick: number): readonly MetricReading[] {
  const readings: MetricReading[] = [
    { name: 'cpu_percent', value: vary(profile.cpu, tick, 2), unit: '%' },
    { name: 'memory_gb', value: vary(profile.memory, tick, 0.4), unit: 'GB' },
  ];
  if (profile.gpu !== undefined) {
    readings.push({ name: 'gpu_percent', value: vary(profile.gpu, tick, 3), unit: '%' });
  }
  if (profile.temperature !== undefined) {
    readings.push({ name: 'temperature_c', value: vary(profile.temperature, tick, 1), unit: '°C' });
  }
  if (profile.power !== undefined) {
    readings.push({ name: 'power_w', value: vary(profile.power, tick, 2), unit: 'W' });
  }
  if (profile.disk !== undefined) {
    readings.push({ name: 'disk_gb', value: vary(profile.disk, tick, 0.3), unit: 'GB' });
  }
  return readings;
}

function metricEvent(
  context: ScenarioContext,
  host: string,
  reading: MetricReading,
): Readonly<Record<string, unknown>> {
  return buildEvent(context, {
    kind: 'metric',
    session: context.sessionId,
    machine: host,
    data: metricData({ host, name: reading.name, value: reading.value, unit: reading.unit }),
  });
}

/**
 * Emits one steady metric tick for every mock host. MockHub repeats this every
 * METRIC_TICK_MS so the hardware panel can show "1 s" across scenario loops.
 */
export function metricTickEvents(
  context: ScenarioContext,
  tick: number,
): readonly Readonly<Record<string, unknown>>[] {
  const events: Readonly<Record<string, unknown>>[] = [];
  for (const profile of HOST_METRICS) {
    for (const reading of readingsFor(profile, tick)) {
      events.push(metricEvent(context, profile.host, reading));
    }
  }
  return events;
}

function metricStepsForTick(tick: number): readonly ScenarioStep[] {
  const steps: ScenarioStep[] = [];
  for (const profile of HOST_METRICS) {
    for (const reading of readingsFor(profile, tick)) {
      steps.push({
        afterMs: 0,
        build: (context) => metricEvent(context, profile.host, reading),
      });
    }
  }
  return steps;
}

const METRIC_STEPS: readonly ScenarioStep[] = metricStepsForTick(0);

export const SCENARIO: readonly ScenarioStep[] = [
  {
    afterMs: 0,
    build: (context) =>
      buildEvent(context, {
        kind: 'session.start',
        session: context.sessionId,
        data: {
          claude_session_id: context.sessionId,
          cwd: '/work/example-project',
          transcript_path: '/work/example-project/.crucible/transcript.jsonl',
          hook_event_name: 'SessionStart',
          source: 'startup',
          model: 'claude-opus-5-5',
        },
      }),
  },
  ...METRIC_STEPS,
  {
    afterMs: 500,
    build: (context) =>
      buildEvent(context, {
        kind: 'prompt',
        session: context.sessionId,
        data: {
          prompt: 'Run the test suite and fix the failing build.',
          origin: 'user',
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 200,
    build: (context) =>
      buildEvent(context, {
        kind: 'model.request',
        session: context.sessionId,
        data: withPromptId(
          modelData({
            model: 'claude-opus-5-5',
            provider: 'anthropic',
            model_family: 'opus',
            class: 'turn',
            tokens_in: 1420,
            tokens_out: 0,
            cache_write: 0,
            cache_read: 1024,
            thinking: 0,
            context_tokens: 2444,
            context_window: 200000,
            ttft_ms: 0,
            tokens_per_s: 0,
            stop_reason: 'tool_use',
          }),
          promptFor(context, '1'),
        ),
      }),
  },
  {
    afterMs: 900,
    build: (context) =>
      buildEvent(context, {
        kind: 'model.response',
        session: context.sessionId,
        data: withPromptId(
          modelData({
            model: 'claude-opus-5-5',
            provider: 'anthropic',
            model_family: 'opus',
            class: 'turn',
            tokens_in: 1420,
            tokens_out: 212,
            cache_write: 0,
            cache_read: 1024,
            thinking: 0,
            context_tokens: 2444,
            context_window: 200000,
            ttft_ms: 640,
            tokens_per_s: 54.2,
            stop_reason: 'tool_use',
          }),
          promptFor(context, '1'),
        ),
      }),
  },
  {
    // PROVISIONAL: a generation that stays open for more than five seconds so
    // the map's spinner is exercised. The matching response is emitted near
    // the end of the loop; both steps use afterMs 0, so the loop length is
    // unchanged.
    afterMs: 0,
    build: (context) =>
      buildEvent(context, {
        kind: 'model.request',
        session: context.sessionId,
        data: withPromptId(
          modelData({
            model: 'claude-opus-5-5',
            provider: 'anthropic',
            model_family: 'opus',
            class: 'turn',
            tokens_in: 2444,
            tokens_out: 0,
            cache_write: 0,
            cache_read: 1024,
            thinking: 0,
            context_tokens: 2444,
            context_window: 200000,
            ttft_ms: 0,
            tokens_per_s: 0,
            stop_reason: 'tool_use',
          }),
          promptFor(context, 'long'),
        ),
      }),
  },
  {
    afterMs: 120,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.intent',
        session: context.sessionId,
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: toolUseId(context, '0001'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 60,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'Bash',
        span: spanFor(context, 'span-demo-bash'),
        data: {
          tool: 'Bash',
          input: { command: 'go test ./...' },
          tool_use_id: toolUseId(context, '0001'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 1400,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.sessionId,
        target: 'Bash',
        span: spanFor(context, 'span-demo-bash'),
        data: {
          tool: 'Bash',
          output: { stdout: 'ok example/project 0.42s' },
          tool_use_id: toolUseId(context, '0001'),
          duration_ms: 1380,
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'Read',
        span: spanFor(context, 'span-demo-read'),
        data: {
          tool: 'Read',
          input: { file_path: '/work/example-project/main.go' },
          tool_use_id: toolUseId(context, '0002'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 260,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.sessionId,
        target: 'Read',
        span: spanFor(context, 'span-demo-read'),
        data: {
          tool: 'Read',
          output: { lines: 42 },
          tool_use_id: toolUseId(context, '0002'),
          duration_ms: 240,
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'Edit',
        span: spanFor(context, 'span-demo-edit'),
        data: {
          tool: 'Edit',
          input: {
            file_path: '/work/example-project/main.go',
            old_string: 'TODO',
            new_string: 'done',
          },
          tool_use_id: toolUseId(context, '0003'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 320,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.sessionId,
        target: 'Edit',
        span: spanFor(context, 'span-demo-edit'),
        data: {
          tool: 'Edit',
          output: { changed: true },
          tool_use_id: toolUseId(context, '0003'),
          duration_ms: 300,
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 120,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'Task',
        span: spanFor(context, 'span-demo-task'),
        data: {
          tool: 'Task',
          input: { description: 'Find the failing test', subagent_type: 'Explore' },
          tool_use_id: toolUseId(context, 'task'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 60,
    build: (context) =>
      buildEvent(context, {
        kind: 'subagent.start',
        session: context.sessionId,
        target: 'Task',
        data: {
          agent_id: agentId(context, '01'),
          agent_type: 'Explore',
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'Grep',
        data: {
          tool: 'Grep',
          input: { pattern: 'TestMain' },
          tool_use_id: toolUseId(context, 'grep'),
          agent_id: agentId(context, '01'),
          agent_type: 'Explore',
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 200,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.sessionId,
        target: 'Grep',
        data: {
          tool: 'Grep',
          output: { matches: 2 },
          tool_use_id: toolUseId(context, 'grep'),
          duration_ms: 180,
          agent_id: agentId(context, '01'),
          agent_type: 'Explore',
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'subagent.end',
        session: context.sessionId,
        target: 'Task',
        data: {
          agent_id: agentId(context, '01'),
          agent_type: 'Explore',
          last_assistant_message: 'Found the failing test.',
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.sessionId,
        target: 'Task',
        data: {
          tool: 'Task',
          output: { result: 'Found the failing test.' },
          tool_use_id: toolUseId(context, 'task'),
          duration_ms: 520,
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'subagent.end',
        session: context.sessionId,
        target: '',
        data: {
          internal: true,
          agent_id: internalAgentId(context, '01'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'mcp__search__query',
        data: {
          tool: 'mcp__search__query',
          input: { query: 'release notes' },
          tool_use_id: toolUseId(context, 'mcp'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 300,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.sessionId,
        target: 'mcp__search__query',
        data: {
          tool: 'mcp__search__query',
          output: { results: 3 },
          tool_use_id: toolUseId(context, 'mcp'),
          duration_ms: 280,
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'Bash',
        span: spanFor(context, 'span-demo-vet'),
        data: {
          tool: 'Bash',
          input: { command: 'go vet ./...' },
          tool_use_id: toolUseId(context, 'vet'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 800,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.sessionId,
        target: 'Bash',
        span: spanFor(context, 'span-demo-vet'),
        data: {
          tool: 'Bash',
          error: 'exit status 1',
          is_interrupt: false,
          duration_ms: 780,
          tool_use_id: toolUseId(context, 'vet'),
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'approval.request',
        session: context.sessionId,
        target: 'Bash',
        data: withPromptId(
          approvalData({
            approval_id: approvalId(context, '01'),
            action: 'run-bash',
            rule: 'bash-allowlist',
            tool: 'Bash',
          }),
          promptFor(context, '1'),
        ),
      }),
  },
  {
    afterMs: 300,
    build: (context) =>
      buildEvent(context, {
        kind: 'approval.decision',
        session: context.sessionId,
        target: 'Bash',
        data: withPromptId(
          approvalData({
            approval_id: approvalId(context, '01'),
            action: 'run-bash',
            rule: 'bash-allowlist',
            tool: 'Bash',
            decision: 'approved',
            decided_by: 'owner',
          }),
          promptFor(context, '1'),
        ),
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'context',
        session: context.sessionId,
        data: withPromptId(
          contextData({ tokens_used: 2840, window: 200000 }),
          promptFor(context, '1'),
        ),
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'turn.end',
        session: context.sessionId,
        data: {
          last_assistant_message: 'The suite passes; I fixed the failing test.',
          prompt_id: promptFor(context, '1'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'session.start',
        session: context.childSessionId,
        parentSession: context.sessionId,
        data: {
          claude_session_id: context.childSessionId,
          cwd: '/work/example-project',
          hook_event_name: 'SessionStart',
          source: 'startup',
        },
      }),
  },
  {
    afterMs: 200,
    build: (context) =>
      buildEvent(context, {
        kind: 'prompt',
        session: context.childSessionId,
        parentSession: context.sessionId,
        data: {
          prompt: 'Run the child check.',
          origin: 'user',
          prompt_id: promptFor(context, 'child'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.childSessionId,
        parentSession: context.sessionId,
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go run ./cmd/check' },
          tool_use_id: toolUseId(context, 'child'),
          prompt_id: promptFor(context, 'child'),
        },
      }),
  },
  {
    afterMs: 400,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.childSessionId,
        parentSession: context.sessionId,
        target: 'Bash',
        data: {
          tool: 'Bash',
          output: { stdout: 'child check ok' },
          tool_use_id: toolUseId(context, 'child'),
          duration_ms: 620,
          prompt_id: promptFor(context, 'child'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'turn.end',
        session: context.childSessionId,
        parentSession: context.sessionId,
        data: {
          last_assistant_message: 'Child check passed.',
          prompt_id: promptFor(context, 'child'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'session.end',
        session: context.childSessionId,
        parentSession: context.sessionId,
        data: {
          claude_session_id: context.childSessionId,
          hook_event_name: 'SessionEnd',
          reason: 'exit',
          prompt_id: promptFor(context, 'child'),
        },
      }),
  },
  {
    afterMs: 200,
    build: (context) =>
      buildEvent(context, {
        kind: 'prompt',
        session: context.sessionId,
        data: {
          prompt: 'Child report: the suite passes.',
          origin: 'agent',
          prompt_id: promptFor(context, '2'),
        },
      }),
  },
  {
    afterMs: 300,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'Bash',
        data: {
          tool: 'Bash',
          input: { command: 'go build ./...' },
          tool_use_id: toolUseId(context, 'build'),
          prompt_id: promptFor(context, '2'),
        },
      }),
  },
  {
    afterMs: 500,
    build: (context) =>
      buildEvent(context, {
        kind: 'prompt',
        session: context.sessionId,
        data: {
          prompt: 'Show me the build output.',
          origin: 'user',
          prompt_id: promptFor(context, '3'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.start',
        session: context.sessionId,
        target: 'Read',
        data: {
          tool: 'Read',
          input: { file_path: '/work/example-project/build.log' },
          tool_use_id: toolUseId(context, 'read2'),
          prompt_id: promptFor(context, '3'),
        },
      }),
  },
  {
    afterMs: 300,
    build: (context) =>
      buildEvent(context, {
        kind: 'tool.end',
        session: context.sessionId,
        target: 'Read',
        data: {
          tool: 'Read',
          output: { lines: 12 },
          tool_use_id: toolUseId(context, 'read2'),
          duration_ms: 210,
          prompt_id: promptFor(context, '3'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'turn.end',
        session: context.sessionId,
        data: {
          last_assistant_message: 'The build is clean.',
          prompt_id: promptFor(context, '3'),
        },
      }),
  },
  {
    afterMs: 200,
    build: (context) =>
      buildEvent(context, {
        kind: 'turn.end',
        session: context.sessionId,
        data: {
          prompt_id: promptFor(context, 'shell'),
        },
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'gap',
        session: null,
        data: {
          dropped: 12,
          from: new Date(context.now() - 5000).toISOString(),
          to: new Date(context.now()).toISOString(),
          reason: 'queue',
        },
      }),
  },
  {
    // PROVISIONAL: closes the long generation opened earlier in the loop.
    afterMs: 0,
    build: (context) =>
      buildEvent(context, {
        kind: 'model.response',
        session: context.sessionId,
        data: withPromptId(
          modelData({
            model: 'claude-opus-5-5',
            provider: 'anthropic',
            model_family: 'opus',
            class: 'turn',
            tokens_in: 2444,
            tokens_out: 180,
            cache_write: 0,
            cache_read: 1024,
            thinking: 0,
            context_tokens: 3000,
            context_window: 200000,
            ttft_ms: 720,
            tokens_per_s: 58.5,
            stop_reason: 'end_turn',
          }),
          promptFor(context, 'long'),
        ),
      }),
  },
  {
    afterMs: 100,
    build: (context) =>
      buildEvent(context, {
        kind: 'session.end',
        session: context.sessionId,
        data: {
          claude_session_id: context.sessionId,
          hook_event_name: 'SessionEnd',
          reason: 'exit',
          prompt_id: promptFor(context, '3'),
        },
      }),
  },
];

export const SCENARIO_DURATION_MS = SCENARIO.reduce((total, step) => total + step.afterMs, 0);
