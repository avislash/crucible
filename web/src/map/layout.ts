import type { StationKind } from '../state/nodes';

/**
 * Pure layout for the live map.
 *
 * Positions are fixed tables per agent count so the same input always gives
 * the same result and adding an event never moves a node. The two-agent table
 * reproduces the owner's design canvas (cores, local stations and the six hub
 * slots); the one- and three-agent tables follow the same rules.
 */

export interface Point {
  readonly x: number;
  readonly y: number;
}

export interface LayoutAgentInput {
  readonly id: string;
  readonly stationKinds: readonly StationKind[];
  readonly childIds: readonly string[];
}

export interface LayoutInput {
  readonly agents: readonly LayoutAgentInput[];
  readonly models: readonly string[];
  readonly mcpServers: readonly string[];
}

export interface LayoutHubStation {
  readonly key: string;
  readonly kind: 'model' | 'mcp';
  readonly provider?: string;
  readonly server?: string;
  readonly point: Point;
}

export interface LayoutResult {
  readonly canvas: { readonly width: number; readonly height: number };
  readonly cores: ReadonlyMap<string, Point>;
  readonly children: ReadonlyMap<string, Point>;
  readonly stations: ReadonlyMap<string, Point>;
  readonly hubStations: readonly LayoutHubStation[];
  readonly hubBand: {
    readonly left: number;
    readonly top: number;
    readonly width: number;
    readonly height: number;
  };
}

export const CANVAS_WIDTH = 700;
export const CANVAS_HEIGHT = 456;
export const HUB_BAND = { left: 245, top: 112, width: 210, height: 26 } as const;

export const STATION_ORDER: readonly StationKind[] = [
  'shell',
  'files',
  'subagents',
  'web',
  'tools',
];

const MAX_HUB_STATIONS = 8;
const MAX_CHILDREN = 4;

type StationSlots = Readonly<Record<StationKind, Point>>;

const CORE_ONE: Point = { x: 350, y: 270 };
const CORES_TWO: readonly Point[] = [
  { x: 175, y: 270 },
  { x: 525, y: 270 },
];
const CORES_THREE: readonly Point[] = [
  { x: 117, y: 270 },
  { x: 350, y: 270 },
  { x: 583, y: 270 },
];

/** One agent: local stations around the lower half of the centred core. */
const LOCAL_SLOTS_ONE: StationSlots = {
  shell: { x: 350, y: 360 },
  files: { x: 250, y: 380 },
  subagents: { x: 460, y: 390 },
  web: { x: 170, y: 400 },
  tools: { x: 540, y: 400 },
};

/** Two agents, left side (the right side is mirrored about x = 350). */
const LOCAL_SLOTS_TWO_LEFT: StationSlots = {
  shell: { x: 74, y: 228 },
  files: { x: 80, y: 318 },
  subagents: { x: 139, y: 374 },
  web: { x: 222, y: 374 },
  tools: { x: 60, y: 374 },
};

/** Three agents: compact two-row fans below each core. */
const LOCAL_SLOTS_THREE: readonly StationSlots[] = [
  {
    shell: { x: 55, y: 325 },
    files: { x: 179, y: 325 },
    subagents: { x: 55, y: 395 },
    web: { x: 117, y: 395 },
    tools: { x: 179, y: 395 },
  },
  {
    shell: { x: 295, y: 325 },
    files: { x: 405, y: 325 },
    subagents: { x: 295, y: 395 },
    web: { x: 350, y: 395 },
    tools: { x: 405, y: 395 },
  },
  {
    shell: { x: 645, y: 325 },
    files: { x: 521, y: 325 },
    subagents: { x: 645, y: 395 },
    web: { x: 583, y: 395 },
    tools: { x: 521, y: 395 },
  },
];

const CHILD_SLOTS_ONE: readonly Point[] = [
  { x: 250, y: 170 },
  { x: 350, y: 170 },
  { x: 450, y: 170 },
  { x: 550, y: 170 },
];

/** Two agents: a four-point arc on the upper/outer side of each core. */
const CHILD_SLOTS_TWO_LEFT: readonly Point[] = [
  { x: 175, y: 130 },
  { x: 296, y: 200 },
  { x: 296, y: 340 },
  { x: 175, y: 410 },
];

/** Three agents: child slots clear of the hub band, stations and other cores. */
const CHILD_SLOTS_THREE: readonly (readonly Point[])[] = [
  [
    { x: 55, y: 185 },
    { x: 115, y: 105 },
    { x: 195, y: 205 },
    { x: 215, y: 105 },
  ],
  [
    { x: 250, y: 300 },
    { x: 300, y: 170 },
    { x: 400, y: 170 },
    { x: 460, y: 310 },
  ],
  [
    { x: 645, y: 185 },
    { x: 585, y: 105 },
    { x: 505, y: 205 },
    { x: 485, y: 105 },
  ],
];

/** The six hub slots from the design canvas. */
const HUB_Y_SIX: readonly number[] = [82, 56, 42, 42, 56, 80];

function mirrorX(point: Point): Point {
  return { x: CANVAS_WIDTH - point.x, y: point.y };
}

function mirrorSlots(slots: StationSlots): StationSlots {
  return {
    shell: mirrorX(slots.shell),
    files: mirrorX(slots.files),
    subagents: mirrorX(slots.subagents),
    web: mirrorX(slots.web),
    tools: mirrorX(slots.tools),
  };
}

function hubStationPoints(count: number): readonly Point[] {
  if (count <= 0) {
    return [];
  }
  if (count === 1) {
    return [{ x: 350, y: 42 }];
  }

  const points: Point[] = [];
  const step = (CANVAS_WIDTH - 140) / (count - 1);
  for (let index = 0; index < count; index += 1) {
    const x = 70 + index * step;
    const y =
      count === 6 ? (HUB_Y_SIX[index] ?? 42) : 42 + 40 * ((x - CANVAS_WIDTH / 2) / 280) ** 2;
    points.push({ x, y });
  }
  return points;
}

function hubStationsFor(input: LayoutInput): readonly LayoutHubStation[] {
  const entries: {
    readonly key: string;
    readonly kind: 'model' | 'mcp';
    readonly provider?: string;
    readonly server?: string;
  }[] = [];

  const models = [...new Set(input.models)].sort((left, right) => left.localeCompare(right));
  const servers = [...new Set(input.mcpServers)].sort((left, right) => left.localeCompare(right));

  for (const provider of models) {
    if (entries.length >= MAX_HUB_STATIONS) {
      break;
    }
    entries.push({ key: `model:${provider}`, kind: 'model', provider });
  }
  for (const server of servers) {
    if (entries.length >= MAX_HUB_STATIONS) {
      break;
    }
    entries.push({ key: `mcp:${server}`, kind: 'mcp', server });
  }

  const points = hubStationPoints(entries.length);
  const slotOrder = hubSlotOrder(entries.length, models.length);
  return entries.map((entry, index) => ({
    ...entry,
    point: points[slotOrder[index] ?? index] ?? { x: 350, y: 42 },
  }));
}

/**
 * Models take the outer slots first (left, right, then inward), matching the
 * design canvas; MCP servers by name fill the remaining slots left to right.
 */
function hubSlotOrder(count: number, modelCount: number): readonly number[] {
  const order: number[] = [];
  let left = 0;
  let right = count - 1;
  let placedModels = 0;

  while (placedModels < modelCount && left <= right) {
    order.push(left);
    left += 1;
    placedModels += 1;

    if (placedModels < modelCount && left <= right) {
      order.push(right);
      right -= 1;
      placedModels += 1;
    }
  }

  for (let index = left; index <= right; index += 1) {
    order.push(index);
  }

  return order;
}

function stationSlotsFor(agentCount: number, index: number): StationSlots {
  if (agentCount === 1) {
    return LOCAL_SLOTS_ONE;
  }
  if (agentCount === 2) {
    const left = LOCAL_SLOTS_TWO_LEFT;
    return index === 0 ? left : mirrorSlots(left);
  }
  return LOCAL_SLOTS_THREE[index] ?? LOCAL_SLOTS_THREE[0] ?? LOCAL_SLOTS_ONE;
}

function childSlotsFor(agentCount: number, index: number): readonly Point[] {
  if (agentCount === 1) {
    return CHILD_SLOTS_ONE;
  }
  if (agentCount === 2) {
    return index === 0 ? CHILD_SLOTS_TWO_LEFT : CHILD_SLOTS_TWO_LEFT.map(mirrorX);
  }
  return CHILD_SLOTS_THREE[index] ?? CHILD_SLOTS_THREE[0] ?? CHILD_SLOTS_ONE;
}

export function layoutMap(input: LayoutInput): LayoutResult {
  const agentCount = Math.min(3, input.agents.length);
  const hubStations = hubStationsFor(input);
  const cores = new Map<string, Point>();
  const children = new Map<string, Point>();
  const stations = new Map<string, Point>();

  for (let index = 0; index < agentCount; index += 1) {
    const agent = input.agents[index];
    if (agent === undefined) {
      continue;
    }

    const core =
      agentCount === 1
        ? CORE_ONE
        : agentCount === 2
          ? (CORES_TWO[index] ?? CORE_ONE)
          : (CORES_THREE[index] ?? CORE_ONE);
    cores.set(agent.id, core);

    const slots = stationSlotsFor(agentCount, index);
    for (const kind of agent.stationKinds) {
      stations.set(`station:${agent.id}:${kind}`, slots[kind]);
    }

    const childSlots = childSlotsFor(agentCount, index);
    const childCount = Math.min(MAX_CHILDREN, agent.childIds.length);
    for (let childIndex = 0; childIndex < childCount; childIndex += 1) {
      const childId = agent.childIds[childIndex];
      const point = childSlots[childIndex];
      if (childId !== undefined && point !== undefined) {
        children.set(childId, point);
      }
    }
  }

  for (const hubStation of hubStations) {
    stations.set(hubStation.key, hubStation.point);
  }

  return {
    canvas: { width: CANVAS_WIDTH, height: CANVAS_HEIGHT },
    cores,
    children,
    stations,
    hubStations,
    hubBand: HUB_BAND,
  };
}
