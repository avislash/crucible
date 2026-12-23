import { useCallback, useMemo, useState, type ReactElement } from 'react';
import { hubFailure, type PairRequest } from '../api/client';
import { SectionHeading } from '../components/SectionHeading';
import { StatusDot } from '../components/StatusDot';
import { MachineRow } from '../machines/MachineRow';
import {
  PairRequestCard,
  PairingOutcomeLine,
  type PairingOutcome,
} from '../machines/PairRequestCard';
import {
  clientStateSummary,
  clientTooltipText,
  latestUnrecordedGap,
  resolveClientMachine,
} from '../machines/clientStatus';
import { usePairedMachines } from '../machines/usePairedMachines';
import { useClientMachine } from '../machines/useClientMachine';
import { usePolling } from '../machines/usePolling';
import { useShowRevoked } from '../machines/useShowRevoked';
import { visibleMachines } from '../machines/derive';
import { useEvents, useHubClient } from '../state/hub';
import { useNow } from '../state/useNow';
import { meterWidth } from '../styles/tokens';
import { derivePhoneMachines, type PhoneMachine, type PhoneTemperatureTone } from './derive';
import styles from './PhoneMachines.module.css';

const POLL_INTERVAL_MS = 5_000;
const POLL_SECONDS = POLL_INTERVAL_MS / 1000;

function temperatureClass(tone: PhoneTemperatureTone): string {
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

function MachineCardView({ machine }: { readonly machine: PhoneMachine }): ReactElement {
  return (
    <section aria-label={machine.host} className={styles.card}>
      <div className={styles.topRow}>
        <StatusDot color={machine.dot} size={8} />
        <span className={styles.name}>{machine.host}</span>
        <span className={styles.description}>{machine.description}</span>
        <span className={styles.telemetry}>
          {machine.powerText} ·{' '}
          <span className={temperatureClass(machine.temperatureTone)}>
            {machine.temperatureText}
          </span>
        </span>
      </div>

      <div className={styles.bars}>
        {machine.bars.map((bar) => (
          <div key={bar.key} className={styles.bar}>
            <span className={styles.barLabel}>{bar.label}</span>
            <span className={styles.barValue}>{bar.value}</span>
            <span className={styles.track}>
              {bar.percent === null ? null : (
                <span
                  className={styles.fill}
                  style={{
                    width: `${meterWidth(bar.percent)}%`,
                    background: bar.color,
                  }}
                />
              )}
            </span>
          </div>
        ))}
      </div>

      {machine.note === null ? null : <span className={styles.note}>{machine.note}</span>}
    </section>
  );
}

export function PhoneMachines(): ReactElement {
  const client = useHubClient();
  const events = useEvents();
  const now = useNow(1000);
  const {
    machines: pairedMachines,
    loaded: machinesLoaded,
    error: machinesError,
    refresh: refreshMachines,
  } = usePairedMachines();
  const [remembered] = useClientMachine();
  const [requests, setRequests] = useState<readonly PairRequest[]>([]);
  const [requestsLoaded, setRequestsLoaded] = useState(false);
  const [requestError, setRequestError] = useState<unknown>(null);
  const [outcome, setOutcome] = useState<PairingOutcome | null>(null);
  const [showRevoked, setShowRevoked] = useShowRevoked();
  const { machines, hottest } = useMemo(() => derivePhoneMachines(events, now), [events, now]);
  const loaded = machinesLoaded && requestsLoaded;
  const failure = machinesError ?? requestError;
  const loadError =
    failure === null || failure === undefined
      ? null
      : hubFailure(failure).kind === 'unauthorized'
        ? 'Your session expired. Sign in again.'
        : `Could not refresh the machine list. Retrying every ${POLL_SECONDS} seconds.`;
  const revokedCount = useMemo(
    () => pairedMachines.filter((machine) => machine.revoked).length,
    [pairedMachines],
  );
  const visiblePairedMachines = useMemo(
    () => visibleMachines(pairedMachines, showRevoked),
    [pairedMachines, showRevoked],
  );
  const chosenMachine = resolveClientMachine(pairedMachines, remembered);
  const unrecorded =
    chosenMachine === null ? null : latestUnrecordedGap(events, chosenMachine.name, now);
  const clientState =
    chosenMachine === null ? null : clientStateSummary(chosenMachine, now, unrecorded);
  const clientTooltip =
    chosenMachine === null ? null : clientTooltipText(chosenMachine, now, unrecorded);

  const refreshRequests = useCallback(async (): Promise<void> => {
    try {
      const nextRequests = await client.pairRequests();
      setRequests(nextRequests);
      setRequestError(null);
    } catch (requestFailure) {
      setRequestError(requestFailure);
    } finally {
      setRequestsLoaded(true);
    }
  }, [client]);

  usePolling(refreshRequests, POLL_INTERVAL_MS);

  const handleMachineChanged = useCallback((): void => {
    void refreshMachines();
  }, [refreshMachines]);

  const handleDecided = useCallback(
    (result: PairingOutcome): void => {
      setOutcome(result);
      setRequests((current) => current.filter((request) => request.code !== result.code));
      void refreshRequests();
      void refreshMachines();
    },
    [refreshRequests, refreshMachines],
  );

  const pairingVisible = requests.length > 0 || outcome !== null;

  return (
    <>
      <header className={styles.header}>
        <h1 className={styles.title}>Machines</h1>
        <span className={styles.headerNote}>updated every {POLL_SECONDS} s</span>
      </header>

      <div className={styles.content}>
        {clientState === null ? null : (
          <div
            className={styles.clientState}
            style={{ color: clientState.color }}
            data-tone={clientState.tone}
            title={clientTooltip ?? undefined}
            aria-label={clientTooltip ?? undefined}
          >
            <StatusDot color={clientState.color} size={8} />
            <span>{clientState.text}</span>
          </div>
        )}

        {requests.length > 0 ? (
          <div role="status" aria-live="polite" className="sr-only">
            {requests.length} {requests.length === 1 ? 'pairing request' : 'pairing requests'}{' '}
            waiting
          </div>
        ) : null}

        {pairingVisible ? (
          <section aria-label="Pairing" className={styles.pairing}>
            <SectionHeading>Pairing</SectionHeading>
            {outcome === null ? null : <PairingOutcomeLine outcome={outcome} />}
            {requests.map((request) => (
              <PairRequestCard
                key={request.id}
                request={request}
                now={now}
                phone
                onDecided={handleDecided}
              />
            ))}
          </section>
        ) : null}

        {hottest === null ? null : (
          <div role="status" className={styles.warning}>
            <span className={styles.warningDot} />
            <span>
              {hottest.host} GPU at {hottest.temperatureText} under load. Fine, but warmer than
              usual.
            </span>
          </div>
        )}

        {machines.length === 0 ? (
          <p className={styles.empty}>Waiting for machine metrics.</p>
        ) : (
          machines.map((machine) => <MachineCardView key={machine.host} machine={machine} />)
        )}

        <section aria-label="Paired machines" className={styles.paired}>
          <div className={styles.pairedHeader}>
            <SectionHeading>Paired machines</SectionHeading>
            {revokedCount === 0 ? null : (
              <button
                type="button"
                className={styles.showRevoked}
                aria-pressed={showRevoked}
                onClick={() => {
                  setShowRevoked(!showRevoked);
                }}
              >
                {showRevoked ? 'Hide revoked' : `Show revoked (${revokedCount})`}
              </button>
            )}
          </div>
          {loadError === null ? null : (
            <div role="alert" className={styles.loadError}>
              {loadError}
            </div>
          )}
          {!loaded ? (
            <p className={styles.empty}>Loading machines…</p>
          ) : pairedMachines.length === 0 ? (
            <p className={styles.empty}>No paired machines yet.</p>
          ) : visiblePairedMachines.length === 0 ? (
            <p className={styles.empty}>No active machines.</p>
          ) : (
            visiblePairedMachines.map((machine) => (
              <MachineRow
                key={`${machine.name}:${machine.pairedAt}:${machine.revoked ? 'revoked' : 'live'}`}
                machine={machine}
                now={now}
                phone
                onChanged={handleMachineChanged}
              />
            ))
          )}
        </section>
      </div>
    </>
  );
}
