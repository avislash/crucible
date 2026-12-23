import { useState, type ReactElement } from 'react';
import { hubFailure, type PairedMachine } from '../api/client';
import { StatusDot } from '../components/StatusDot';
import { useHubClient } from '../state/hub';
import {
  capabilitiesFor,
  machineActionError,
  pairedDate,
  seenState,
  type CapabilityTone,
} from './derive';
import styles from './MachineRow.module.css';

function capabilityClass(tone: CapabilityTone): string {
  return tone === 'danger' ? (styles.capDanger ?? '') : (styles.cap ?? '');
}

export interface MachineRowProps {
  readonly machine: PairedMachine;
  readonly now: number;
  readonly onChanged: () => void;
  /** Phone layout: stacked card with 44 px touch targets. */
  readonly phone?: boolean;
}

export function MachineRow({
  machine,
  now,
  onChanged,
  phone = false,
}: MachineRowProps): ReactElement {
  const client = useHubClient();
  const [confirming, setConfirming] = useState(false);
  const [confirmingRemove, setConfirmingRemove] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const seen = seenState(machine.lastSeenAt, now);
  const dot = seen.fresh && !machine.revoked ? 'var(--ok)' : 'var(--text-muted)';
  const seenClass = seen.fresh && !machine.revoked ? styles.seenFresh : styles.seenOld;

  const revoke = async (): Promise<void> => {
    if (busy) {
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await client.revokeMachine(machine.name);
      setConfirming(false);
      onChanged();
    } catch (failure) {
      setError(machineActionError(hubFailure(failure), 'revoke'));
    } finally {
      setBusy(false);
    }
  };

  const remove = async (): Promise<void> => {
    if (busy || machine.id === undefined) {
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await client.removeMachine(machine.id);
      setConfirmingRemove(false);
      onChanged();
    } catch (failure) {
      setError(machineActionError(hubFailure(failure), 'remove'));
    } finally {
      setBusy(false);
    }
  };

  const toggleTerminal = async (): Promise<void> => {
    if (busy) {
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await client.setMachineTerminalAllowed(machine.name, !machine.allowedTerminal);
      onChanged();
    } catch (failure) {
      setError(machineActionError(hubFailure(failure), 'terminal'));
    } finally {
      setBusy(false);
    }
  };

  const classes = [
    styles.row,
    phone ? styles.phone : undefined,
    machine.revoked ? styles.revoked : undefined,
  ]
    .filter((value): value is string => value !== undefined && value !== '')
    .join(' ');

  return (
    <div className={classes}>
      <div className={styles.rowGrid}>
        <span className={styles.machineCell}>
          <span className={styles.machineIdentity}>
            <StatusDot color={dot} size={8} />
            <span className={styles.machineName}>{machine.name}</span>
          </span>
          <span className={styles.pairedDate}>paired {pairedDate(machine.pairedAt)}</span>
        </span>

        <span className={styles.caps}>
          {capabilitiesFor(machine).map((capability) => (
            <span
              key={capability.label}
              className={`${styles.cap} ${capabilityClass(capability.tone)}`}
            >
              {capability.label}
            </span>
          ))}
        </span>

        <span className={seenClass}>{seen.text}</span>

        <span className={styles.terminalCell}>
          {machine.internal || machine.revoked ? (
            <span className={styles.notApplicable} aria-hidden="true">
              —
            </span>
          ) : (
            <button
              type="button"
              role="switch"
              aria-checked={machine.allowedTerminal}
              aria-label={`Terminal access for ${machine.name}`}
              className={
                machine.allowedTerminal
                  ? `${styles.terminalToggle} ${styles.terminalOn}`
                  : styles.terminalToggle
              }
              disabled={busy}
              onClick={() => void toggleTerminal()}
            >
              <span className={styles.terminalTrack} aria-hidden="true">
                <span className={styles.terminalThumb} />
              </span>
              <span>{machine.allowedTerminal ? 'On' : 'Off'}</span>
            </button>
          )}
        </span>

        <span className={styles.actions}>
          {machine.internal ? null : machine.revoked ? (
            confirmingRemove && machine.id !== undefined ? (
              <span className={styles.confirm}>
                <span className={styles.confirmText}>
                  Remove {machine.name}? Past events stay, but the machine disappears from this
                  list.
                </span>
                <span className={styles.confirmButtons}>
                  <button
                    type="button"
                    className={styles.cancel}
                    disabled={busy}
                    onClick={() => {
                      setConfirmingRemove(false);
                    }}
                  >
                    Cancel
                  </button>
                  <button
                    type="button"
                    className={styles.confirmRevoke}
                    disabled={busy}
                    aria-label={`Confirm removing ${machine.name}`}
                    onClick={() => void remove()}
                  >
                    {busy ? 'Removing…' : 'Remove'}
                  </button>
                </span>
              </span>
            ) : (
              <span className={styles.revokedActions}>
                <button
                  type="button"
                  className={styles.revoke}
                  disabled
                  aria-label={`Revoke ${machine.name}`}
                >
                  Revoked
                </button>
                {machine.id === undefined ? null : (
                  <button
                    type="button"
                    className={styles.remove}
                    aria-label={`Remove ${machine.name}`}
                    onClick={() => {
                      setError(null);
                      setConfirmingRemove(true);
                    }}
                  >
                    Remove
                  </button>
                )}
              </span>
            )
          ) : confirming ? (
            <span className={styles.confirm}>
              <span className={styles.confirmText}>Revoke {machine.name}?</span>
              <span className={styles.confirmButtons}>
                <button
                  type="button"
                  className={styles.cancel}
                  disabled={busy}
                  onClick={() => {
                    setConfirming(false);
                  }}
                >
                  Cancel
                </button>
                <button
                  type="button"
                  className={styles.confirmRevoke}
                  disabled={busy}
                  aria-label={`Confirm revoking ${machine.name}`}
                  onClick={() => void revoke()}
                >
                  {busy ? 'Revoking…' : 'Revoke'}
                </button>
              </span>
            </span>
          ) : (
            <button
              type="button"
              className={styles.revoke}
              aria-label={`Revoke ${machine.name}`}
              onClick={() => {
                setError(null);
                setConfirming(true);
              }}
            >
              Revoke
            </button>
          )}
        </span>
      </div>

      {error === null ? null : (
        <div role="alert" className={styles.rowError}>
          {error}
        </div>
      )}
    </div>
  );
}
