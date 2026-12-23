import { useEffect, useId, useRef, useState, type ReactElement } from 'react';
import { StatusDot } from '../components/StatusDot';
import {
  clientStateSummary,
  clientTooltipLines,
  clientTooltipText,
  latestUnrecordedGap,
  liveClientMachines,
  resolveClientMachine,
} from '../machines/clientStatus';
import { useClientMachine } from '../machines/useClientMachine';
import { usePairedMachines } from '../machines/usePairedMachines';
import { useEvents } from '../state/hub';
import { useNow } from '../state/useNow';
import styles from './ClientChip.module.css';

export function ClientChip(): ReactElement {
  const now = useNow(1000);
  const events = useEvents();
  const { machines } = usePairedMachines();
  const [remembered, setRemembered] = useClientMachine();
  const [open, setOpen] = useState(false);
  const buttonRef = useRef<HTMLButtonElement>(null);
  const stateRef = useRef<HTMLDivElement>(null);
  const popoverId = useId();

  const candidates = liveClientMachines(machines);
  const showPicker = candidates.length > 1;
  const chosen = resolveClientMachine(machines, remembered);
  const unrecorded = chosen === null ? null : latestUnrecordedGap(events, chosen.name, now);
  const summary = chosen === null ? null : clientStateSummary(chosen, now, unrecorded);
  const tooltipLines = chosen === null ? null : clientTooltipLines(chosen, now, unrecorded);
  const tooltipText = chosen === null ? null : clientTooltipText(chosen, now, unrecorded);

  useEffect(() => {
    if (!open) {
      return;
    }
    const onKeyDown = (event: KeyboardEvent): void => {
      if (event.key === 'Escape') {
        setOpen(false);
        buttonRef.current?.focus();
      }
    };
    const onPointerDown = (event: Event): void => {
      if (event.target instanceof Node && stateRef.current?.contains(event.target) !== true) {
        setOpen(false);
      }
    };
    document.addEventListener('keydown', onKeyDown);
    document.addEventListener('pointerdown', onPointerDown);
    return () => {
      document.removeEventListener('keydown', onKeyDown);
      document.removeEventListener('pointerdown', onPointerDown);
    };
  }, [open]);

  return (
    <div className={styles.clientChip}>
      <span className={styles.chipLabel}>Client</span>

      {showPicker ? (
        <label className={styles.picker}>
          <span className={styles.pickerLabel}>This browser is on:</span>
          <select
            className={styles.select}
            aria-label="This browser is on"
            value={chosen?.name ?? ''}
            onChange={(event) => {
              const next = event.currentTarget.value;
              setRemembered(next === '' ? null : next);
              setOpen(false);
            }}
          >
            <option value="">browser</option>
            {candidates.map((machine) => (
              <option key={machine.name} value={machine.name}>
                {machine.name}
              </option>
            ))}
          </select>
        </label>
      ) : null}

      {chosen !== null && summary !== null && tooltipText !== null && tooltipLines !== null ? (
        <div ref={stateRef} className={styles.stateWrap}>
          <button
            ref={buttonRef}
            type="button"
            className={styles.stateButton}
            style={{ color: summary.color }}
            data-tone={summary.tone}
            title={tooltipText}
            aria-label={tooltipText}
            aria-expanded={open}
            aria-haspopup="true"
            aria-controls={open ? popoverId : undefined}
            aria-describedby={open ? popoverId : undefined}
            onClick={() => {
              setOpen(!open);
            }}
          >
            <StatusDot color={summary.color} size={6} />
            <span className={styles.stateText}>{summary.text}</span>
          </button>

          {open ? (
            <div id={popoverId} role="tooltip" className={styles.popover}>
              {tooltipLines.map((line) => (
                <span key={line} className={styles.popoverLine}>
                  {line}
                </span>
              ))}
            </div>
          ) : null}
        </div>
      ) : chosen === null && !showPicker ? (
        <span className={styles.monoValue} title="not reported yet">
          —
        </span>
      ) : null}
    </div>
  );
}
