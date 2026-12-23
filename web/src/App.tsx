import { Suspense, type ReactElement } from 'react';
import { createHubClient, type HubClient } from './api/client';
import { DesktopShell } from './layout/DesktopShell';
import { PhoneShell } from './layout/PhoneShell';
import { useRoute } from './layout/route';
import { LoginPageRoute, PhoneLoginRoute } from './layout/routeModules';
import { useMediaQuery } from './layout/useMediaQuery';
import { useAuthRequired } from './state/auth';
import { HubProvider } from './state/hub';

let hubClient: HubClient | null = null;

function getHubClient(): HubClient {
  hubClient ??= createHubClient();
  return hubClient;
}

function AppContent({ isPhone }: { readonly isPhone: boolean }): ReactElement {
  const authRequired = useAuthRequired();
  const route = useRoute();

  if (authRequired || route.name === 'login') {
    return (
      <Suspense fallback={null}>{isPhone ? <PhoneLoginRoute /> : <LoginPageRoute />}</Suspense>
    );
  }

  return isPhone ? <PhoneShell /> : <DesktopShell />;
}

export interface AppProps {
  /** Injectable for tests; the app creates one client for its lifetime. */
  readonly client?: HubClient;
}

export function App({ client: providedClient }: AppProps = {}): ReactElement {
  const client = providedClient ?? getHubClient();
  const isPhone = useMediaQuery('(max-width: 767.98px)');

  return (
    <HubProvider client={client}>
      <AppContent isPhone={isPhone} />
    </HubProvider>
  );
}
