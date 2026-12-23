import { preloadRoute } from './lazyRoute';
import {
  loadDesktopHome,
  loadLoginPage,
  loadMachinesPage,
  loadPhoneApprovals,
  loadPhoneHome,
  loadPhoneLogin,
  loadPhoneMachines,
  loadPhoneSession,
  loadPhoneSessions,
  loadSessionsPage,
  loadTranscriptPanel,
} from './routeLoaders';

/** Preload every route module so tests render them synchronously. */
export async function preloadRoutes(): Promise<void> {
  await Promise.all([
    preloadRoute('desktop-home', loadDesktopHome),
    preloadRoute('phone-home', loadPhoneHome),
    preloadRoute('login-page', loadLoginPage),
    preloadRoute('phone-login', loadPhoneLogin),
    preloadRoute('sessions', loadSessionsPage),
    preloadRoute('transcript', loadTranscriptPanel),
    preloadRoute('machines', loadMachinesPage),
    preloadRoute('phone-approvals', loadPhoneApprovals),
    preloadRoute('phone-machines', loadPhoneMachines),
    preloadRoute('phone-session', loadPhoneSession),
    preloadRoute('phone-sessions', loadPhoneSessions),
  ]);
}
