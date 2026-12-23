import { Suspense, type ReactElement } from 'react';
import { ApprovalAnnouncer } from '../approvals/ApprovalAnnouncer';
import { usePendingApprovals } from '../state/derived';
import { BottomNav } from './BottomNav';
import {
  PhoneApprovalsRoute,
  PhoneHomeRoute,
  PhoneLoginRoute,
  PhoneMachinesRoute,
  PhoneSessionRoute,
  PhoneSessionsRoute,
} from './routeModules';
import { useRoute, type Route } from './route';
import styles from './PhoneShell.module.css';

function PhoneFallback(): ReactElement {
  return (
    <div role="status" className={styles.fallback}>
      Loading…
    </div>
  );
}

function PhoneScreen({ route }: { readonly route: Route }): ReactElement {
  switch (route.name) {
    case 'home':
      return <PhoneHomeRoute />;

    case 'approvals':
      return <PhoneApprovalsRoute />;

    case 'sessions':
      return <PhoneSessionsRoute />;

    case 'session':
      return <PhoneSessionRoute key={route.id} id={route.id} />;

    case 'machines':
      return <PhoneMachinesRoute />;

    case 'login':
      return <PhoneLoginRoute />;
  }
}

export function PhoneShell(): ReactElement {
  const route = useRoute();
  const pending = usePendingApprovals();

  return (
    <div className={styles.shell}>
      <main className={styles.main}>
        <Suspense fallback={<PhoneFallback />}>
          <PhoneScreen route={route} />
        </Suspense>
      </main>
      <ApprovalAnnouncer />
      <BottomNav count={pending.count} />
    </div>
  );
}
