import { useCallback, useId, useState, type FormEvent } from 'react';

import {
  api,
  unwrap,
  type BackupDestination,
  type BackupDestinationPut,
  type BackupDestinationTestResult,
  type BackupImportResult,
} from '../api/client';
import { ConfirmButton } from '../ui/ConfirmButton';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { SecretInput } from '../ui/SecretInput';
import { firstOf, LoadFailure, olderNode, onCode, refused } from '../ui/sections';
import { classInWords } from './backupWords';

// Settings › Platform › Backups › Destinations (ADR-0058, PLAN BQ.23): the
// places backups go to, a test of each, and the recovery key of a new
// repository, shown once. What a destination may be is the API's to judge;
// the form offers the fields of the kind chosen.

const BACKUPS_ON_AN_OLDER_NODE = olderNode('Backups are');

type Kind = BackupDestination['kind'];
type Purpose = BackupDestination['purpose'];
type LockMode = NonNullable<BackupDestination['object_lock']>['mode'];

/** What the form holds; numbers as typed. */
interface Fields {
  kind: Kind;
  purpose: Purpose;
  endpoint: string;
  region: string;
  bucket: string;
  prefix: string;
  accessKeyId: string;
  lock: boolean;
  lockMode: LockMode;
  lockDays: string;
  caPem: string;
  dir: string;
}

const NEW_FIELDS: Fields = {
  kind: 's3',
  purpose: 'data',
  endpoint: '',
  region: '',
  bucket: '',
  prefix: '',
  accessKeyId: '',
  lock: false,
  lockMode: 'GOVERNANCE',
  lockDays: '30',
  caPem: '',
  dir: '',
};

/** The form's fields of a destination there is. */
function fieldsOf(d: BackupDestination): Fields {
  return {
    kind: d.kind,
    purpose: d.purpose,
    endpoint: d.endpoint ?? '',
    region: d.region ?? '',
    bucket: d.bucket ?? '',
    prefix: d.prefix ?? '',
    accessKeyId: d.access_key_id ?? '',
    lock: d.object_lock !== undefined,
    lockMode: d.object_lock?.mode ?? 'GOVERNANCE',
    lockDays: String(d.object_lock?.days ?? 30),
    caPem: d.ca_pem ?? '',
    dir: d.dir ?? '',
  };
}

/** The body of a PUT: only the fields of the kind; an empty secret keeps the one there is. */
function bodyOf(f: Fields, secret: string): BackupDestinationPut {
  if (f.kind === 'filesystem') {
    return { kind: f.kind, purpose: f.purpose, dir: f.dir.trim() };
  }
  const body: BackupDestinationPut = {
    kind: f.kind,
    purpose: f.purpose,
    endpoint: f.endpoint.trim(),
    bucket: f.bucket.trim(),
    access_key_id: f.accessKeyId.trim(),
  };
  if (f.region.trim() !== '') {
    body.region = f.region.trim();
  }
  if (f.prefix.trim() !== '') {
    body.prefix = f.prefix.trim();
  }
  if (secret !== '') {
    body.secret_key = secret;
  }
  if (f.lock) {
    body.object_lock = { mode: f.lockMode, days: Number(f.lockDays) };
  }
  if (f.caPem.trim() !== '') {
    body.ca_pem = f.caPem;
  }
  return body;
}

/** Where a destination leads, in words. */
function whereOf(d: BackupDestination): string {
  if (d.kind === 'filesystem') {
    return `Directory "${d.dir ?? ''}" of the nodes`;
  }
  const prefix = d.prefix === undefined || d.prefix === '' ? '' : `/${d.prefix}`;
  return `${d.endpoint ?? ''} - bucket ${d.bucket ?? ''}${prefix}`;
}

/** What a destination is for, in words. */
function purposeOf(p: Purpose): string {
  return p === 'data' ? 'Objects' : 'Configuration';
}

/** A destination's Object Lock, in words. */
function lockOf(d: BackupDestination): string {
  if (d.object_lock === undefined) {
    return 'None';
  }
  const mode = d.object_lock.mode === 'COMPLIANCE' ? 'Compliance' : 'Governance';
  return `${mode}, ${String(d.object_lock.days)} days`;
}

interface DestinationsProps {
  /** Told when the destinations changed, so that the plans' choices follow. */
  onChanged?: () => void;
  /**
   * Told the recovery key of a repository just made, to be shown - by the
   * page, on every part of it - until it is confirmed stored.
   */
  onRecoveryKey?: (destination: string, recoveryKey: string) => void;
}

/** The destinations, their tests and their forms. */
export function BackupDestinations({ onChanged, onRecoveryKey }: DestinationsProps) {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/backup/destinations', { signal })), []);
  const loaded = useLoad(load);
  const action = useAction();
  // The destination being edited: a name, '' for a new one, null for none.
  const [editing, setEditing] = useState<string | null>(null);
  const [connecting, setConnecting] = useState<string | null>(null);
  const [tests, setTests] = useState<Record<string, BackupDestinationTestResult>>({});
  const [imports, setImports] = useState<Record<string, BackupImportResult>>({});
  const { reload } = loaded;

  if (refused(loaded.error)) {
    return <p role="note">You may not see the backup destinations.</p>;
  }

  const list = loaded.data;
  const changed = () => {
    reload();
    onChanged?.();
  };

  const test = (name: string) => {
    void action.run(async () => {
      const result = await unwrap(
        api.POST('/backup/destinations/{name}/test', {
          params: { path: { name } },
          headers: { 'Content-Type': 'application/json' },
        }),
      );
      setTests((now) => ({ ...now, [name]: result }));
    });
  };

  // Registers the backups another deployment made in the repository, so
  // that they can be restored: what the API found is said as it answers.
  const importFrom = (name: string) => {
    void action.run(
      async () => {
        const result = await unwrap(
          api.POST('/backup/destinations/{name}/import', {
            params: { path: { name } },
            headers: { 'Content-Type': 'application/json' },
          }),
        );
        setImports((now) => ({ ...now, [name]: result }));
        onChanged?.();
      },
      { done: `Imported the backups of destination ${name}`, failed: `Could not import the backups of destination ${name}` },
    );
  };

  const remove = (name: string) => {
    void action.run(
      async () => {
        await unwrap(api.DELETE('/backup/destinations/{name}', { params: { path: { name } } }));
        changed();
      },
      { done: `Deleted backup destination ${name}`, failed: `Could not delete backup destination ${name}` },
    );
  };

  return (
    <section className="card card-body panel" aria-labelledby="backup-destinations">
      <h2 id="backup-destinations">Destinations</h2>
      <p className="text-body-secondary">
        Where backups go: an S3-compatible bucket (best with Object Lock, which keeps a backup from being deleted or
        changed), or a directory the nodes declare. Everything is encrypted before it leaves the nodes. A new repository
        has a recovery key: with it, and nothing else, its backups can be read again.
      </p>
      <ProblemNotice error={action.error} explain={firstOf(BACKUPS_ON_AN_OLDER_NODE)} />
      {loaded.loading && list === undefined ? <Loading /> : null}
      {loaded.error !== null && list === undefined ? (
        <LoadFailure error={loaded.error} explain={BACKUPS_ON_AN_OLDER_NODE} onRetry={reload} what="the destinations" />
      ) : null}
      {list === undefined ? null : list.length === 0 ? (
        <p>No destination yet.</p>
      ) : (
        <table className="table table-hover align-middle grid">
          <thead>
            <tr>
              <th scope="col">Name</th>
              <th scope="col">For</th>
              <th scope="col">Where</th>
              <th scope="col">Object Lock</th>
              <th scope="col">State</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {list.map((d) => (
              <tr key={d.name}>
                <td data-label="Name">{d.name}</td>
                <td data-label="For">{purposeOf(d.purpose)}</td>
                <td data-label="Where">{whereOf(d)}</td>
                <td data-label="Object Lock">{lockOf(d)}</td>
                <td data-label="State">
                  {d.connected ? 'Connected' : 'Not connected: give its recovery key'}
                  {d.references > 0 ? ` · used by ${String(d.references)} plan${d.references === 1 ? '' : 's'}` : ''}
                  <TestOutcome result={tests[d.name]} />
                  <ImportOutcome result={imports[d.name]} />
                </td>
                <td data-label="Actions">
                  <span className="d-flex flex-wrap gap-2">
                    <button
                      type="button"
                      className="btn btn-outline-secondary"
                      aria-label={`Test destination ${d.name}`}
                      title="Write, read and delete a small object there, from a node"
                      disabled={action.busy}
                      onClick={() => {
                        test(d.name);
                      }}
                    >
                      <i className="bi bi-plug" aria-hidden="true" /> <span className="btn-text">Test</span>
                    </button>
                    <button
                      type="button"
                      className="btn btn-outline-secondary"
                      aria-label={`Edit destination ${d.name}`}
                      title="Change where it leads or its credentials"
                      onClick={() => {
                        setEditing(d.name);
                      }}
                    >
                      <i className="bi bi-pencil" aria-hidden="true" /> <span className="btn-text">Edit</span>
                    </button>
                    {d.connected ? (
                      <button
                        type="button"
                        className="btn btn-outline-secondary"
                        aria-label={`Import the backups of destination ${d.name}`}
                        title="Register the backups found in its repository - another deployment's - so that they can be restored here"
                        disabled={action.busy}
                        onClick={() => {
                          importFrom(d.name);
                        }}
                      >
                        <i className="bi bi-box-arrow-in-down" aria-hidden="true" /> <span className="btn-text">Import</span>
                      </button>
                    ) : (
                      <button
                        type="button"
                        className="btn btn-outline-secondary"
                        aria-label={`Connect destination ${d.name}`}
                        title="Give the recovery key of the repository that is there"
                        onClick={() => {
                          setConnecting(d.name);
                        }}
                      >
                        <i className="bi bi-key" aria-hidden="true" /> <span className="btn-text">Connect</span>
                      </button>
                    )}
                    <ConfirmButton
                      label="Delete"
                      question={`Delete destination ${d.name}? The backups there stay where they are.`}
                      disabled={action.busy}
                      onConfirm={() => {
                        remove(d.name);
                      }}
                    />
                  </span>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {connecting === null ? null : (
        <ConnectForm
          name={connecting}
          onDone={(ok) => {
            setConnecting(null);
            if (ok) {
              changed();
            }
          }}
        />
      )}
      {editing === null ? (
        <p>
          <button
            type="button"
            className="btn btn-outline-primary"
            onClick={() => {
              setEditing('');
            }}
          >
            <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">New destination</span>
          </button>
        </p>
      ) : (
        <DestinationForm
          key={editing}
          current={list?.find((d) => d.name === editing)}
          onCancel={() => {
            setEditing(null);
          }}
          onSaved={(name, key) => {
            setEditing(null);
            if (key !== undefined) {
              onRecoveryKey?.(name, key);
            }
            changed();
          }}
        />
      )}
    </section>
  );
}

/** Says what an import found, in counts, and whether it stopped short. */
function ImportOutcome({ result }: { result: BackupImportResult | undefined }) {
  if (result === undefined) {
    return null;
  }
  const count = (n: number, one: string) => `${String(n)} ${one}${n === 1 ? '' : 's'}`;
  const parts = [`Imported ${count(result.imported.length, 'backup')}`];
  if (result.known_count > 0) {
    parts.push(`${count(result.known_count, 'backup')} known already`);
  }
  if (result.tombstoned_count > 0) {
    parts.push(`${count(result.tombstoned_count, 'backup')} deleted here and not taken back`);
  }
  if (result.corrupt_count > 0) {
    parts.push(`${count(result.corrupt_count, 'manifest')} that could not be read or verified`);
  }
  return (
    <div className="small" role="status">
      {parts.join('; ')}.{result.truncated ? ' The import stopped at its limit: import again to continue.' : ''}
    </div>
  );
}

/** How the last test of a destination went. */
function TestOutcome({ result }: { result: BackupDestinationTestResult | undefined }) {
  if (result === undefined) {
    return null;
  }
  const from = result.node === undefined || result.node === '' ? '' : ` (from ${result.node})`;
  if (!result.ok) {
    return (
      <span className="d-block text-danger" role="status">
        Test failed{from}: {classInWords(result.class)}
      </span>
    );
  }
  const can: string[] = [];
  if (result.capabilities.object_lock) {
    can.push('has Object Lock');
  }
  if (result.capabilities.read_only_files) {
    can.push('keeps files read-only');
  }
  return (
    <span className="d-block text-success" role="status">
      Test passed{from}
      {can.length === 0 ? '' : `: ${can.join(', ')}`}
    </span>
  );
}

interface DestinationFormProps {
  /** The destination edited; undefined for a new one. */
  current: BackupDestination | undefined;
  onCancel: () => void;
  /** Told the name, and the recovery key when a repository was made. */
  onSaved: (name: string, recoveryKey: string | undefined) => void;
}

/** The form of a new destination, or of one there is. */
function DestinationForm({ current, onCancel, onSaved }: DestinationFormProps) {
  const [name, setName] = useState(current?.name ?? '');
  const [fields, setFields] = useState<Fields>(current === undefined ? NEW_FIELDS : fieldsOf(current));
  const [secret, setSecret] = useState('');
  const action = useAction();
  const secretId = useId();
  const secretHint = useId();
  const set = (more: Partial<Fields>) => {
    setFields((now) => ({ ...now, ...more }));
  };

  const submit = (event: FormEvent) => {
    event.preventDefault();
    const target = name.trim();
    void action.run(
      async () => {
        const result = await unwrap(
          api.PUT('/backup/destinations/{name}', { params: { path: { name: target } }, body: bodyOf(fields, secret) }),
        );
        setSecret('');
        onSaved(result.destination.name, result.recovery_key);
      },
      { done: `Saved backup destination ${target}`, failed: `Could not save backup destination ${target}` },
    );
  };

  const s3 = fields.kind === 's3';
  return (
    <form className="form-grid" onSubmit={submit} autoComplete="off" aria-label={current === undefined ? 'New destination' : `Destination ${current.name}`}>
      <h3 className="field-full">{current === undefined ? 'New destination' : `Destination ${current.name}`}</h3>
      {current === undefined ? (
        <label className="field">
          <span>Name</span>
          <input
            className="form-control"
            name="name"
            required
            autoCapitalize="none"
            spellCheck={false}
            disabled={action.busy}
            value={name}
            onChange={(event) => {
              setName(event.target.value);
            }}
          />
        </label>
      ) : null}
      <label className="field">
        <span>Kind</span>
        <select
          className="form-select"
          name="kind"
          disabled={action.busy}
          value={fields.kind}
          onChange={(event) => {
            set({ kind: event.target.value as Kind });
          }}
        >
          <option value="s3">S3-compatible bucket</option>
          <option value="filesystem">Directory of the nodes</option>
        </select>
      </label>
      <label className="field">
        <span>For</span>
        <select
          className="form-select"
          name="purpose"
          disabled={action.busy}
          value={fields.purpose}
          onChange={(event) => {
            set({ purpose: event.target.value as Purpose });
          }}
        >
          <option value="data">Objects</option>
          <option value="config">Configuration</option>
        </select>
      </label>
      {s3 ? (
        <>
          <TextField label="Endpoint" name="endpoint" value={fields.endpoint} busy={action.busy} required placeholder="https://s3.example.com" onChange={(endpoint) => { set({ endpoint }); }} />
          <TextField label="Region" name="region" value={fields.region} busy={action.busy} onChange={(region) => { set({ region }); }} />
          <TextField label="Bucket" name="bucket" value={fields.bucket} busy={action.busy} required onChange={(bucket) => { set({ bucket }); }} />
          <TextField label="Prefix" name="prefix" value={fields.prefix} busy={action.busy} onChange={(prefix) => { set({ prefix }); }} />
          <TextField label="Access key ID" name="access_key_id" value={fields.accessKeyId} busy={action.busy} required onChange={(accessKeyId) => { set({ accessKeyId }); }} />
          <div className="field">
            <label className="field-label" htmlFor={secretId}>
              Secret key
            </label>
            <SecretInput id={secretId} name="secret_key" value={secret} onChange={setSecret} describedBy={secretHint} />
            <p id={secretHint} className="form-hint">
              {current?.secret_set === true
                ? 'Leave it empty to keep the one there is. It is never shown again.'
                : 'Sealed by the key service; it is never shown again.'}
            </p>
          </div>
          <label className="field field-full">
            <span>CA certificates (PEM, optional)</span>
            <textarea
              className="form-control"
              name="ca_pem"
              rows={4}
              spellCheck={false}
              placeholder="Empty: the system's certificate authorities"
              disabled={action.busy}
              value={fields.caPem}
              onChange={(event) => {
                set({ caPem: event.target.value });
              }}
            />
          </label>
          <label className="check field-full">
            <input
              className="form-check-input"
              type="checkbox"
              name="object_lock"
              disabled={action.busy}
              checked={fields.lock}
              onChange={(event) => {
                set({ lock: event.target.checked });
              }}
            />{' '}
            Keep what is written with Object Lock (the bucket must have it)
          </label>
          {fields.lock ? (
            <>
              <label className="field">
                <span>Lock mode</span>
                <select
                  className="form-select"
                  name="lock_mode"
                  disabled={action.busy}
                  value={fields.lockMode}
                  onChange={(event) => {
                    set({ lockMode: event.target.value as LockMode });
                  }}
                >
                  <option value="GOVERNANCE">Governance</option>
                  <option value="COMPLIANCE">Compliance: no one can delete it early</option>
                </select>
              </label>
              <TextField label="Lock days" name="lock_days" type="number" value={fields.lockDays} busy={action.busy} required onChange={(lockDays) => { set({ lockDays }); }} />
            </>
          ) : null}
        </>
      ) : (
        <>
          <TextField label="Directory name" name="dir" value={fields.dir} busy={action.busy} required onChange={(dir) => { set({ dir }); }} />
          <p className="form-hint field-full">
            The name a node declares with --backup-dir name=path, never a path. A directory is not safe from ransomware: an
            S3 bucket with Object Lock is.
          </p>
        </>
      )}
      <div className="form-actions d-flex flex-wrap gap-2 field-full">
        <button type="submit" className="btn btn-primary" disabled={action.busy}>
          <i className="bi bi-check-lg" aria-hidden="true" /> Save
        </button>
        <button type="button" className="btn btn-outline-secondary" onClick={onCancel}>
          <i className="bi bi-x-lg" aria-hidden="true" /> Cancel
        </button>
      </div>
      <div className="field-full">
        <ProblemNotice error={action.error} explain={BACKUPS_ON_AN_OLDER_NODE} />
      </div>
    </form>
  );
}

interface TextFieldProps {
  label: string;
  name: string;
  value: string;
  busy: boolean;
  onChange: (value: string) => void;
  required?: boolean;
  placeholder?: string;
  type?: 'text' | 'number';
}

/** A labelled text field. */
function TextField({ label, name, value, busy, onChange, required = false, placeholder, type = 'text' }: TextFieldProps) {
  return (
    <label className="field">
      <span>{label}</span>
      <input
        className="form-control"
        name={name}
        type={type}
        required={required}
        placeholder={placeholder}
        autoCapitalize="none"
        spellCheck={false}
        disabled={busy}
        value={value}
        onChange={(event) => {
          onChange(event.target.value);
        }}
      />
    </label>
  );
}

/** What the API answers a recovery key that does not open the repository. */
const WRONG_KEY = onCode('InvalidArgument', 'The recovery key does not open the repository there.');

/** Gives a destination the recovery key of the repository it leads to. */
function ConnectForm({ name, onDone }: { name: string; onDone: (ok: boolean) => void }) {
  const [key, setKey] = useState('');
  const action = useAction();
  const id = useId();
  const submit = (event: FormEvent) => {
    event.preventDefault();
    void action
      .run(
        async () => {
          await unwrap(
            api.POST('/backup/destinations/{name}/connect', { params: { path: { name } }, body: { recovery_key: key.trim() } }),
          );
        },
        { done: `Connected backup destination ${name}`, failed: `Could not connect backup destination ${name}` },
      )
      .then((ok) => {
        if (ok) {
          setKey('');
          onDone(true);
        }
      });
  };
  return (
    <form className="form-grid" onSubmit={submit} autoComplete="off" aria-label={`Connect destination ${name}`}>
      <h3 className="field-full">Connect destination {name}</h3>
      <p className="field-full">
        The destination leads to a repository this deployment did not make, or lost the record of. Its recovery key
        opens it; the key is not kept as it is typed.
      </p>
      <div className="field field-full">
        <label className="field-label" htmlFor={id}>
          Recovery key
        </label>
        <SecretInput id={id} name="recovery_key" value={key} onChange={setKey} autoComplete="off" />
      </div>
      <div className="form-actions d-flex flex-wrap gap-2 field-full">
        <button type="submit" className="btn btn-primary" disabled={action.busy || key.trim() === ''}>
          <i className="bi bi-key" aria-hidden="true" /> Connect
        </button>
        <button
          type="button"
          className="btn btn-outline-secondary"
          onClick={() => {
            onDone(false);
          }}
        >
          <i className="bi bi-x-lg" aria-hidden="true" /> Cancel
        </button>
      </div>
      <div className="field-full">
        <ProblemNotice error={action.error} explain={firstOf(WRONG_KEY, BACKUPS_ON_AN_OLDER_NODE)} />
      </div>
    </form>
  );
}

interface RecoveryKeyProps {
  destination: string;
  recoveryKey: string;
  /** Told once the key is confirmed stored: it is then forgotten. */
  onDone: () => void;
}

/**
 * The recovery key of a repository just made: shown this once, to be
 * copied or downloaded, and hidden only once the user says it is stored
 * somewhere other than the deployment. It is held in this component alone
 * and goes with it.
 */
export function RecoveryKey({ destination, recoveryKey, onDone }: RecoveryKeyProps) {
  const [stored, setStored] = useState(false);
  const [said, setSaid] = useState('');
  const copy = () => {
    navigator.clipboard.writeText(recoveryKey).then(
      () => {
        setSaid('Copied.');
      },
      () => {
        setSaid('Could not copy: select the key and copy it.');
      },
    );
  };
  const download = () => {
    // A link of its own, never in the page: clicked once, its address
    // given up as soon as the click is done with.
    const url = URL.createObjectURL(new Blob([`${recoveryKey}\n`], { type: 'text/plain' }));
    const a = document.createElement('a');
    a.href = url;
    a.download = `cactusfs-recovery-key-${destination}.txt`;
    a.click();
    // Given up once the click has been dealt with: a browser may read the
    // address after click returns.
    setTimeout(() => {
      URL.revokeObjectURL(url);
    }, 0);
    setSaid('Downloaded.');
  };
  return (
    <div className="alert alert-success notice" role="region" aria-label={`Recovery key of destination ${destination}`}>
      <p className="notice-title">
        Store the recovery key of destination {destination} now. It is shown this once and cannot be had again.
      </p>
      <p>
        Keep it somewhere other than this deployment - a password manager, a safe. Without it the backups there cannot
        be read once the deployment is lost; with it, anyone who reaches them can.
      </p>
      <dl className="facts">
        <dt>Recovery key</dt>
        <dd>
          <code>{recoveryKey}</code>
        </dd>
      </dl>
      <div className="d-flex flex-wrap gap-2 align-items-center">
        <button type="button" className="btn btn-outline-secondary" onClick={copy} title="Copy the recovery key to the clipboard">
          <i className="bi bi-clipboard" aria-hidden="true" /> Copy
        </button>
        <button type="button" className="btn btn-outline-secondary" onClick={download} title="Save the recovery key as a text file">
          <i className="bi bi-download" aria-hidden="true" /> Download
        </button>
        <span role="status">{said}</span>
      </div>
      <label className="check mt-2">
        <input
          className="form-check-input"
          type="checkbox"
          checked={stored}
          onChange={(event) => {
            setStored(event.target.checked);
          }}
        />{' '}
        I have stored the recovery key somewhere other than this deployment
      </label>
      <p className="mt-2 mb-0">
        <button type="button" className="btn btn-primary" disabled={!stored} onClick={onDone} title="Hide the recovery key: it cannot be shown again">
          <i className="bi bi-check-lg" aria-hidden="true" /> Done
        </button>
      </p>
    </div>
  );
}

