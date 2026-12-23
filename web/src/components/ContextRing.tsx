import type { ReactElement } from 'react';
import { contextColor } from '../styles/tokens';
import styles from './ContextRing.module.css';

const RING_SIZES = {
  core: { viewBox: 108, radius: 54, stroke: 5, fontSize: 12 },
  card: { viewBox: 48, radius: 20, stroke: 4, fontSize: 11 },
  header: { viewBox: 40, radius: 16, stroke: 3.5, fontSize: 10 },
} as const;

export type ContextRingSize = keyof typeof RING_SIZES;

export interface ContextRingProps {
  readonly percent: number | null;
  readonly size: ContextRingSize;
  readonly label: string;
}

export function ContextRing({ percent, size, label }: ContextRingProps): ReactElement {
  const config = RING_SIZES[size];
  const clamped = percent === null ? 0 : Math.min(100, Math.max(0, Math.round(percent)));
  const center = config.viewBox / 2;
  const circumference = 2 * Math.PI * config.radius;
  const dash = `${((circumference * clamped) / 100).toFixed(1)} ${circumference.toFixed(1)}`;
  const color = percent === null ? 'var(--text-muted)' : contextColor(clamped);
  const display = percent === null ? '—%' : `${clamped}%`;

  return (
    <svg
      className={styles.ring}
      viewBox={`0 0 ${config.viewBox} ${config.viewBox}`}
      width={config.viewBox}
      height={config.viewBox}
      role="img"
      aria-label={`${label}: ${display} of context used`}
    >
      <circle
        cx={center}
        cy={center}
        r={config.radius}
        fill="none"
        stroke="var(--track-ring)"
        strokeWidth={config.stroke}
      />
      <circle
        cx={center}
        cy={center}
        r={config.radius}
        fill="none"
        stroke={color}
        strokeWidth={config.stroke}
        strokeLinecap="round"
        strokeDasharray={dash}
        transform={`rotate(-90 ${center} ${center})`}
      />
      <text
        x={center}
        y={center}
        textAnchor="middle"
        dominantBaseline="central"
        fill={color}
        fontSize={config.fontSize}
        fontWeight={700}
        fontFamily="var(--font-mono)"
      >
        {display}
      </text>
    </svg>
  );
}
