import { useId, useState, type ReactElement, type SyntheticEvent } from 'react';
import { hubFailure, type HubFailure } from '../api/client';
import { StatusDot } from '../components/StatusDot';
import { parseRoute } from '../layout/route';
import { useHubClient } from '../state/hub';
import { CrucibleLogo } from './CrucibleLogo';
import { failureMessage } from './derive';
import styles from './PhoneLogin.module.css';

export function PhoneLogin(): ReactElement {
  const client = useHubClient();
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<HubFailure | null>(null);
  const usernameId = useId();
  const passwordId = useId();

  const submit = async (event: SyntheticEvent<HTMLFormElement>): Promise<void> => {
    event.preventDefault();
    if (busy) {
      return;
    }

    setBusy(true);
    setFailure(null);
    try {
      await client.login(username, password, false);
      if (parseRoute(window.location.hash).name === 'login') {
        window.location.hash = '#/';
      }
    } catch (error) {
      setFailure(hubFailure(error));
    } finally {
      setPassword('');
      setBusy(false);
    }
  };

  return (
    <main className={styles.page}>
      <div className={styles.brand}>
        <CrucibleLogo size={44} />
        <h1 className={styles.title}>crucible</h1>
        <span className={styles.hubLine}>
          <StatusDot color="var(--ok)" size={7} />
          hub reachable over NetBird
        </span>
      </div>

      <form className={styles.form} onSubmit={(event) => void submit(event)}>
        {failure === null ? null : (
          <div role="alert" className={styles.error}>
            {failureMessage(failure)}
          </div>
        )}

        <div className={styles.field}>
          <label htmlFor={usernameId} className={styles.label}>
            Username
          </label>
          <input
            id={usernameId}
            className={styles.input}
            type="text"
            autoComplete="username"
            value={username}
            onChange={(event) => {
              setUsername(event.target.value);
            }}
          />
        </div>

        <div className={styles.field}>
          <label htmlFor={passwordId} className={styles.label}>
            Password
          </label>
          <input
            id={passwordId}
            className={styles.input}
            type="password"
            autoComplete="current-password"
            value={password}
            onChange={(event) => {
              setPassword(event.target.value);
            }}
          />
        </div>

        <button type="submit" className={styles.submit} disabled={busy}>
          {busy ? 'Signing in…' : 'Sign in'}
        </button>
      </form>

      <p className={styles.note}>
        Add crucible to your home screen to get approval notifications. Notifications never contain
        prompts or code.
      </p>
    </main>
  );
}
