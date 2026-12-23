import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  HubError,
  type HubClient,
  type HubFailure,
  type HubStatus,
  type TerminalChannel,
  type Unsubscribe,
} from '../api/client';
import { MockHub } from '../api/mock/mockHub';
import { App } from '../App';
import { HubProvider } from '../state/hub';
import { setMediaQueryMatches } from '../test/setup';
import { LoginPage } from './LoginPage';
import { PhoneLogin } from './PhoneLogin';

class LoginClient implements HubClient {
  readonly name = 'login-test';
  readonly loginCalls: { username: string; password: string; remember: boolean }[] = [];
  loginFailure: HubFailure | null = null;
  private readonly statusValue: HubStatus = 'live';
  private readonly eventListeners = new Set<(raw: unknown) => void>();

  status(): HubStatus {
    return this.statusValue;
  }

  onStatus(): Unsubscribe {
    return () => {
      // The status never changes.
    };
  }

  authRequired(): boolean {
    return false;
  }

  onAuthRequired(): Unsubscribe {
    return () => {
      // The sign-in requirement never changes here.
    };
  }

  me(): Promise<{ username: string }> {
    return Promise.resolve({ username: 'admin' });
  }

  login(username: string, password: string, remember: boolean): Promise<void> {
    this.loginCalls.push({ username, password, remember });
    if (this.loginFailure !== null) {
      return Promise.reject(new HubError(this.loginFailure));
    }
    return Promise.resolve();
  }

  logout(): Promise<void> {
    return Promise.resolve();
  }

  pairRequests(): Promise<never[]> {
    return Promise.resolve([]);
  }

  approvePair(): Promise<void> {
    return Promise.resolve();
  }

  denyPair(): Promise<void> {
    return Promise.resolve();
  }

  machines(): Promise<never[]> {
    return Promise.resolve([]);
  }

  revokeMachine(): Promise<void> {
    return Promise.resolve();
  }

  removeMachine(): Promise<void> {
    return Promise.resolve();
  }

  recent(): Promise<readonly unknown[]> {
    return Promise.resolve([]);
  }

  subscribe(listener: (raw: unknown) => void): Unsubscribe {
    this.eventListeners.add(listener);
    return () => {
      this.eventListeners.delete(listener);
    };
  }

  terminal(): TerminalChannel {
    throw new Error('terminals are not used in login tests');
  }

  setMachineTerminalAllowed(): Promise<void> {
    return Promise.resolve();
  }

  terminals(): Promise<never[]> {
    return Promise.resolve([]);
  }

  decide(): Promise<void> {
    return Promise.resolve();
  }

  reconnect(): void {
    // Nothing to reconnect.
  }

  catchingUp(): boolean {
    return false;
  }

  onCatchingUp(): Unsubscribe {
    return () => {
      // The client never catches up.
    };
  }

  close(): void {
    this.eventListeners.clear();
  }
}

function renderLogin(client: LoginClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <LoginPage />
    </HubProvider>,
  );
}

function renderPhoneLogin(client: LoginClient): ReturnType<typeof render> {
  return render(
    <HubProvider client={client}>
      <PhoneLogin />
    </HubProvider>,
  );
}

async function submitLogin(): Promise<void> {
  await act(async () => {
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    await Promise.resolve();
  });
}

describe('LoginPage', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    window.location.hash = '';
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    window.location.hash = '';
  });

  it('renders the board fields, remember box and forgot-password note', () => {
    renderLogin(new LoginClient());

    expect(screen.getByRole('heading', { name: 'Sign in to crucible' })).toBeInTheDocument();
    expect(screen.getByLabelText('Username')).toHaveAttribute('autocomplete', 'username');
    expect(screen.getByLabelText('Password')).toHaveAttribute('autocomplete', 'current-password');
    expect(
      screen.getByRole('checkbox', { name: 'Remember this browser for 30 days' }),
    ).toBeChecked();
    expect(screen.getByText(/Forgot the password\?/)).toBeInTheDocument();
    expect(screen.getByText('crucible server reset-login')).toBeInTheDocument();

    // Passkeys and the "or" divider are not part of M4.
    expect(screen.queryByText('Sign in with a passkey')).not.toBeInTheDocument();
    expect(screen.queryByText('or')).not.toBeInTheDocument();
  });

  it('shows the board error with the real attempts left and clears the password', async () => {
    const client = new LoginClient();
    client.loginFailure = { kind: 'invalid', attemptsLeft: 4 };
    renderLogin(client);

    fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'admin' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'wrong' } });
    await submitLogin();

    expect(screen.getByRole('alert')).toHaveTextContent(
      "That username and password don't match. 4 attempts left before a 5-minute lockout.",
    );
    expect(screen.getByLabelText('Password')).toHaveValue('');
    expect(client.loginCalls).toEqual([{ username: 'admin', password: 'wrong', remember: true }]);
  });

  it('shows the remaining minutes when the login is locked', async () => {
    const client = new LoginClient();
    client.loginFailure = { kind: 'locked', retryAfterSeconds: 287 };
    renderLogin(client);

    fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'admin' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'wrong' } });
    await submitLogin();

    expect(screen.getByRole('alert')).toHaveTextContent(
      'Too many attempts. Try again in 5 minutes.',
    );
  });

  it('signs in with the unchecked remember box', async () => {
    const client = new LoginClient();
    renderLogin(client);

    fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'admin' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'crucible-demo' } });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Remember this browser for 30 days' }));
    await submitLogin();

    expect(client.loginCalls).toEqual([
      { username: 'admin', password: 'crucible-demo', remember: false },
    ]);
    expect(screen.getByLabelText('Password')).toHaveValue('');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });
});

describe('PhoneLogin', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    window.location.hash = '';
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    window.location.hash = '';
  });

  it('renders the phone board without remember, passkey or divider', () => {
    renderPhoneLogin(new LoginClient());

    expect(screen.getByRole('heading', { name: 'crucible' })).toBeInTheDocument();
    expect(screen.getByText('hub reachable over NetBird')).toBeInTheDocument();
    expect(screen.getByLabelText('Username')).toHaveAttribute('autocomplete', 'username');
    expect(screen.getByLabelText('Password')).toHaveAttribute('autocomplete', 'current-password');
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
    expect(screen.queryByText('Sign in with a passkey')).not.toBeInTheDocument();
    expect(screen.queryByText('or use your password')).not.toBeInTheDocument();
    expect(screen.getByText(/Notifications never contain prompts or code\./)).toBeInTheDocument();
  });

  it('signs in without the 30-day remember option', async () => {
    const client = new LoginClient();
    renderPhoneLogin(client);

    fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'admin' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'crucible-demo' } });
    await submitLogin();

    expect(client.loginCalls).toEqual([
      { username: 'admin', password: 'crucible-demo', remember: false },
    ]);
  });
});

describe('App sign-in gate', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    setMediaQueryMatches('(max-width: 767.98px)', false);
    window.location.hash = '';
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
    window.location.hash = '';
  });

  it('shows the sign-in page after signing out and returns after signing in', async () => {
    const hub = new MockHub({ loop: false });
    const { unmount } = render(<App client={hub} />);

    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(screen.getByRole('button', { name: 'Sign out' })).toBeInTheDocument();

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(screen.getByRole('heading', { name: 'Sign in to crucible' })).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: 'Hardware' })).not.toBeInTheDocument();

    fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'admin' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'crucible-demo' } });
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(screen.getByRole('region', { name: 'Hardware' })).toBeInTheDocument();

    unmount();
    hub.close();
  });
});
