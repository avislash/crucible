import type { MapAgent, MapStation } from './derive';

/** Colours and glyphs for map nodes. Colours are CSS token references. */

export function stationColor(station: MapStation): string {
  if (station.kind === 'model') {
    if (station.provider === 'anthropic') {
      return 'var(--kind-cloud)';
    }
    if (station.provider === 'deepseek') {
      return 'var(--kind-spark)';
    }
    return 'var(--kind-tool)';
  }
  if (station.kind === 'mcp') {
    return 'var(--kind-mcp)';
  }
  return 'var(--kind-tool)';
}

export function stationGlyph(station: MapStation): string {
  if (station.kind === 'model') {
    if (station.provider === 'anthropic') {
      return 'API';
    }
    if (station.provider === 'deepseek') {
      return 'DS';
    }
    return (station.provider ?? '').slice(0, 3).toUpperCase();
  }

  if (station.kind === 'mcp') {
    const server = (station.server ?? '').toLowerCase();
    if (server === 'github') {
      return 'GH';
    }
    if (server === 'search') {
      return 'WEB';
    }
    if (server === 'fetch') {
      return 'GET';
    }
    if (server === 'browser') {
      return 'WWW';
    }
    return (station.server ?? '').slice(0, 3).toUpperCase();
  }

  switch (station.stationKind) {
    case 'shell':
      return '$_';
    case 'files':
      return 'FS';
    case 'subagents':
      return 'SUB';
    case 'web':
      return 'WEB';
    case 'tools':
      return 'TL';
    default:
      return '•';
  }
}

export function agentAriaLabel(agent: MapAgent): string {
  const context =
    agent.contextPercent === null ? 'context unknown' : `${agent.contextPercent}% context`;
  return `${agent.label} agent, ${context}`;
}

export function stationAriaLabel(station: MapStation, agent: MapAgent | undefined): string {
  if (station.kind === 'local') {
    const agentLabel = agent?.label ?? 'agent';
    const sub =
      station.stationKind === 'shell'
        ? `${station.uses} ${station.uses === 1 ? 'command' : 'commands'}`
        : station.stationKind === 'files'
          ? `${station.uses} ${station.uses === 1 ? 'operation' : 'operations'}`
          : station.stationKind === 'subagents'
            ? `${station.running} running subagents`
            : `${station.uses} ${station.uses === 1 ? 'call' : 'calls'}`;
    return `${station.name} (${agentLabel}), ${sub}`;
  }
  if (station.kind === 'model') {
    return `${station.name} model, ${station.subLabel}`;
  }
  return `${station.name} MCP, ${station.subLabel}`;
}

export function hubAriaLabel(name: string, location: string | null): string {
  const base = name === 'hub' ? 'Hub, gateway and MCP' : `Hub ${name}, gateway and MCP`;
  return location === null ? base : `${base}, ${location}`;
}
