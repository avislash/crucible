export const loadDesktopHome = () => import('./DesktopHome').then((module) => module.DesktopHome);

export const loadPhoneHome = () => import('../phone/PhoneHome').then((module) => module.PhoneHome);

export const loadLoginPage = () => import('../auth/LoginPage').then((module) => module.LoginPage);

export const loadPhoneLogin = () =>
  import('../auth/PhoneLogin').then((module) => module.PhoneLogin);

export const loadSessionsPage = () =>
  import('../sessions/SessionsPage').then((module) => module.SessionsPage);

export const loadTranscriptPanel = () =>
  import('../sessions/TranscriptPanel').then((module) => module.TranscriptPanel);

export const loadMachinesPage = () =>
  import('../machines/MachinesPage').then((module) => module.MachinesPage);

export const loadPhoneApprovals = () =>
  import('../phone/PhoneApprovals').then((module) => module.PhoneApprovals);

export const loadPhoneMachines = () =>
  import('../phone/PhoneMachines').then((module) => module.PhoneMachines);

export const loadPhoneSession = () =>
  import('../phone/PhoneSession').then((module) => module.PhoneSession);

export const loadPhoneSessions = () =>
  import('../phone/PhoneSessions').then((module) => module.PhoneSessions);
