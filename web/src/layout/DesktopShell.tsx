import { Suspense, useMemo, type ReactElement } from 'react';
import { ApprovalAnnouncer } from '../approvals/ApprovalAnnouncer';
import { lastEventTime } from '../phone/derive';
import { useEvents, useHubClient, useHubStatus } from '../state/hub';
import { SelectionProvider } from '../state/SelectionProvider';
import { useCatchingUp } from '../state/useCatchingUp';
import { useRoute, type Route } from './route';
import { DesktopHomeRoute, MachinesRoute, SessionsRoute, TranscriptRoute } from './routeModules';
import { TopBar } from './TopBar';
import styles from './DesktopShell.module.css';

function Spinner(): ReactElement {
  return (
    <svg
      className={styles.spinner}
      width="14"
      height="14"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="2.4"
      strokeLinecap="round"
      aria-hidden="true"
    >
      <path d="M21 12a9 9 0 1 1-6.2-8.6" />
    </svg>
  );
}

function OfflineBanner({
  lastKnown,
  onRetry,
}: {
  readonly lastKnown: string | null;
  readonly onRetry: () => void;
}): ReactElement {
  return (
    <>
      <div role="status" className={`${styles.banner} ${styles.offlineBanner}`}>
        <span className={styles.bannerText}>
          <Spinner />
          Lost connection to the hub. Retrying automatically.
        </span>
        <button type="button" className={styles.retryButton} onClick={onRetry}>
          Retry now
        </button>
      </div>
      <p className={styles.lastKnown}>
        Showing data from {lastKnown ?? '—'} · read-only until reconnected
      </p>
      <p className={styles.offlineNote}>
        Agents keep running on their machines. Approve and type are disabled until the connection is
        back.
      </p>
    </>
  );
}

function CatchingUpBanner(): ReactElement {
  return (
    <div role="status" className={`${styles.banner} ${styles.catchingBanner}`}>
      <span className={styles.bannerText}>
        <Spinner />
        Client catching up · replaying buffered events.
      </span>
    </div>
  );
}

function RouteFallback(): ReactElement {
  return (
    <div role="status" className={styles.routeFallback}>
      <Spinner />
      Loading…
    </div>
  );
}

function DesktopRoute({ route }: { readonly route: Route }): ReactElement {
  return (
    <Suspense fallback={<RouteFallback />}>
      {(() => {
        switch (route.name) {
          case 'sessions':
            return <SessionsRoute />;
          case 'session':
            return <TranscriptRoute id={route.id} />;
          case 'machines':
            return <MachinesRoute />;
          default:
            return <DesktopHomeRoute />;
        }
      })()}
    </Suspense>
  );
}

function DesktopShellContent(): ReactElement {
  const route = useRoute();
  const status = useHubStatus();
  const client = useHubClient();
  const catchingUp = useCatchingUp();
  const events = useEvents();
  const lastKnown = useMemo(() => lastEventTime(events), [events]);
  const offline = status === 'offline';

  return (
    <div className={styles.page}>
      <TopBar />
      <ApprovalAnnouncer />

      {offline ? (
        <OfflineBanner
          lastKnown={lastKnown}
          onRetry={() => {
            client.reconnect();
          }}
        />
      ) : catchingUp ? (
        <CatchingUpBanner />
      ) : null}

      <main
        className={
          offline ? `${styles.routeContent} ${styles.routeContentDimmed}` : styles.routeContent
        }
        inert={offline}
      >
        <DesktopRoute route={route} />
      </main>
    </div>
  );
}

export function DesktopShell(): ReactElement {
  return (
    <SelectionProvider>
      <DesktopShellContent />
    </SelectionProvider>
  );
}
