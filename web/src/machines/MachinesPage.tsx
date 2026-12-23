import { useCallback, useMemo, useState, type ReactElement } from 'react';
import { hubFailure, type PairRequest } from '../api/client';
import { useHubClient } from '../state/hub';
import { useNow } from '../state/useNow';
import { MachineRow } from './MachineRow';
import { PairRequestCard, PairingOutcomeLine, type PairingOutcome } from './PairRequestCard';
import { visibleMachines } from './derive';
import { usePairedMachines } from './usePairedMachines';
import { usePolling } from './usePolling';
import { useShowRevoked } from './useShowRevoked';
import styles from './MachinesPage.module.css';

const POLL_INTERVAL_MS = 5_000;

export function MachinesPage(): ReactElement {
  const client = useHubClient();
  const now = useNow(1000);
  const {
    machines,
    loaded: machinesLoaded,
    error: machinesError,
    refresh: refreshMachines,
  } = usePairedMachines();
  const [requests, setRequests] = useState<readonly PairRequest[]>([]);
  const [requestsLoaded, setRequestsLoaded] = useState(false);
  const [requestError, setRequestError] = useState<unknown>(null);
  const [outcome, setOutcome] = useState<PairingOutcome | null>(null);
  const [showRevoked, setShowRevoked] = useShowRevoked();
  const loaded = machinesLoaded && requestsLoaded;
  const failure = machinesError ?? requestError;
  const loadError =
    failure === null || failure === undefined || hubFailure(failure).kind === 'unauthorized'
      ? null
      : 'Could not refresh the machine list. Retrying every 5 seconds.';
  const revokedCount = useMemo(
    () => machines.filter((machine) => machine.revoked).length,
    [machines],
  );
  const rows = useMemo(() => visibleMachines(machines, showRevoked), [machines, showRevoked]);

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

  const handleDecided = useCallback(
    (result: PairingOutcome): void => {
      setOutcome(result);
      setRequests((current) => current.filter((request) => request.code !== result.code));
      void refreshRequests();
      void refreshMachines();
    },
    [refreshRequests, refreshMachines],
  );

  const handleMachineChanged = useCallback((): void => {
    void refreshMachines();
  }, [refreshMachines]);

  return (
    <div className={styles.page}>
      <div className={styles.headingRow}>
        <div>
          <h1 className={styles.title}>Machines</h1>
          <p className={styles.subtitle}>
            Every machine that can talk to this hub, and what it's allowed to do.
          </p>
        </div>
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
        <div role="status" className={styles.loadError}>
          {loadError}
        </div>
      )}

      {outcome === null ? null : <PairingOutcomeLine outcome={outcome} />}

      {outcome === null && requests.length > 0 ? (
        <div role="status" aria-live="polite" className="sr-only">
          {requests.length} {requests.length === 1 ? 'pairing request' : 'pairing requests'} waiting
        </div>
      ) : null}

      {requests.length === 0 ? null : (
        <section aria-label="Pairing requests" className={styles.requests}>
          {requests.map((request) => (
            <PairRequestCard
              key={request.id}
              request={request}
              now={now}
              onDecided={handleDecided}
            />
          ))}
        </section>
      )}

      <section aria-label="Paired machines" className={styles.tableSection}>
        <div className={styles.tableWrap}>
          <div className={styles.table}>
            <div className={styles.tableHead} aria-hidden="true">
              <span>Machine</span>
              <span>Capabilities</span>
              <span>Last seen</span>
              <span>Terminal access</span>
              <span />
            </div>

            {!loaded ? (
              <p className={styles.empty}>Loading machines…</p>
            ) : machines.length === 0 ? (
              <p className={styles.empty}>No paired machines yet.</p>
            ) : rows.length === 0 ? (
              <p className={styles.empty}>No active machines.</p>
            ) : (
              rows.map((machine) => (
                <MachineRow
                  key={`${machine.name}:${machine.pairedAt}:${machine.revoked ? 'revoked' : 'live'}`}
                  machine={machine}
                  now={now}
                  onChanged={handleMachineChanged}
                />
              ))
            )}
          </div>
        </div>
      </section>

      <p className={styles.footnote}>
        Revoking invalidates the machine's token and its gateway keys immediately. Its sessions keep
        running locally but stop reporting here.
      </p>
    </div>
  );
}
