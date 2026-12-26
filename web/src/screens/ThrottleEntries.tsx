import { useCallback, useId, useState } from 'react';

import { api, unwrap } from '../api/client';
import { useLoad } from '../ui/hooks';
import { SubBucketTree } from '../ui/SubBucketTree';
import {
  ENTRY_SCOPES,
  existsWords,
  limitWords,
  milliOf,
  QUEUE_MODE_LABELS,
  SCOPE_LABELS,
  subBucketKey,
  type ThrottleEntry,
  type ThrottleQueueMode,
  type ThrottleScope,
} from './throttleWords';

// The entries of Settings › Platform › Throttling (ADR-0059, PLAN BR.15):
// a limit of one user, API key, network, bucket or sub-bucket, in place of
// its scope's default. The keys are offered from what the node lists - its
// users, API keys and buckets, and a bucket's sub-buckets in a tree - and
// may be typed: an entry may name what is not there yet. The API judges
// every entry when the settings are saved.

/** The names every deployment has for the user scope besides its users. */
const SPECIAL_USERS = ['*root', '*anonymous'];

/** What the key of each scope is, said under the field. */
const KEY_HINTS: Record<ThrottleScope, string> = {
  user: "A user's name, *root for the root credential or *anonymous for requests nobody signed.",
  access_key: 'An access key ID.',
  address:
    'A network, written from its first address: 203.0.113.0/24, or 2001:db8::/48 (IPv6 at most /64). Each address in it has a limit of its own.',
  bucket: 'A bucket.',
  sub_bucket: 'A sub-bucket, chosen in its bucket.',
};

/** The names the node lists for a scope, to offer: none for an address, or when they cannot be read. */
async function suggestionsOf(scope: ThrottleScope, signal: AbortSignal): Promise<string[]> {
  switch (scope) {
    case 'user':
      return [...SPECIAL_USERS, ...(await unwrap(api.GET('/users', { signal }))).map((user) => user.name)];
    case 'access_key':
      return (await unwrap(api.GET('/keys', { signal }))).map((key) => key.access_key_id);
    case 'bucket':
    case 'sub_bucket':
      return (await unwrap(api.GET('/buckets', { signal }))).map((bucket) => bucket.name);
    case 'address':
      return [];
  }
}

interface ThrottleEntriesProps {
  entries: ThrottleEntry[];
  onChange: (entries: ThrottleEntry[]) => void;
  disabled?: boolean;
}

/** The entries of the throttle document, and the form that adds one. */
export function ThrottleEntries({ entries, onChange, disabled = false }: ThrottleEntriesProps) {
  return (
    <>
      {entries.length === 0 ? (
        <p>No entries: every key has its scope&apos;s default.</p>
      ) : (
        <table className="table table-hover align-middle grid" aria-label="Entries">
          <thead>
            <tr>
              <th scope="col">Scope</th>
              <th scope="col">Key</th>
              <th scope="col">Limit</th>
              <th scope="col">Queue</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {entries.map((entry, index) => {
              const missing = existsWords(entry);
              return (
                <tr key={`${entry.scope}:${entry.key}`}>
                  <td data-label="Scope">{SCOPE_LABELS[entry.scope]}</td>
                  <td data-label="Key">
                    <code>{entry.key}</code>
                    {missing === undefined ? null : (
                      <span className="badge text-bg-warning ms-2" title="It is kept, and limits nobody until it exists">
                        {missing}
                      </span>
                    )}
                  </td>
                  <td data-label="Limit">{entry.rate_milli === 0 ? 'Exempt' : limitWords(entry)}</td>
                  <td data-label="Queue">{QUEUE_MODE_LABELS[entry.queue ?? 'inherit']}</td>
                  <td data-label="Actions">
                    <button
                      type="button"
                      className="btn btn-outline-danger btn-sm"
                      aria-label={`Remove the entry of ${SCOPE_LABELS[entry.scope].toLowerCase()} ${entry.key}`}
                      title="Remove this entry; the key has its scope's default again once saved"
                      disabled={disabled}
                      onClick={() => {
                        onChange(entries.filter((_, at) => at !== index));
                      }}
                    >
                      <i className="bi bi-trash" aria-hidden="true" /> <span className="btn-text">Remove</span>
                    </button>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      <NewEntry entries={entries} onChange={onChange} disabled={disabled} />
    </>
  );
}

/** The form that adds an entry, or replaces the one of the same scope and key. */
function NewEntry({ entries, onChange, disabled = false }: ThrottleEntriesProps) {
  const id = useId();
  const [scope, setScope] = useState<ThrottleScope>('user');
  const [key, setKey] = useState('');
  const [bucket, setBucket] = useState('');
  const [rate, setRate] = useState('1');
  const [burst, setBurst] = useState('');
  const [queue, setQueue] = useState<ThrottleQueueMode>('inherit');
  const [error, setError] = useState<string | null>(null);
  const load = useCallback((signal: AbortSignal) => suggestionsOf(scope, signal), [scope]);
  const suggestions = useLoad(load);
  const offered = suggestions.data ?? [];

  const add = () => {
    const chosen = key.trim();
    if (chosen === '') {
      setError(`Choose or type the ${SCOPE_LABELS[scope].toLowerCase()} the entry limits.`);
      return;
    }
    let rateMilli: number;
    try {
      rateMilli = milliOf(rate);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
      return;
    }
    const entry: ThrottleEntry = { scope, key: chosen, rate_milli: rateMilli };
    if (burst.trim() !== '') {
      entry.burst = Number(burst);
    }
    if (queue !== 'inherit') {
      entry.queue = queue;
    }
    setError(null);
    onChange([...entries.filter((e) => !(e.scope === scope && e.key === chosen)), entry]);
    setKey('');
  };

  return (
    <fieldset className="form-grid" aria-label="New entry" disabled={disabled}>
      <legend className="field-label">Add an entry</legend>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-scope`}>
          Scope
        </label>
        <select
          id={`${id}-scope`}
          className="form-select"
          name="entry_scope"
          value={scope}
          onChange={(event) => {
            setScope(event.target.value as ThrottleScope);
            setKey('');
            setBucket('');
          }}
        >
          {ENTRY_SCOPES.map((s) => (
            <option key={s} value={s}>
              {SCOPE_LABELS[s]}
            </option>
          ))}
        </select>
      </div>
      {scope === 'sub_bucket' ? (
        <div className="field field-full">
          <label className="field-label" htmlFor={`${id}-bucket`}>
            Bucket
          </label>
          <select
            id={`${id}-bucket`}
            className="form-select"
            name="entry_bucket"
            value={bucket}
            onChange={(event) => {
              setBucket(event.target.value);
              setKey('');
            }}
          >
            <option value="">Choose a bucket</option>
            {offered.map((name) => (
              <option key={name} value={name}>
                {name}
              </option>
            ))}
          </select>
          {bucket === '' ? null : (
            <SubBucketTree
              bucket={bucket}
              value={key.startsWith(`${bucket}/`) ? key.slice(bucket.length + 1) : ''}
              label={`The sub-bucket of bucket ${bucket} the entry limits`}
              crumbsLabel="The sub-bucket the entry limits"
              onChange={(path) => {
                setKey(subBucketKey(bucket, path));
              }}
            />
          )}
          <p className="form-hint">{key === '' ? KEY_HINTS.sub_bucket : `Chosen: ${key}`}</p>
        </div>
      ) : (
        <div className="field">
          <label className="field-label" htmlFor={`${id}-key`}>
            {SCOPE_LABELS[scope]}
          </label>
          <input
            id={`${id}-key`}
            className="form-control"
            name="entry_key"
            list={offered.length === 0 ? undefined : `${id}-offered`}
            aria-describedby={`${id}-key-hint`}
            value={key}
            onChange={(event) => {
              setKey(event.target.value);
            }}
          />
          {offered.length === 0 ? null : (
            <datalist id={`${id}-offered`}>
              {offered.map((name) => (
                <option key={name} value={name} />
              ))}
            </datalist>
          )}
          <p id={`${id}-key-hint`} className="form-hint">
            {KEY_HINTS[scope]}
          </p>
        </div>
      )}
      <div className="field">
        <label className="field-label" htmlFor={`${id}-rate`}>
          Requests a second
        </label>
        <input
          id={`${id}-rate`}
          className="form-control"
          name="entry_rate"
          inputMode="decimal"
          aria-describedby={`${id}-rate-hint`}
          value={rate}
          onChange={(event) => {
            setRate(event.target.value);
          }}
        />
        <p id={`${id}-rate-hint`} className="form-hint">
          0 exempts the key from its scope&apos;s default.
        </p>
      </div>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-burst`}>
          Burst
        </label>
        <input
          id={`${id}-burst`}
          className="form-control"
          name="entry_burst"
          type="number"
          inputMode="numeric"
          min={0}
          step={1}
          placeholder="From the rate"
          value={burst}
          onChange={(event) => {
            setBurst(event.target.value);
          }}
        />
      </div>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-queue`}>
          When held back
        </label>
        <select
          id={`${id}-queue`}
          className="form-select"
          name="entry_queue"
          value={queue}
          onChange={(event) => {
            setQueue(event.target.value as ThrottleQueueMode);
          }}
        >
          {(Object.keys(QUEUE_MODE_LABELS) as ThrottleQueueMode[]).map((mode) => (
            <option key={mode} value={mode}>
              {QUEUE_MODE_LABELS[mode]}
            </option>
          ))}
        </select>
      </div>
      <div className="field field-full">
        <button type="button" className="btn btn-outline-primary" onClick={add} title="Add the entry; it applies once the settings are saved">
          <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Add entry</span>
        </button>
        {error === null ? null : (
          <p className="text-danger mt-2" role="alert">
            {error}
          </p>
        )}
      </div>
    </fieldset>
  );
}
