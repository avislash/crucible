import { describe, expect, it } from 'vitest';
import type { StationKind } from '../state/nodes';
import {
  CANVAS_HEIGHT,
  CANVAS_WIDTH,
  HUB_BAND,
  layoutMap,
  type LayoutInput,
  type LayoutResult,
  type Point,
} from './layout';

const ALL_STATIONS: readonly StationKind[] = ['shell', 'files', 'subagents', 'web', 'tools'];

function input(
  agentCount: number,
  models: readonly string[] = ['anthropic'],
  mcpServers: readonly string[] = [],
  stationKinds: readonly StationKind[] = ALL_STATIONS,
  childIds: readonly string[] = [],
): LayoutInput {
  return {
    agents: Array.from({ length: agentCount }, (_, index) => ({
      id: `agent-${index}`,
      stationKinds,
      childIds: childIds.map((id) => `${id}-${index}`),
    })),
    models,
    mcpServers,
  };
}

function point(layout: LayoutResult, key: string): Point {
  const found = layout.stations.get(key);
  expect(found, key).toBeDefined();
  return found ?? { x: 0, y: 0 };
}

function distance(left: Point, right: Point): number {
  return Math.hypot(left.x - right.x, left.y - right.y);
}

function stationEntries(layout: LayoutResult): readonly { key: string; point: Point }[] {
  return [...layout.stations.entries()].map(([key, value]) => ({ key, point: value }));
}

function coreEntries(layout: LayoutResult): readonly { key: string; point: Point }[] {
  return [
    ...[...layout.cores.entries()].map(([key, value]) => ({ key, point: value })),
    ...[...layout.children.entries()].map(([key, value]) => ({ key, point: value })),
  ];
}

function expectInsideCanvas(layout: LayoutResult): void {
  for (const entry of coreEntries(layout)) {
    const radius = layout.cores.has(entry.key) ? 46 : 28;
    expect(entry.point.x - radius, entry.key).toBeGreaterThanOrEqual(0);
    expect(entry.point.x + radius, entry.key).toBeLessThanOrEqual(CANVAS_WIDTH);
    expect(entry.point.y - radius, entry.key).toBeGreaterThanOrEqual(0);
    expect(entry.point.y + radius, entry.key).toBeLessThanOrEqual(CANVAS_HEIGHT);
  }
  for (const entry of stationEntries(layout)) {
    expect(entry.point.x - 20, entry.key).toBeGreaterThanOrEqual(0);
    expect(entry.point.x + 20, entry.key).toBeLessThanOrEqual(CANVAS_WIDTH);
    expect(entry.point.y - 20, entry.key).toBeGreaterThanOrEqual(0);
    expect(entry.point.y + 20, entry.key).toBeLessThanOrEqual(CANVAS_HEIGHT);
  }
}

function expectNoStationOverlap(layout: LayoutResult): void {
  const entries = stationEntries(layout);
  for (let left = 0; left < entries.length; left += 1) {
    for (let right = left + 1; right < entries.length; right += 1) {
      const a = entries[left];
      const b = entries[right];
      if (a === undefined || b === undefined) {
        continue;
      }
      expect(distance(a.point, b.point), `${a.key} / ${b.key}`).toBeGreaterThanOrEqual(48);
    }
  }
}

function expectNoCoreOverlap(layout: LayoutResult): void {
  const entries = coreEntries(layout);
  for (let left = 0; left < entries.length; left += 1) {
    for (let right = left + 1; right < entries.length; right += 1) {
      const a = entries[left];
      const b = entries[right];
      if (a === undefined || b === undefined) {
        continue;
      }
      expect(distance(a.point, b.point), `${a.key} / ${b.key}`).toBeGreaterThanOrEqual(100);
    }
  }
}

function expectStationsClearOfCores(layout: LayoutResult): void {
  for (const [agentId, core] of layout.cores) {
    for (const entry of stationEntries(layout)) {
      expect(distance(core, entry.point), `${agentId} / ${entry.key}`).toBeGreaterThanOrEqual(66);
    }
  }
  for (const [childId, child] of layout.children) {
    for (const entry of stationEntries(layout)) {
      expect(distance(child, entry.point), `${childId} / ${entry.key}`).toBeGreaterThanOrEqual(48);
    }
  }
}

describe('layoutMap', () => {
  it('centres one agent and puts its stations around the lower half', () => {
    const layout = layoutMap(input(1, ['anthropic'], ['search']));

    expect(layout.cores.get('agent-0')).toEqual({ x: 350, y: 270 });
    expect(point(layout, 'station:agent-0:shell')).toEqual({ x: 350, y: 360 });
    expect(point(layout, 'station:agent-0:files')).toEqual({ x: 250, y: 380 });
    expect(point(layout, 'station:agent-0:subagents')).toEqual({ x: 460, y: 390 });
    expect(point(layout, 'station:agent-0:web')).toEqual({ x: 170, y: 400 });
    expect(point(layout, 'station:agent-0:tools')).toEqual({ x: 540, y: 400 });

    expectInsideCanvas(layout);
    expectNoStationOverlap(layout);
    expectNoCoreOverlap(layout);
    expectStationsClearOfCores(layout);
  });

  it('reproduces the two-agent design positions', () => {
    const layout = layoutMap(
      input(2, ['anthropic', 'deepseek'], ['github', 'search', 'fetch', 'browser']),
    );

    expect(layout.cores.get('agent-0')).toEqual({ x: 175, y: 270 });
    expect(layout.cores.get('agent-1')).toEqual({ x: 525, y: 270 });

    expect(point(layout, 'station:agent-0:shell')).toEqual({ x: 74, y: 228 });
    expect(point(layout, 'station:agent-0:files')).toEqual({ x: 80, y: 318 });
    expect(point(layout, 'station:agent-0:subagents')).toEqual({ x: 139, y: 374 });
    expect(point(layout, 'station:agent-0:web')).toEqual({ x: 222, y: 374 });
    expect(point(layout, 'station:agent-0:tools')).toEqual({ x: 60, y: 374 });

    expect(point(layout, 'station:agent-1:shell')).toEqual({ x: 626, y: 228 });
    expect(point(layout, 'station:agent-1:files')).toEqual({ x: 620, y: 318 });
    expect(point(layout, 'station:agent-1:subagents')).toEqual({ x: 561, y: 374 });
    expect(point(layout, 'station:agent-1:web')).toEqual({ x: 478, y: 374 });
    expect(point(layout, 'station:agent-1:tools')).toEqual({ x: 640, y: 374 });

    // Models first, then MCP servers by name, on the six design slots.
    expect(layout.hubStations.map((station) => station.key)).toEqual([
      'model:anthropic',
      'model:deepseek',
      'mcp:browser',
      'mcp:fetch',
      'mcp:github',
      'mcp:search',
    ]);
    // The two model stations take the outer slots from the design canvas;
    // the MCP servers by name fill the middle slots.
    expect(layout.hubStations.map((station) => station.point)).toEqual([
      { x: 70, y: 82 },
      { x: 630, y: 80 },
      { x: 182, y: 56 },
      { x: 294, y: 42 },
      { x: 406, y: 42 },
      { x: 518, y: 56 },
    ]);

    expect(layout.hubBand).toEqual(HUB_BAND);
    expectInsideCanvas(layout);
    expectNoStationOverlap(layout);
    expectNoCoreOverlap(layout);
    expectStationsClearOfCores(layout);
  });

  it('places three agents at the documented x positions without overlap', () => {
    const layout = layoutMap(
      input(3, ['anthropic', 'deepseek'], ['github', 'search', 'fetch', 'browser']),
    );

    expect(layout.cores.get('agent-0')).toEqual({ x: 117, y: 270 });
    expect(layout.cores.get('agent-1')).toEqual({ x: 350, y: 270 });
    expect(layout.cores.get('agent-2')).toEqual({ x: 583, y: 270 });

    expect(point(layout, 'station:agent-0:shell')).toEqual({ x: 55, y: 325 });
    expect(point(layout, 'station:agent-1:web')).toEqual({ x: 350, y: 395 });
    expect(point(layout, 'station:agent-2:tools')).toEqual({ x: 521, y: 395 });

    expectInsideCanvas(layout);
    expectNoStationOverlap(layout);
    expectNoCoreOverlap(layout);
    expectStationsClearOfCores(layout);
  });

  it('places up to four children beside each parent without overlap', () => {
    const children = ['a', 'b', 'c', 'd'];
    for (const agentCount of [1, 2, 3]) {
      const layout = layoutMap(input(agentCount, ['anthropic'], [], ALL_STATIONS, children));
      for (let agentIndex = 0; agentIndex < agentCount; agentIndex += 1) {
        for (const child of children) {
          const key = `${child}-${agentIndex}`;
          expect(layout.children.get(key), key).toBeDefined();
          const childPoint = layout.children.get(key);
          const parent = layout.cores.get(`agent-${agentIndex}`);
          if (childPoint !== undefined && parent !== undefined) {
            expect(distance(childPoint, parent), key).toBeGreaterThanOrEqual(100);
          }
        }
      }
      expectInsideCanvas(layout);
      expectNoStationOverlap(layout);
      expectNoCoreOverlap(layout);
      expectStationsClearOfCores(layout);
    }
  });

  it('caps hub stations at eight and keeps models before MCP servers', () => {
    const layout = layoutMap(
      input(
        2,
        ['anthropic', 'deepseek', 'other'],
        ['zeta', 'alpha', 'search', 'github', 'fetch', 'browser', 'extra'],
      ),
    );

    expect(layout.hubStations).toHaveLength(8);
    expect(layout.hubStations.slice(0, 3).map((station) => station.key)).toEqual([
      'model:anthropic',
      'model:deepseek',
      'model:other',
    ]);
    expect(layout.hubStations.slice(3).map((station) => station.key)).toEqual([
      'mcp:alpha',
      'mcp:browser',
      'mcp:extra',
      'mcp:fetch',
      'mcp:github',
    ]);
    expectInsideCanvas(layout);
  });

  it('is deterministic for the same input', () => {
    const source = input(3, ['anthropic', 'deepseek'], ['search', 'github'], ALL_STATIONS, [
      'child',
    ]);
    const first = layoutMap(source);
    const second = layoutMap(source);

    expect(first.cores).toEqual(second.cores);
    expect(first.children).toEqual(second.children);
    expect(first.stations).toEqual(second.stations);
    expect(first.hubStations).toEqual(second.hubStations);
  });

  it('handles an empty agent list without throwing', () => {
    const layout = layoutMap({ agents: [], models: ['anthropic'], mcpServers: ['search'] });

    expect(layout.cores.size).toBe(0);
    expect(layout.stations.size).toBe(2);
    expect(layout.hubStations).toHaveLength(2);
  });
});
