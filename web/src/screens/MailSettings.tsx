import { useState, type FormEvent } from 'react';

import { api, ApiError, unwrap } from '../api/client';
import type { components } from '../api/schema';
import { formatTime } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { refused } from '../ui/sections';

type MailSettings = components['schemas']['MailSettings'];
type MailTLS = components['schemas']['MailTLS'];

/** The settings, or null when the deployment has none. */
async function loadMailSettings(signal: AbortSignal): Promise<MailSettings | null> {
  try {
    return await unwrap(api.GET('/mail/settings', { signal }));
  } catch (error) {
    if (error instanceof ApiError && error.problem.status === 404 && error.problem.code === 'NoSuchEntity') {
      return null;
    }
    throw error;
  }
}

const TLS_CHOICES: { value: MailTLS; label: string }[] = [
  { value: 'starttls', label: 'STARTTLS (usually port 587)' },
  { value: 'implicit', label: 'TLS from the start (usually port 465)' },
  { value: 'none', label: 'None - only to a relay on this machine (127.0.0.1)' },
];

/**
 * How the deployment sends email (PLAN Goal W, ADR-0036): the relay links to
 * reset passwords go through, a test message, and turning email off. The
 * relay's password is never shown - only whether there is one. Whether a
 * setting is good is the API's to say. Shown to whoever may read the
 * settings; a refusal hides it.
 */
export function MailSettingsCard() {
  const loaded = useLoad(loadMailSettings);
  if (refused(loaded.error)) {
    return null;
  }
  const current = loaded.data;
  return (
    <section className="card card-body panel" aria-labelledby="mail-settings">
      <h2 id="mail-settings">Email</h2>
      <p className="text-body-secondary">
        The mail relay that links to reset passwords are sent through. Users can reset their own password only
        when this is set and they have an email address.
      </p>
      {loaded.loading ? <Loading /> : null}
      {current === undefined ? (
        <ProblemNotice error={loaded.error} />
      ) : (
        // The form begins again from what is saved, each time it changes.
        <MailForm key={current?.updated_at ?? 'none'} current={current} onChanged={loaded.reload} />
      )}
    </section>
  );
}

interface MailFormProps {
  /** The settings saved, or null when there are none. */
  current: MailSettings | null;
  /** Called when the settings were saved or removed. */
  onChanged: () => void;
}

function MailForm({ current, onChanged }: MailFormProps) {
  const action = useAction();
  const [host, setHost] = useState(current?.host ?? '');
  const [port, setPort] = useState(String(current?.port ?? 587));
  const [tls, setTls] = useState<MailTLS>(current?.tls ?? 'starttls');
  const [username, setUsername] = useState(current?.username ?? '');
  const [password, setPassword] = useState('');
  const [removePassword, setRemovePassword] = useState(false);
  const [from, setFrom] = useState(current?.from ?? '');
  const [consoleUrl, setConsoleUrl] = useState(current?.console_url ?? window.location.origin);
  const [caPem, setCaPem] = useState(current?.ca_pem ?? '');
  const [testTo, setTestTo] = useState('');
  const [said, setSaid] = useState('');

  const save = (event: FormEvent) => {
    event.preventDefault();
    setSaid('');
    void action.run(async () => {
      await unwrap(
        api.PUT('/mail/settings', {
          body: {
            host: host.trim(),
            port: Number(port),
            tls,
            username: username.trim() === '' ? undefined : username.trim(),
            // Empty keeps the password there is, unless it is to be removed.
            password: removePassword ? '' : password === '' ? undefined : password,
            from: from.trim(),
            console_url: consoleUrl.trim(),
            ca_pem: caPem.trim() === '' ? undefined : caPem,
          },
        }),
      );
      setPassword('');
      setRemovePassword(false);
      setSaid('Saved.');
      onChanged();
    });
  };

  const sendTest = () => {
    setSaid('');
    void action.run(async () => {
      await unwrap(api.POST('/mail/settings/test', { body: { to: testTo.trim() } }));
      setSaid(`A test message went to ${testTo.trim()}.`);
    });
  };

  const turnOff = () => {
    setSaid('');
    void action.run(async () => {
      await unwrap(api.DELETE('/mail/settings'));
      onChanged();
    });
  };

  return (
    <>
      <ProblemNotice error={action.error} />
      {said === '' ? null : (
        <p className="text-success" role="status">
          {said}
        </p>
      )}
      {current === null ? (
        <p>Email is not set up: no link to reset a password is sent.</p>
      ) : (
        <p className="text-body-secondary">
          Relay password: {current.password_set ? 'set' : 'none'} · changed {formatTime(current.updated_at)}
        </p>
      )}
      <form className="form-grid" onSubmit={save}>
        <label className="field">
          <span>Relay host</span>
          <input
            className="form-control"
            name="mail-host"
            required
            maxLength={253}
            autoCapitalize="none"
            spellCheck={false}
            value={host}
            onChange={(event) => {
              setHost(event.target.value);
            }}
          />
        </label>
        <label className="field">
          <span>Port</span>
          <input
            className="form-control"
            name="mail-port"
            type="number"
            required
            min={1}
            max={65535}
            value={port}
            onChange={(event) => {
              setPort(event.target.value);
            }}
          />
        </label>
        <label className="field">
          <span>Security</span>
          <select
            className="form-select"
            name="mail-tls"
            value={tls}
            onChange={(event) => {
              setTls(event.target.value as MailTLS);
            }}
          >
            {TLS_CHOICES.map((choice) => (
              <option key={choice.value} value={choice.value}>
                {choice.label}
              </option>
            ))}
          </select>
        </label>
        <label className="field">
          <span>User name (optional)</span>
          <input
            className="form-control"
            name="mail-username"
            autoComplete="off"
            maxLength={256}
            autoCapitalize="none"
            value={username}
            onChange={(event) => {
              setUsername(event.target.value);
            }}
          />
        </label>
        <label className="field">
          <span>Password {current?.password_set === true ? '(leave empty to keep the one there is)' : '(optional)'}</span>
          <input
            className="form-control"
            name="mail-password"
            type="password"
            autoComplete="new-password"
            maxLength={1024}
            disabled={removePassword}
            value={password}
            onChange={(event) => {
              setPassword(event.target.value);
            }}
          />
        </label>
        {current?.password_set === true ? (
          <label className="check">
            <input
              className="form-check-input"
              type="checkbox"
              name="mail-remove-password"
              checked={removePassword}
              onChange={(event) => {
                setRemovePassword(event.target.checked);
              }}
            />
            <span>Remove the relay password</span>
          </label>
        ) : null}
        <label className="field">
          <span>From address</span>
          <input
            className="form-control"
            name="mail-from"
            type="email"
            required
            maxLength={254}
            value={from}
            onChange={(event) => {
              setFrom(event.target.value);
            }}
          />
        </label>
        <label className="field">
          <span>Console address (the base of every link)</span>
          <input
            className="form-control"
            name="mail-console-url"
            type="url"
            required
            maxLength={2048}
            value={consoleUrl}
            onChange={(event) => {
              setConsoleUrl(event.target.value);
            }}
          />
        </label>
        <label className="field">
          <span>CA certificate of the relay, PEM (optional; the system&apos;s roots otherwise)</span>
          <textarea
            className="form-control font-monospace"
            name="mail-ca"
            rows={3}
            maxLength={65536}
            spellCheck={false}
            value={caPem}
            onChange={(event) => {
              setCaPem(event.target.value);
            }}
          />
        </label>
        <div className="form-actions d-flex flex-wrap gap-2">
          <button type="submit" className="btn btn-primary" disabled={action.busy} title="Save the email settings">
            <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save</span>
          </button>
          {current === null ? null : (
            <button
              type="button"
              className="btn btn-outline-danger"
              disabled={action.busy}
              onClick={turnOff}
              title="Remove the settings: no email is sent"
            >
              <i className="bi bi-envelope-slash" aria-hidden="true" /> <span className="btn-text">Turn email off</span>
            </button>
          )}
        </div>
      </form>
      {current === null ? null : (
        <div className="form-grid">
          <label className="field">
            <span>Send a test message to</span>
            <input
              className="form-control"
              name="mail-test-to"
              type="email"
              maxLength={254}
              value={testTo}
              onChange={(event) => {
                setTestTo(event.target.value);
              }}
            />
          </label>
          <div className="form-actions">
            <button
              type="button"
              className="btn btn-outline-primary"
              disabled={action.busy || testTo.trim() === ''}
              onClick={sendTest}
              title="Send a test message with the saved settings"
            >
              <i className="bi bi-send" aria-hidden="true" /> <span className="btn-text">Send test</span>
            </button>
          </div>
        </div>
      )}
    </>
  );
}
