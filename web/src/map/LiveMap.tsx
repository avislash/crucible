import {
  Fragment,
  useEffect,
  useMemo,
  useState,
  type CSSProperties,
  type KeyboardEvent,
  type ReactElement,
} from 'react';
import { LoadingHistory } from '../components/LoadingHistory';
import { clearFailuresUpTo, useClearedFailures } from '../state/clearedFailures';
import { useMapModel } from '../state/derived';
import { nodeKey } from '../state/nodes';
import { useSelection } from '../state/selection';
import { useCatchingUp } from '../state/useCatchingUp';
import { useNow } from '../state/useNow';
import { contextColor } from '../styles/tokens';
import { focusState, modelDisplayName, type FocusState, type MapLongGeneration } from './derive';
import { layoutMap, type Point } from './layout';
import { usePinnedAgents } from './pins';
import {
  agentAriaLabel,
  hubAriaLabel,
  stationAriaLabel,
  stationColor,
  stationGlyph,
} from './presentation';
import styles from './LiveMap.module.css';

function useDocumentHidden(): boolean {
  const [hidden, setHidden] = useState<boolean>(() => document.hidden);

  useEffect(() => {
    const update = (): void => {
      setHidden(document.hidden);
    };
    document.addEventListener('visibilitychange', update);
    return () => {
      document.removeEventListener('visibilitychange', update);
    };
  }, []);

  return hidden;
}

function centreStyle(point: Point): CSSProperties {
  return { left: point.x, top: point.y, transform: 'translate(-50%, -50%)' };
}

function splitAgentLabel(label: string): {
  readonly folder: string;
  readonly shortId: string | null;
} {
  const separator = ' · ';
  const index = label.lastIndexOf(separator);
  if (index === -1) {
    return { folder: label, shortId: null };
  }
  return { folder: label.slice(0, index), shortId: label.slice(index + separator.length) };
}

function spokeOpacity(focus: FocusState, key: string): number {
  if (!focus.active) {
    return 0.55;
  }
  return focus.spokes.has(key) ? 0.9 : 0.1;
}

function pulseOpacity(focus: FocusState, key: string): number {
  return focus.active && !focus.spokes.has(key) ? 0.15 : 1;
}

function stationOpacity(focus: FocusState, key: string): number {
  return focus.active && !focus.nodes.has(key) ? 0.25 : 1;
}

function coreOpacity(focus: FocusState, key: string): number {
  return focus.active && !focus.nodes.has(key) ? 0.3 : 1;
}

function spokeMidpoint(from: Point, to: Point): Point {
  return { x: (from.x + to.x) / 2, y: (from.y + to.y) / 2 };
}

interface MapRingProps {
  readonly point: Point;
  readonly percent: number | null;
  readonly radius: number;
  readonly strokeWidth: number;
  readonly opacity: number;
}

function MapRing({ point, percent, radius, strokeWidth, opacity }: MapRingProps): ReactElement {
  const circumference = 2 * Math.PI * radius;
  const hasValue = percent !== null && percent > 0;

  return (
    <g opacity={opacity}>
      <circle
        cx={point.x}
        cy={point.y}
        r={radius}
        fill="none"
        stroke="var(--track-ring)"
        strokeWidth={strokeWidth}
      />
      {hasValue ? (
        <circle
          cx={point.x}
          cy={point.y}
          r={radius}
          fill="none"
          stroke={contextColor(percent)}
          strokeWidth={strokeWidth}
          strokeLinecap="round"
          strokeDasharray={`${((circumference * percent) / 100).toFixed(1)} ${circumference.toFixed(1)}`}
          transform={`rotate(-90 ${point.x} ${point.y})`}
        />
      ) : null}
    </g>
  );
}

interface PulseProps {
  readonly path: string;
  readonly color: string;
  readonly duration: number;
  readonly count: number;
  readonly opacity: number;
}

function Pulses({ path, color, duration, count, opacity }: PulseProps): ReactElement {
  return (
    <>
      {Array.from({ length: count }, (_, index) => (
        <span
          key={index}
          data-pulse="true"
          className={styles.pulse}
          style={{
            offsetPath: path,
            animationDuration: `${duration}s`,
            animationDelay: index === 0 ? '0s' : `${duration}s`,
            backgroundColor: color,
            boxShadow: `0 0 10px ${color}`,
            opacity,
          }}
        />
      ))}
    </>
  );
}

function LiveMapContent(): ReactElement {
  const now = useNow(500);
  const { selected, toggle, showFailures, canGoBack, back } = useSelection();
  const cleared = useClearedFailures();
  const pins = usePinnedAgents();
  const [openBadge, setOpenBadge] = useState<string | null>(null);
  const documentHidden = useDocumentHidden();

  const model = useMapModel(now, cleared, pins);
  const layout = useMemo(
    () =>
      layoutMap({
        agents: model.agents.map((agent) => ({
          id: agent.id,
          stationKinds: agent.stationKinds,
          childIds: agent.children.map((child) => child.id),
        })),
        models: model.models,
        mcpServers: model.mcpServers,
      }),
    [model],
  );
  const focus = useMemo(() => focusState(model, selected), [model, selected]);

  const selectedKey = selected === null ? null : nodeKey(selected);
  const stationByKey = useMemo(
    () => new Map(model.stations.map((station) => [station.key, station])),
    [model.stations],
  );
  const agentById = useMemo(
    () => new Map(model.agents.map((agent) => [agent.id, agent])),
    [model.agents],
  );
  const spinners = useMemo(
    () => dedupeLongGenerations(model.longGenerations),
    [model.longGenerations],
  );

  const hubName = model.hub.name ?? 'hub';
  const hubLocation = model.hub.location;
  const hubText = `${hubName} · gateway + MCP${hubLocation === null ? '' : ` · ${hubLocation}`}`;
  const hubSelected = selected?.kind === 'hub';
  const hubOpacity = selected !== null && !hubSelected ? 0.5 : 1;

  const canvasClass = documentHidden ? `${styles.canvas} ${styles.paused}` : styles.canvas;

  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>): void => {
    if (event.key !== 'Escape' || event.defaultPrevented || !canGoBack) {
      return;
    }
    const target = event.target;
    if (
      target instanceof Element &&
      target.closest('input, textarea, select, [contenteditable="true"]')
    ) {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    back();
  };

  return (
    <div className={styles.viewport} onKeyDown={onKeyDown}>
      <div className={canvasClass}>
        <svg
          className={styles.svg}
          viewBox="0 0 700 456"
          width={700}
          height={456}
          aria-hidden="true"
        >
          <path
            d="M 20 158 Q 350 108 680 158"
            fill="none"
            stroke="var(--border-band)"
            strokeWidth={1.5}
            strokeDasharray="3 5"
          />

          {model.spokes.map((spoke) => {
            const from = layout.cores.get(spoke.agentId);
            const to = layout.stations.get(spoke.stationKey);
            const station = stationByKey.get(spoke.stationKey);
            if (from === undefined || to === undefined || station === undefined) {
              return null;
            }
            const color = spoke.failedRecently ? 'var(--danger)' : stationColor(station);
            return (
              <line
                key={spoke.key}
                x1={from.x}
                y1={from.y}
                x2={to.x}
                y2={to.y}
                stroke={color}
                strokeWidth={1 + Math.min(5, spoke.uses / 7)}
                strokeLinecap="round"
                opacity={spokeOpacity(focus, spoke.key) * spoke.opacity}
              />
            );
          })}

          {model.childSpokes.map((childSpoke) => {
            const from = layout.children.get(childSpoke.childId);
            const to = layout.cores.get(childSpoke.parentId);
            if (from === undefined || to === undefined) {
              return null;
            }
            return (
              <line
                key={childSpoke.key}
                x1={from.x}
                y1={from.y}
                x2={to.x}
                y2={to.y}
                stroke="var(--text-secondary)"
                strokeWidth={1}
                strokeLinecap="round"
                opacity={spokeOpacity(focus, childSpoke.key) * childSpoke.opacity}
              />
            );
          })}

          {model.agents.map((agent) => {
            const point = layout.cores.get(agent.id);
            if (point === undefined) {
              return null;
            }
            return (
              <MapRing
                key={`ring:${agent.id}`}
                point={point}
                percent={agent.contextPercent}
                radius={54}
                strokeWidth={5}
                opacity={coreOpacity(focus, `agent:${agent.id}`) * agent.opacity}
              />
            );
          })}

          {model.agents.flatMap((agent) =>
            agent.children.map((child) => {
              const point = layout.children.get(child.id);
              if (point === undefined) {
                return null;
              }
              return (
                <MapRing
                  key={`ring:${child.id}`}
                  point={point}
                  percent={child.contextPercent}
                  radius={32}
                  strokeWidth={4}
                  opacity={coreOpacity(focus, `agent:${child.id}`) * child.opacity}
                />
              );
            }),
          )}
        </svg>

        {model.spokes.map((spoke) => {
          if (!spoke.live) {
            return null;
          }
          const from = layout.cores.get(spoke.agentId);
          const to = layout.stations.get(spoke.stationKey);
          const station = stationByKey.get(spoke.stationKey);
          if (from === undefined || to === undefined || station === undefined) {
            return null;
          }
          const color = spoke.failedRecently ? 'var(--danger)' : stationColor(station);
          const duration = 1.3 + (spoke.index % 5) * 0.25;
          const midpoint = spokeMidpoint(from, to);
          const opacity = pulseOpacity(focus, spoke.key) * spoke.opacity;
          return (
            <div key={`pulses:${spoke.key}`} className={styles.pulseGroup}>
              <Pulses
                path={`path('M ${from.x} ${from.y} L ${to.x} ${to.y}')`}
                color={color}
                duration={duration}
                count={spoke.uses > 20 ? 2 : 1}
                opacity={opacity}
              />
              <span
                data-live-dot="true"
                className={styles.liveDot}
                style={{
                  left: midpoint.x,
                  top: midpoint.y,
                  backgroundColor: color,
                  boxShadow: `0 0 10px ${color}`,
                  opacity,
                }}
              />
            </div>
          );
        })}

        {model.childSpokes.map((childSpoke, index) => {
          if (!childSpoke.live) {
            return null;
          }
          const from = layout.children.get(childSpoke.childId);
          const to = layout.cores.get(childSpoke.parentId);
          if (from === undefined || to === undefined) {
            return null;
          }
          const midpoint = spokeMidpoint(from, to);
          const duration = 1.3 + (index % 5) * 0.25;
          const opacity = pulseOpacity(focus, childSpoke.key) * childSpoke.opacity;
          return (
            <div key={`pulses:${childSpoke.key}`} className={styles.pulseGroup}>
              <Pulses
                path={`path('M ${from.x} ${from.y} L ${to.x} ${to.y}')`}
                color="var(--text-secondary)"
                duration={duration}
                count={1}
                opacity={opacity}
              />
              <span
                data-live-dot="true"
                className={styles.liveDot}
                style={{
                  left: midpoint.x,
                  top: midpoint.y,
                  backgroundColor: 'var(--text-secondary)',
                  boxShadow: '0 0 10px var(--text-secondary)',
                  opacity,
                }}
              />
            </div>
          );
        })}

        {model.spokes.map((spoke) => {
          if (spoke.rate === null) {
            return null;
          }
          const station = stationByKey.get(spoke.stationKey);
          if (station?.kind !== 'model') {
            return null;
          }
          const from = layout.cores.get(spoke.agentId);
          const to = layout.stations.get(spoke.stationKey);
          if (from === undefined || to === undefined) {
            return null;
          }
          const midpoint = spokeMidpoint(from, to);
          return (
            <span
              key={`rate:${spoke.key}`}
              className={styles.spokeRate}
              style={{
                left: midpoint.x,
                top: midpoint.y - 9,
                transform: 'translateX(-50%)',
                color: stationColor(station),
                opacity:
                  (focus.active && !focus.nodes.has(spoke.stationKey) ? 0.25 : 1) *
                  spoke.opacity *
                  station.opacity,
              }}
            >
              {Math.round(spoke.rate)} tok/s
            </span>
          );
        })}

        <button
          type="button"
          className={styles.hubBand}
          aria-label={hubAriaLabel(hubName, hubLocation)}
          aria-pressed={hubSelected}
          style={{
            opacity: hubOpacity,
            borderWidth: hubSelected ? 2 : 1,
            borderColor: hubSelected ? 'var(--text)' : 'var(--border-band)',
          }}
          onClick={() => {
            toggle({ kind: 'hub' });
          }}
        >
          <span className={styles.hubDot} aria-hidden="true" />
          <span className={styles.hubText}>{hubText}</span>
        </button>

        {spinners.map((generation) => {
          const station = stationByKey.get(generation.stationKey);
          const point = layout.stations.get(generation.stationKey);
          if (station === undefined || point === undefined) {
            return null;
          }
          return (
            <span
              key={`spinner:${generation.key}`}
              data-spinner="true"
              className={styles.spinner}
              aria-hidden="true"
              style={{
                left: point.x,
                top: point.y,
                borderColor: stationColor(station),
                opacity: stationOpacity(focus, generation.stationKey) * station.opacity,
              }}
            />
          );
        })}

        {model.agents.map((agent) => {
          if (agent.runningSubagents <= 0) {
            return null;
          }
          const stationKey = `station:${agent.id}:subagents`;
          const point = layout.stations.get(stationKey);
          if (point === undefined) {
            return null;
          }
          const count = Math.min(4, agent.runningSubagents);
          return (
            <div
              key={`orbit:${agent.id}`}
              data-orbit="true"
              className={styles.orbit}
              style={{
                left: point.x,
                top: point.y,
                opacity:
                  stationOpacity(focus, stationKey) * (stationByKey.get(stationKey)?.opacity ?? 1),
              }}
            >
              {Array.from({ length: count }, (_, index) => (
                <span
                  key={index}
                  className={styles.orbitDot}
                  style={{
                    transform: `translate(-50%, -50%) rotate(${(360 / count) * index}deg) translateY(-32px)`,
                  }}
                />
              ))}
            </div>
          );
        })}

        {model.waves.map((wave) => {
          const point = layout.cores.get(wave.agentId);
          if (point === undefined) {
            return null;
          }
          return (
            <span
              key={`wave:${wave.key}`}
              data-wave="true"
              className={styles.waveWrap}
              style={{
                left: point.x,
                top: point.y,
                opacity:
                  coreOpacity(focus, `agent:${wave.agentId}`) *
                  (agentById.get(wave.agentId)?.opacity ?? 1),
              }}
              aria-hidden="true"
            >
              <span className={styles.wave} />
            </span>
          );
        })}

        {model.stations.map((station) => {
          const point = layout.stations.get(station.key);
          if (point === undefined) {
            return null;
          }
          const agent =
            station.kind === 'local' && station.node.kind === 'station'
              ? agentById.get(station.node.session)
              : undefined;
          const selectedStation = selectedKey === station.key;
          const color = stationColor(station);
          const opacity = stationOpacity(focus, station.key) * station.opacity;
          const shadows: string[] = [];
          if (selectedStation) {
            shadows.push('0 0 0 5px color-mix(in srgb, var(--text) 12%, transparent)');
          }
          if (station.busy) {
            shadows.push(
              `0 0 0 4px color-mix(in srgb, ${color} 14%, transparent)`,
              `0 0 16px color-mix(in srgb, ${color} 45%, transparent)`,
            );
          }
          const shadow = shadows.length === 0 ? 'none' : shadows.join(', ');

          return (
            <Fragment key={station.key}>
              <button
                type="button"
                className={styles.station}
                aria-label={stationAriaLabel(station, agent)}
                aria-pressed={selectedStation}
                style={{
                  left: point.x,
                  top: point.y,
                  transform: 'translate(-50%, -50%)',
                  borderColor: selectedStation ? 'var(--text)' : color,
                  borderWidth: selectedStation ? 3 : 2,
                  color,
                  opacity,
                  boxShadow: shadow,
                }}
                onClick={() => {
                  toggle(station.node);
                }}
              >
                <span aria-hidden="true">{stationGlyph(station)}</span>
              </button>

              <span
                className={styles.stationLabel}
                style={{
                  left: point.x,
                  top: point.y + 24,
                  transform: 'translateX(-50%)',
                  opacity,
                }}
                aria-hidden="true"
              >
                <span className={styles.stationName}>{station.name}</span>
                <span className={styles.stationSub}>{station.subLabel}</span>
              </span>

              {station.errorBadge > 0 ? (
                <>
                  <button
                    type="button"
                    className={styles.errorBadge}
                    style={{
                      left: point.x + 12,
                      top: point.y - 26,
                      opacity: opacity * station.errorBadgeOpacity,
                    }}
                    aria-label={`${station.errorBadge} ${
                      station.errorBadge === 1 ? 'failure' : 'failures'
                    } on ${station.name}`}
                    aria-haspopup="dialog"
                    aria-expanded={openBadge === station.key}
                    onClick={() => {
                      showFailures(station.node);
                      setOpenBadge((current) => (current === station.key ? null : station.key));
                    }}
                  >
                    {station.errorBadge}
                  </button>
                  {openBadge === station.key ? (
                    <div
                      role="dialog"
                      aria-label={`Failures on ${station.name}`}
                      className={styles.badgePopover}
                      style={{ left: point.x + 12, top: point.y - 4 }}
                    >
                      <span className={styles.badgePopoverText}>
                        {station.errorBadge}{' '}
                        {station.errorBadge === 1 ? 'recent failure' : 'recent failures'}
                      </span>
                      <button
                        type="button"
                        className={styles.badgeClear}
                        onClick={() => {
                          clearFailuresUpTo(
                            nodeKey(station.node),
                            Math.max(now, station.lastFailureAt ?? 0),
                            station.lastFailureId ?? undefined,
                          );
                          setOpenBadge(null);
                        }}
                      >
                        Hide
                      </button>
                    </div>
                  ) : null}
                </>
              ) : null}
            </Fragment>
          );
        })}

        {model.agents.map((agent) => {
          const point = layout.cores.get(agent.id);
          if (point === undefined) {
            return null;
          }
          const selectedCore = selectedKey === `agent:${agent.id}`;
          const opacity = coreOpacity(focus, `agent:${agent.id}`) * agent.opacity;
          const contextText = agent.contextPercent === null ? '—%' : `${agent.contextPercent}%`;
          const contextColour =
            agent.contextPercent === null
              ? 'var(--text-muted)'
              : contextColor(agent.contextPercent);
          const shadow = selectedCore
            ? '0 0 0 6px color-mix(in srgb, var(--text) 10%, transparent), 0 0 30px color-mix(in srgb, var(--kind-cloud) 25%, transparent)'
            : '0 0 24px var(--map-core-shadow)';
          const labelParts = splitAgentLabel(agent.label);

          return (
            <button
              key={`core:${agent.id}`}
              type="button"
              className={styles.core}
              aria-label={agentAriaLabel(agent)}
              aria-pressed={selectedCore}
              title={agent.label}
              style={{
                ...centreStyle(point),
                opacity,
                borderWidth: selectedCore ? 2 : 1,
                borderColor: selectedCore ? 'var(--text)' : 'var(--border-core)',
                boxShadow: shadow,
              }}
              onClick={() => {
                toggle({ kind: 'agent', session: agent.id });
              }}
            >
              <span className={styles.coreContext} style={{ color: contextColour }}>
                {contextText}
              </span>
              <span className={styles.coreName}>
                <span className={styles.coreFolder}>{labelParts.folder}</span>
                {labelParts.shortId === null ? null : (
                  <>
                    <span className={styles.srOnly}> · </span>
                    <span className={styles.coreId}>{labelParts.shortId}</span>
                  </>
                )}
              </span>
              <span className={styles.coreHarness}>{agent.displayName}</span>
              <span className={styles.coreModel}>{modelDisplayName(agent.model)}</span>
            </button>
          );
        })}

        {model.agents.flatMap((agent) =>
          agent.children.map((child) => {
            const point = layout.children.get(child.id);
            if (point === undefined) {
              return null;
            }
            const selectedChild = selectedKey === `agent:${child.id}`;
            const opacity = coreOpacity(focus, `agent:${child.id}`) * child.opacity;
            const shadow = selectedChild
              ? '0 0 0 6px color-mix(in srgb, var(--text) 10%, transparent), 0 0 30px color-mix(in srgb, var(--kind-cloud) 25%, transparent)'
              : '0 0 24px var(--map-core-shadow)';
            const context =
              child.contextPercent === null
                ? 'context unknown'
                : `${child.contextPercent}% context`;

            return (
              <button
                key={`child:${child.id}`}
                type="button"
                className={`${styles.core} ${styles.childCore}`}
                aria-label={`${child.label} child agent, ${context}`}
                aria-pressed={selectedChild}
                title={child.label}
                style={{
                  ...centreStyle(point),
                  opacity,
                  borderWidth: selectedChild ? 2 : 1,
                  borderColor: selectedChild ? 'var(--text)' : 'var(--border-core)',
                  boxShadow: shadow,
                }}
                onClick={() => {
                  toggle({ kind: 'agent', session: child.id });
                }}
              >
                <span className={styles.childName}>{child.label}</span>
              </button>
            );
          }),
        )}
      </div>
    </div>
  );
}

function dedupeLongGenerations(
  generations: readonly MapLongGeneration[],
): readonly MapLongGeneration[] {
  const seen = new Set<string>();
  const unique: MapLongGeneration[] = [];
  for (const generation of generations) {
    if (seen.has(generation.stationKey)) {
      continue;
    }
    seen.add(generation.stationKey);
    unique.push(generation);
  }
  return unique;
}

export function LiveMap(): ReactElement {
  const catchingUp = useCatchingUp();
  if (catchingUp) {
    return (
      <div className={styles.viewport}>
        <LoadingHistory />
      </div>
    );
  }
  return <LiveMapContent />;
}
