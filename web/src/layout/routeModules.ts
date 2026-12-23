import { lazyRoute } from './lazyRoute';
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

export const DesktopHomeRoute = lazyRoute('desktop-home', loadDesktopHome);
export const PhoneHomeRoute = lazyRoute('phone-home', loadPhoneHome);
export const LoginPageRoute = lazyRoute('login-page', loadLoginPage);
export const PhoneLoginRoute = lazyRoute('phone-login', loadPhoneLogin);
export const SessionsRoute = lazyRoute('sessions', loadSessionsPage);
export const TranscriptRoute = lazyRoute('transcript', loadTranscriptPanel);
export const MachinesRoute = lazyRoute('machines', loadMachinesPage);
export const PhoneApprovalsRoute = lazyRoute('phone-approvals', loadPhoneApprovals);
export const PhoneMachinesRoute = lazyRoute('phone-machines', loadPhoneMachines);
export const PhoneSessionRoute = lazyRoute('phone-session', loadPhoneSession);
export const PhoneSessionsRoute = lazyRoute('phone-sessions', loadPhoneSessions);
