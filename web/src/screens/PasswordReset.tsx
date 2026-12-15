import { useCallback, useState, type FormEvent } from 'react';

import { api, unwrap } from '../api/client';
import { useAction, useLoad } from '../ui/hooks';
import { ProblemNotice } from '../ui/ProblemNotice';
import { ownedNotStopped } from '../ui/transforms';

// Resetting a password by email (PLAN Goal W, ADR-0036). The console decides
// nothing here: whether reset is offered, who gets a link and whether a link
// is good are the API's to say.

/** Whether the deployment sends links to reset passwords; false until it is known. */
export function useResetEnabled(): boolean {
  const load = useCallback(
    async (signal: AbortSignal) => (await unwrap(api.GET('/password-reset', { signal }))).enabled,
    [],
  );
  return useLoad(load).data ?? false;
}

interface ForgotPasswordProps {
  /** Back to signing in. */
  onBack: () => void;
}

/**
 * Asks for a link to reset a password, by user name or email address. What
 * follows is said the same whatever was typed: the API tells nobody whether
 * there is such a user.
 */
export function ForgotPassword({ onBack }: ForgotPasswordProps) {
  const [login, setLogin] = useState('');
  const [sent, setSent] = useState(false);
  const action = useAction();

  const submit = (event: FormEvent) => {
    event.preventDefault();
    void action.run(async () => {
      await unwrap(api.POST('/password-reset', { body: { login: login.trim() } }));
      setSent(true);
    });
  };

  return (
    <form className="signin-form" onSubmit={submit}>
      <h1>Reset your password</h1>
      {sent ? (
        <p className="signin-ended" role="status">
          If that names a user with an email address, a link to reset the password is on its way to it. The link
          works once, for 30 minutes.
        </p>
      ) : (
        <>
          <p className="text-body-secondary">Type your user name or your email address. We will email you a link.</p>
          <ProblemNotice error={action.error} />
          <label className="field">
            <span>User name or email address</span>
            <input
              className="form-control"
              name="login"
              autoComplete="username"
              autoCapitalize="none"
              required
              maxLength={254}
              value={login}
              onChange={(event) => {
                setLogin(event.target.value);
              }}
            />
          </label>
          <button type="submit" className="btn btn-primary btn-lg signin-submit" disabled={action.busy} title="Email me a link">
            <span className="btn-text">Email me a link</span>
          </button>
        </>
      )}
      <button type="button" className="btn btn-link signin-switch" onClick={onBack}>
        Back to sign in
      </button>
    </form>
  );
}

interface ResetPasswordProps {
  /** The token of the link, as the address carried it. */
  token: string;
  /** Back to signing in, once the password is set or the link is given up on. */
  onDone: () => void;
}

/** The smallest password the API takes; it says so itself too. */
const MIN_PASSWORD = 12;

/** Sets a new password with the token of a link. */
export function ResetPassword({ token, onDone }: ResetPasswordProps) {
  const [password, setPassword] = useState('');
  const [again, setAgain] = useState('');
  const [shown, setShown] = useState(false);
  const [done, setDone] = useState(false);
  // Set, but the name transformations of the user not turned off yet (503 OwnedNotStopped).
  const [notStopped, setNotStopped] = useState(false);
  const action = useAction();
  const mismatch = again !== '' && again !== password;

  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (password !== again) {
      return;
    }
    void action.run(async () => {
      try {
        await unwrap(api.POST('/password-reset/confirm', { body: { token, password } }));
      } catch (error) {
        // The password was set and the link used; only turning off the
        // user's name transformations is left, and is tried again.
        if (!ownedNotStopped(error)) {
          throw error;
        }
        setNotStopped(true);
      }
      setPassword('');
      setAgain('');
      setDone(true);
    });
  };

  if (done) {
    return (
      <div className="signin-form">
        <h1>Password changed</h1>
        <p className="signin-ended" role="status">
          Your password is set. Every session you had has ended; sign in with the new password.
        </p>
        {notStopped ? (
          <p className="signin-ended">
            Your name transformations could not be turned off yet; they will be retried.
          </p>
        ) : null}
        <button type="button" className="btn btn-primary btn-lg signin-submit" onClick={onDone}>
          <span className="btn-text">Sign in</span>
        </button>
      </div>
    );
  }
  return (
    <form className="signin-form" onSubmit={submit}>
      <h1>Choose a new password</h1>
      <ProblemNotice error={action.error} />
      <label className="field">
        <span>New password</span>
        <input
          className="form-control"
          name="new-password"
          type={shown ? 'text' : 'password'}
          autoComplete="new-password"
          required
          minLength={MIN_PASSWORD}
          maxLength={1024}
          value={password}
          onChange={(event) => {
            setPassword(event.target.value);
          }}
        />
      </label>
      <label className="field">
        <span>The same again</span>
        <input
          className={mismatch ? 'form-control is-invalid' : 'form-control'}
          name="new-password-again"
          type={shown ? 'text' : 'password'}
          autoComplete="new-password"
          required
          value={again}
          aria-invalid={mismatch}
          onChange={(event) => {
            setAgain(event.target.value);
          }}
        />
      </label>
      {mismatch ? <span className="invalid-feedback d-block">The two are not the same.</span> : null}
      <label className="signin-show">
        <input
          className="form-check-input"
          type="checkbox"
          checked={shown}
          onChange={(event) => {
            setShown(event.target.checked);
          }}
        />
        <span>Show what I type</span>
      </label>
      <button
        type="submit"
        className="btn btn-primary btn-lg signin-submit"
        disabled={action.busy || mismatch}
        title="Set the new password"
      >
        <span className="btn-text">Set the password</span>
      </button>
      <button type="button" className="btn btn-link signin-switch" onClick={onDone}>
        Back to sign in
      </button>
    </form>
  );
}
