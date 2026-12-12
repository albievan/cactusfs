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
  { value: 'starttls', label: 'STARTTLS' },
  { value: 'implicit', label: 'TLS' },
  { value: 'none', label: 'None (127.0.0.1 only)' },
];

/** A mail provider the form knows the server of. */
export interface MailProvider {
  id: 'gmail' | 'outlook' | 'custom';
  label: string;
  /** The server, port and security it fills in; none for Custom. */
  server?: { host: string; port: number; tls: MailTLS };
}

/** The providers to choose from, Custom last: any other server. */
export const MAIL_PROVIDERS: MailProvider[] = [
  { id: 'gmail', label: 'Gmail', server: { host: 'smtp.gmail.com', port: 587, tls: 'starttls' } },
  { id: 'outlook', label: 'Outlook / Microsoft 365', server: { host: 'smtp.office365.com', port: 587, tls: 'starttls' } },
  { id: 'custom', label: 'Custom' },
];

/**
 * The provider a server is, by its host: nothing of the provider is
 * stored, so a saved server is shown as the provider whose server it is,
 * or as Custom.
 */
export function providerOf(host: string): MailProvider['id'] {
  const known = MAIL_PROVIDERS.find((provider) => provider.server?.host === host.trim().toLowerCase());
  return known?.id ?? 'custom';
}

/**
 * Settings > Email (PLAN Goal W, ADR-0036; laid out as Albie asked on
 * 2026-12-12): what email is used for and whether it is on, then the server
 * - a provider that fills in its host, port and security, the account, the
 * address mail is sent as - saved with one button. The password is never
 * shown, only whether there is one; whether a setting is good is the API's
 * to say. Shown to whoever may read the settings; a refusal says so.
 */
export function MailSettingsCard() {
  const loaded = useLoad(loadMailSettings);
  const current = loaded.data;
  return (
    <>
      <p className="page-trail text-body-secondary">Settings</p>
      <h1 id="mail-settings">Email</h1>
      <p className="text-body-secondary">
        CactusFS emails password-reset links to users who ask for one at sign-in. A user can reset their own password
        only while email is set up here and their account has an email address. A message is sent once, through the
        server below; the link in it is valid for a short time and only once.
      </p>
      {loaded.loading ? <Loading /> : null}
      {refused(loaded.error) ? (
        <p className="text-body-secondary">You may not read the email settings.</p>
      ) : current === undefined ? (
        <ProblemNotice error={loaded.error} />
      ) : (
        // The form begins again from what is saved, each time it changes.
        <MailForm key={current?.updated_at ?? 'none'} current={current} onChanged={loaded.reload} />
      )}
    </>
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
  // A new server begins as Gmail's, as Albie's screenshot has it (Goal AD).
  const firstServer = MAIL_PROVIDERS[0]?.server;
  const [provider, setProvider] = useState<MailProvider['id']>(current === null ? 'gmail' : providerOf(current.host));
  const [host, setHost] = useState(current?.host ?? firstServer?.host ?? '');
  const [port, setPort] = useState(String(current?.port ?? firstServer?.port ?? 587));
  const [tls, setTls] = useState<MailTLS>(current?.tls ?? firstServer?.tls ?? 'starttls');
  // Whether the deployment sends its email - password-reset links, the only
  // email it sends - through this server. Off and saved removes the settings.
  const [enabled, setEnabled] = useState(true);
  const [stateOpen, setStateOpen] = useState(false);
  const [serverOpen, setServerOpen] = useState(true);
  const [username, setUsername] = useState(current?.username ?? '');
  const [password, setPassword] = useState('');
  const [removePassword, setRemovePassword] = useState(false);
  const [from, setFrom] = useState(current?.from ?? '');
  const [consoleUrl, setConsoleUrl] = useState(current?.console_url ?? window.location.origin);
  const [caPem, setCaPem] = useState(current?.ca_pem ?? '');
  const [testTo, setTestTo] = useState('');
  const [said, setSaid] = useState('');

  const choose = (id: MailProvider['id']) => {
    setProvider(id);
    const server = MAIL_PROVIDERS.find((known) => known.id === id)?.server;
    if (server !== undefined) {
      setHost(server.host);
      setPort(String(server.port));
      setTls(server.tls);
    } else if (providerOf(host) !== 'custom') {
      // Custom is another server: the provider's host is not kept, or the
      // page would say Custom of a host it shows as the provider's.
      setHost('');
    }
  };

  // A host typed by hand that is not the provider's makes it Custom.
  const typeHost = (value: string) => {
    setHost(value);
    setProvider(providerOf(value));
  };

  const save = (event: FormEvent) => {
    event.preventDefault();
    setSaid('');
    if (!enabled) {
      void action.run(async () => {
        if (current !== null) {
          await unwrap(api.DELETE('/mail/settings'));
        }
        setSaid('Email is off: no link to reset a password is sent.');
        onChanged();
      });
      return;
    }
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

  const custom = provider === 'custom';
  return (
    <>
      <div className={current === null ? 'mail-state mail-state-off' : 'mail-state'} role="status" aria-label="Password reset">
        <strong>Password reset links:</strong>
        {current === null ? (
          <>
            <span className="badge text-bg-secondary">off</span>
            <span className="text-body-secondary">Email is not set up: no link to reset a password is sent.</span>
          </>
        ) : (
          <>
            <span className="badge text-bg-success">on</span>
            <span className="text-body-secondary">Links point to {current.console_url}.</span>
            {stateOpen ? (
              <span className="mail-state-more text-body-secondary">
                Password {current.password_set ? 'set' : 'none'}, changed {formatTime(current.updated_at)}.
              </span>
            ) : null}
          </>
        )}
        {current === null ? null : (
          <FoldChevron
            open={stateOpen}
            onToggle={() => {
              setStateOpen(!stateOpen);
            }}
            what="the details of email"
          />
        )}
      </div>
      <ProblemNotice error={action.error} />
      {said === '' ? null : (
        <p className="text-success" role="status">
          {said}
        </p>
      )}
      <section className="card card-body panel mail-server-panel" aria-label="Mail server">
        <FoldChevron
          open={serverOpen}
          onToggle={() => {
            setServerOpen(!serverOpen);
          }}
          what="the mail server"
        />
        {serverOpen ? (
          <form className="mail-server" onSubmit={save}>
            <fieldset className="mail-server-fields" disabled={!enabled}>
            <label className="field">
              <span>Provider</span>
              <select
                className="form-select"
                name="mail-provider"
                value={provider}
                onChange={(event) => {
                  choose(event.target.value as MailProvider['id']);
                }}
              >
                {MAIL_PROVIDERS.map((known) => (
                  <option key={known.id} value={known.id}>
                    {known.label}
                  </option>
                ))}
              </select>
            </label>
            <label className="field">
              <span>Host</span>
              <input
                className="form-control"
                name="mail-host"
                required
                maxLength={253}
                autoCapitalize="none"
                spellCheck={false}
                value={host}
                onChange={(event) => {
                  typeHost(event.target.value);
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
              <span>User name</span>
              <input
                className="form-control"
                name="mail-username"
                autoComplete="off"
                maxLength={256}
                autoCapitalize="none"
                spellCheck={false}
                value={username}
                onChange={(event) => {
                  setUsername(event.target.value);
                }}
              />
            </label>
            <div className="field">
              <label htmlFor="mail-password">Password</label>
              <input
                id="mail-password"
                className="form-control"
                name="mail-password"
                type="password"
                autoComplete="new-password"
                maxLength={1024}
                placeholder={current?.password_set === true ? 'set — type to replace' : ''}
                aria-describedby="mail-password-hint"
                disabled={removePassword}
                value={password}
                onChange={(event) => {
                  setPassword(event.target.value);
                }}
              />
              <p id="mail-password-hint" className="field-hint text-body-secondary">
                Encrypted and write-only. A changed host, port, security, user name or CA certificate needs it again.
              </p>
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
                  <span>Remove the password</span>
                </label>
              ) : null}
            </div>
            <label className="field field-wide">
              <span>Send as</span>
              <input
                className="form-control"
                name="mail-from"
                type="email"
                required
                maxLength={254}
                placeholder={username.includes('@') ? username : ''}
                value={from}
                onChange={(event) => {
                  setFrom(event.target.value);
                }}
              />
            </label>
            <label className="field field-wide">
              <span>Links point to (the console&apos;s address)</span>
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
            {custom || caPem !== '' ? (
              <label className="field field-full">
                <span>CA certificate of the server, PEM (optional; the system&apos;s roots otherwise)</span>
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
            ) : null}
            </fieldset>
            <div className="mail-server-actions">
              <label className="form-check form-switch mail-switch">
                <input
                  className="form-check-input"
                  type="checkbox"
                  role="switch"
                  name="mail-enabled"
                  checked={enabled}
                  onChange={(event) => {
                    setEnabled(event.target.checked);
                  }}
                />
                <span className="form-check-label">Use this server for all e-mail</span>
              </label>
              <button
                type="submit"
                className="btn btn-primary"
                disabled={action.busy}
                title={enabled ? 'Save the email settings' : 'Turn email off: the settings are removed'}
              >
                <span className="btn-text">Save</span>
              </button>
            </div>
          </form>
        ) : null}
      </section>
      {current === null ? null : (
        <section className="card card-body panel" aria-label="Test message">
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
        </section>
      )}
    </>
  );
}

interface FoldChevronProps {
  open: boolean;
  onToggle: () => void;
  /** What it folds, for its name: "the mail server". */
  what: string;
}

/** The round chevron at the top right of a panel that folds it. */
function FoldChevron({ open, onToggle, what }: FoldChevronProps) {
  return (
    <button
      type="button"
      className="btn fold-chevron"
      aria-expanded={open}
      aria-label={open ? `Fold ${what}` : `Show ${what}`}
      title={open ? `Fold ${what}` : `Show ${what}`}
      onClick={onToggle}
    >
      <i className={open ? 'bi bi-chevron-up' : 'bi bi-chevron-down'} aria-hidden="true" />
    </button>
  );
}
