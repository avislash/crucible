import { memo, type ReactElement } from 'react';
import { StatusDot } from '../components/StatusDot';
import { deepEqual } from '../state/equality';
import type { NodeRef } from '../state/nodes';
import type { HardwareMachine, TemperatureTone } from './derive';
import { HardwareMeter } from './HardwareMeter';
import styles from './hardware.module.css';

export interface MachineCardProps {
  readonly machine: HardwareMachine;
  readonly hasSelection: boolean;
  readonly linked: boolean;
  readonly onToggle: (node: NodeRef) => void;
}

function temperatureClass(tone: TemperatureTone): string {
  switch (tone) {
    case 'normal':
      return styles.tempNormal ?? '';
    case 'warm':
      return styles.tempWarm ?? '';
    case 'hot':
      return styles.tempHot ?? '';
    case 'muted':
      return styles.tempMuted ?? '';
  }
}

function MachineCardComponent({
  machine,
  hasSelection,
  linked,
  onToggle,
}: MachineCardProps): ReactElement {
  const classes = [
    styles.card,
    linked ? styles.selected : undefined,
    hasSelection && !linked ? styles.dim : undefined,
  ]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return (
    <button
      type="button"
      className={classes}
      aria-label={machine.ariaLabel}
      aria-pressed={linked}
      onClick={() => {
        if (machine.node !== null) {
          onToggle(machine.node);
        }
      }}
    >
      <span className={styles.topRow}>
        <StatusDot color={machine.online ? 'var(--ok)' : 'var(--text-muted)'} />
        {machine.online ? null : (
          <>
            <span className={styles.offline}>offline</span>
            {machine.lastSeenText === null ? null : (
              <span className={styles.offlineMeta}>last seen {machine.lastSeenText}</span>
            )}
          </>
        )}
        <span className={styles.name}>{machine.host}</span>
        <span className={styles.description}>{machine.description}</span>
        <span className={styles.telemetry}>
          <span>{machine.powerText}</span>
          <span aria-hidden="true"> · </span>
          <span className={temperatureClass(machine.temperatureTone)}>
            {machine.temperatureText}
          </span>
        </span>
      </span>

      <span className={styles.bars}>
        {machine.bars.map((bar) => (
          <HardwareMeter key={bar.key} bar={bar} />
        ))}
      </span>
    </button>
  );
}

export const MachineCard = memo(MachineCardComponent, (previous, next) => {
  return (
    previous.hasSelection === next.hasSelection &&
    previous.linked === next.linked &&
    deepEqual(previous.machine, next.machine)
  );
});
