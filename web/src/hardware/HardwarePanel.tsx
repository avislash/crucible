import type { ReactElement } from 'react';
import { useHardwareMachines, useLinkedMachineHosts } from '../state/derived';
import { useSelection } from '../state/selection';
import { useNow } from '../state/useNow';
import { MachineCard } from './MachineCard';
import styles from './hardware.module.css';

export function HardwarePanel(): ReactElement {
  const now = useNow(1000);
  const { selected, toggle } = useSelection();

  const machines = useHardwareMachines(now);
  const linkedHosts = useLinkedMachineHosts(selected, machines);

  return (
    <div className={styles.body}>
      {machines.length === 0 ? (
        <p className={styles.empty}>Waiting for machine metrics.</p>
      ) : (
        machines.map((machine) => {
          const linked = linkedHosts.has(machine.host);
          return (
            <MachineCard
              key={machine.host}
              machine={machine}
              hasSelection={selected !== null}
              linked={linked}
              onToggle={toggle}
            />
          );
        })
      )}
    </div>
  );
}
