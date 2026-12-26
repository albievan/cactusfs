import { useCallback, useId, useState, type FormEvent } from 'react';

import { api, ApiError, isCsrfRefusal, unwrap, type Problem } from '../api/client';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { firstOf, LoadFailure, olderNode, refused } from '../ui/sections';
import { ThrottleEntries } from './ThrottleEntries';
import { ThrottleStatusPanel } from './ThrottleStatus';
import {
  countOf,
  DEFAULT_SCOPES,
  intervalWords,
  milliOf,
  QUEUE_MODE_LABELS,
  rateText,
  SCOPE_LABELS,
  type ThrottleEntry,
  type ThrottleExplanation,
  type ThrottleLimit,
  type ThrottleQueueMode,
  type ThrottleSettings,
} from './throttleWords';

// Settings › Platform › Throttling (ADR-0059, PLAN BR.15, BR.16): how fast
// users, API keys, addresses, buckets and sub-buckets may send requests,
// whether a request held back may wait, which limits a request would meet,
// and how throttling stands on every node. Every decision - what may be
// read or changed, which values are allowed, what applies to a request - is
// the API's: the page shows what it answers and sends what is chosen.

const THROTTLING_ON_AN_OLDER_NODE = olderNode('Throttling is');

/** What is said while a member of the deployment is of a release before throttling (503). */
export const THROTTLING_BELOW_LEVEL_20 =
  'Throttling comes once every node of the deployment is of a release that has it (metadata level 20). Until then nothing is throttled, and these settings can be neither read nor changed: finish the upgrade, then come back.';

/** What is said when the settings changed since they were read (409). */
export const THROTTLING_CHANGED =
  'The throttling settings were changed since this page read them, by someone else or in another tab: nothing was saved. Reload them, then make your change again.';

/** The parts of the page. */
const TABS = [
  { id: 'settings', label: 'Settings', icon: 'bi-sliders' },
  { id: 'explain', label: 'Explain', icon: 'bi-question-circle' },
  { id: 'status', label: 'Status', icon: 'bi-speedometer' },
] as const;
type Tab = (typeof TABS)[number]['id'];

/** The Throttling page. */
export function ThrottlingScreen() {
  const [tab, setTab] = useState<Tab>('settings');
  return (
    <>
      <p className="page-trail text-body-secondary">Settings · Platform</p>
      <h1>Throttling</h1>
      <p className="text-body-secondary">
        Limits on how fast users, API keys, addresses, buckets and sub-buckets may send requests, for the whole
        deployment. A request every limit admits goes through; one a limit holds back waits in a queue when queues are
        on, and is refused otherwise - 503 SlowDown on S3, 429 on the management API - with the time to wait.
      </p>
      <div className="d-flex flex-wrap gap-2 mb-3" role="group" aria-label="Parts of the Throttling page">
        {TABS.map((t) => (
          <button
            key={t.id}
            type="button"
            className={`btn ${tab === t.id ? 'btn-primary' : 'btn-outline-secondary'}`}
            aria-pressed={tab === t.id}
            onClick={() => {
              setTab(t.id);
            }}
          >
            <i className={`bi ${t.icon}`} aria-hidden="true" /> {t.label}
          </button>
        ))}
      </div>
      {tab === 'settings' ? <ThrottlingSettings /> : null}
      {tab === 'explain' ? <ThrottleExplain /> : null}
      {tab === 'status' ? <ThrottleStatusPanel /> : null}
    </>
  );
}

/** Whether a problem is the 503 of a deployment below level 20, or of metadata that cannot be read now. */
function unavailable(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 503;
}

/** The settings as read, and the form that changes them. */
function ThrottlingSettings() {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/settings/throttling', { signal })), []);
  const loaded = useLoad(load);
  // Grows with each reload asked for after a 409, so that a fresh form is made even for the same revision.
  const [round, setRound] = useState(0);
  const reload = () => {
    setRound((n) => n + 1);
    loaded.reload();
  };
  if (loaded.data === undefined && loaded.loading) {
    return <Loading />;
  }
  if (loaded.data === undefined && refused(loaded.error)) {
    return <p className="bucket-facts-note">You may not read the throttling settings (it needs admin:GetThrottleSettings).</p>;
  }
  if (loaded.data === undefined && unavailable(loaded.error)) {
    return <p className="bucket-facts-note">{THROTTLING_BELOW_LEVEL_20}</p>;
  }
  if (loaded.data === undefined) {
    return (
      <LoadFailure
        error={loaded.error}
        explain={THROTTLING_ON_AN_OLDER_NODE}
        onRetry={loaded.reload}
        what="the throttling settings"
      />
    );
  }
  return <SettingsForm key={`${String(loaded.data.revision)}:${String(round)}`} saved={loaded.data} onReload={reload} />;
}

/** One scope's default as typed. */
interface LimitFields {
  rate: string;
  burst: string;
  queue: ThrottleQueueMode;
}

function limitFieldsOf(limit: ThrottleLimit): LimitFields {
  return {
    rate: rateText(limit.rate_milli),
    burst: limit.burst === undefined || limit.burst === 0 ? '' : String(limit.burst),
    queue: limit.queue ?? 'inherit',
  };
}

/** The default of a scope as it is sent, keeping what the form does not show. */
function limitOf(fields: LimitFields, was: ThrottleLimit, scope: string): ThrottleLimit {
  let rateMilli: number;
  try {
    rateMilli = milliOf(fields.rate);
  } catch (cause) {
    throw new Error(`${scope}: ${cause instanceof Error ? cause.message : String(cause)}`, { cause });
  }
  const limit: ThrottleLimit = { ...was, rate_milli: rateMilli, burst: countOf(fields.burst), queue: fields.queue };
  return limit;
}

type DefaultScope = (typeof DEFAULT_SCOPES)[number];

interface SettingsFormProps {
  saved: ThrottleSettings;
  onReload: () => void;
}

function SettingsForm({ saved, onReload }: SettingsFormProps) {
  const id = useId();
  const action = useAction();
  const [current, setCurrent] = useState(saved);
  const [enabled, setEnabled] = useState(saved.enabled);
  const [mode, setMode] = useState(saved.mode);
  const [defaults, setDefaults] = useState<Record<DefaultScope, LimitFields>>(() => ({
    user: limitFieldsOf(saved.defaults.user),
    access_key: limitFieldsOf(saved.defaults.access_key),
    address: limitFieldsOf(saved.defaults.address),
    bucket: limitFieldsOf(saved.defaults.bucket),
  }));
  const [queueOn, setQueueOn] = useState(saved.queue.enabled);
  const [maxWait, setMaxWait] = useState(String(saved.queue.max_wait_ms));
  const [depth, setDepth] = useState(String(saved.queue.depth));
  const [capacity, setCapacity] = useState(String(saved.queue.node_capacity));
  const [entries, setEntries] = useState<ThrottleEntry[]>(saved.entries);
  const [said, setSaid] = useState<string | null>(null);
  const [readOnly, setReadOnly] = useState(false);
  const [conflict, setConflict] = useState(false);

  const explain = firstOf(THROTTLING_ON_AN_OLDER_NODE, (problem: Problem) =>
    problem.status === 409 ? THROTTLING_CHANGED : problem.status === 503 ? THROTTLING_BELOW_LEVEL_20 : undefined,
  );

  const save = (event: FormEvent) => {
    event.preventDefault();
    let body: ThrottleSettings;
    try {
      body = {
        revision: current.revision,
        enabled,
        mode,
        defaults: {
          user: limitOf(defaults.user, current.defaults.user, SCOPE_LABELS.user),
          access_key: limitOf(defaults.access_key, current.defaults.access_key, SCOPE_LABELS.access_key),
          address: limitOf(defaults.address, current.defaults.address, SCOPE_LABELS.address),
          bucket: limitOf(defaults.bucket, current.defaults.bucket, SCOPE_LABELS.bucket),
        },
        queue: {
          enabled: queueOn,
          max_wait_ms: countOf(maxWait),
          depth: countOf(depth),
          node_capacity: countOf(capacity),
        },
        // `exists` is the API's word on what an entry names; it is not sent.
        entries: entries.map((e) => ({
          scope: e.scope,
          key: e.key,
          rate_milli: e.rate_milli,
          burst: e.burst,
          queue: e.queue,
          max_wait_ms: e.max_wait_ms,
          queue_depth: e.queue_depth,
        })),
      };
    } catch (error) {
      action.fail(error);
      return;
    }
    setSaid(null);
    void action.run(async () => {
      try {
        const answer = await unwrap(api.PUT('/settings/throttling', { body }));
        setCurrent(answer);
        setEntries(answer.entries);
        setSaid(`Saved as revision ${String(answer.revision)}. Every gateway applies it within about a second.`);
      } catch (error) {
        if (error instanceof ApiError && error.problem.status === 409) {
          setConflict(true);
        }
        if (refused(error) && !isCsrfRefusal(error)) {
          setReadOnly(true);
        }
        throw error;
      }
    });
  };

  const busy = action.busy || readOnly;
  return (
    <form className="form-grid form-grid-top" onSubmit={save} noValidate aria-label="Throttling settings">
      <p className="field field-full text-body-secondary">Revision {current.revision}</p>
      <div className="field field-full">
        <div className="form-check form-switch">
          <input
            id={`${id}-enabled`}
            className="form-check-input"
            type="checkbox"
            role="switch"
            name="enabled"
            checked={enabled}
            disabled={busy}
            onChange={(event) => {
              setEnabled(event.target.checked);
            }}
          />
          <label className="form-check-label" htmlFor={`${id}-enabled`}>
            Throttle requests
          </label>
        </div>
      </div>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-mode`}>
          How gateways share a rate
        </label>
        <select
          id={`${id}-mode`}
          className="form-select"
          name="mode"
          value={mode}
          disabled={busy}
          aria-describedby={`${id}-mode-hint`}
          onChange={(event) => {
            setMode(event.target.value as ThrottleSettings['mode']);
          }}
        >
          <option value="divided">Divided: a rate is a maximum for the whole cluster</option>
          <option value="per_node">Per node: each gateway allows the rate</option>
        </select>
        <p id={`${id}-mode-hint`} className="form-hint">
          Divided splits each rate among the gateways, so that clients spread unevenly see less than the rate.
        </p>
      </div>
      <fieldset className="field field-full" disabled={busy}>
        <legend className="field-label">Defaults - for every key no entry names</legend>
        <table className="table align-middle grid" aria-label="Defaults">
          <thead>
            <tr>
              <th scope="col">Scope</th>
              <th scope="col">Requests a second</th>
              <th scope="col">Burst</th>
              <th scope="col">When held back</th>
            </tr>
          </thead>
          <tbody>
            {DEFAULT_SCOPES.map((scope) => (
              <tr key={scope}>
                <th scope="row">{SCOPE_LABELS[scope]}</th>
                <td data-label="Requests a second">
                  <input
                    className="form-control"
                    inputMode="decimal"
                    aria-label={`Requests a second, ${SCOPE_LABELS[scope].toLowerCase()} default`}
                    value={defaults[scope].rate}
                    onChange={(event) => {
                      setDefaults((d) => ({ ...d, [scope]: { ...d[scope], rate: event.target.value } }));
                    }}
                  />
                </td>
                <td data-label="Burst">
                  <input
                    className="form-control"
                    type="number"
                    inputMode="numeric"
                    min={0}
                    step={1}
                    placeholder="From the rate"
                    aria-label={`Burst, ${SCOPE_LABELS[scope].toLowerCase()} default`}
                    value={defaults[scope].burst}
                    onChange={(event) => {
                      setDefaults((d) => ({ ...d, [scope]: { ...d[scope], burst: event.target.value } }));
                    }}
                  />
                </td>
                <td data-label="When held back">
                  <select
                    className="form-select"
                    aria-label={`When held back, ${SCOPE_LABELS[scope].toLowerCase()} default`}
                    value={defaults[scope].queue}
                    onChange={(event) => {
                      const queue = event.target.value as ThrottleQueueMode;
                      setDefaults((d) => ({ ...d, [scope]: { ...d[scope], queue } }));
                    }}
                  >
                    {(Object.keys(QUEUE_MODE_LABELS) as ThrottleQueueMode[]).map((m) => (
                      <option key={m} value={m}>
                        {QUEUE_MODE_LABELS[m]}
                      </option>
                    ))}
                  </select>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        <p className="form-hint">
          0 is no limit. With an address default, set user and API key defaults too: when a flood from many addresses
          fills a node&apos;s memory of addresses, the address default holds back only requests nobody signed.
        </p>
      </fieldset>
      <fieldset className="field field-full form-grid" disabled={busy}>
        <legend className="field-label">Queues</legend>
        <div className="field field-full">
          <div className="form-check form-switch">
            <input
              id={`${id}-queue`}
              className="form-check-input"
              type="checkbox"
              role="switch"
              name="queue_enabled"
              checked={queueOn}
              onChange={(event) => {
                setQueueOn(event.target.checked);
              }}
            />
            <label className="form-check-label" htmlFor={`${id}-queue`}>
              Let requests a limit holds back wait, in order
            </label>
          </div>
        </div>
        <NumberField id={`${id}-wait`} label="Longest wait (ms)" hint="100 to 60000." value={maxWait} onChange={setMaxWait} />
        <NumberField id={`${id}-depth`} label="Waiting per key" hint="1 to 10000." value={depth} onChange={setDepth} />
        <NumberField
          id={`${id}-capacity`}
          label="Waiting per node"
          hint="10 to 50000, all keys together."
          value={capacity}
          onChange={setCapacity}
        />
      </fieldset>
      <fieldset className="field field-full" disabled={readOnly}>
        <legend className="field-label">Entries - a limit of one key, in place of its scope&apos;s default</legend>
        <ThrottleEntries entries={entries} onChange={setEntries} disabled={busy} />
      </fieldset>
      <div className="field field-full">
        <ProblemNotice error={action.error} explain={explain} />
        {conflict ? (
          <button type="button" className="btn btn-outline-primary me-2" onClick={onReload} title="Read the settings as they are now; what was typed here is dropped">
            <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Reload the settings</span>
          </button>
        ) : null}
        {readOnly ? (
          <p className="bucket-facts-note">
            You may not change the throttling settings (it needs admin:PutThrottleSettings): they are shown, not offered for
            change.
          </p>
        ) : (
          <button type="submit" className="btn btn-primary" disabled={action.busy || conflict}>
            <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save</span>
          </button>
        )}
        {said === null ? null : (
          <p className="text-success mt-2" role="status">
            {said}
          </p>
        )}
      </div>
    </form>
  );
}

interface NumberFieldProps {
  id: string;
  label: string;
  hint: string;
  value: string;
  onChange: (value: string) => void;
}

function NumberField({ id, label, hint, value, onChange }: NumberFieldProps) {
  return (
    <div className="field">
      <label className="field-label" htmlFor={id}>
        {label}
      </label>
      <input
        id={id}
        className="form-control"
        type="number"
        inputMode="numeric"
        step={1}
        aria-describedby={`${id}-hint`}
        value={value}
        onChange={(event) => {
          onChange(event.target.value);
        }}
      />
      <p id={`${id}-hint`} className="form-hint">
        {hint}
      </p>
    </div>
  );
}

/** Which limits a request would meet, as the node that answers enforces them now. */
function ThrottleExplain() {
  const id = useId();
  const action = useAction();
  const [fields, setFields] = useState({ user: '', access_key: '', address: '', bucket: '', key: '', prefix: '' });
  const [answer, setAnswer] = useState<ThrottleExplanation | null>(null);
  const labels: Record<keyof typeof fields, string> = {
    user: 'User',
    access_key: 'API key (access key ID)',
    address: 'Address',
    bucket: 'Bucket',
    key: 'Object key',
    prefix: 'Listing prefix',
  };
  const ask = (event: FormEvent) => {
    event.preventDefault();
    const query: Record<string, string> = {};
    for (const [name, value] of Object.entries(fields)) {
      if (value.trim() !== '') {
        query[name] = value.trim();
      }
    }
    void action.run(async () => {
      setAnswer(await unwrap(api.GET('/throttling/explain', { params: { query } })));
    });
  };
  return (
    <section aria-labelledby={`${id}-heading`}>
      <h2 id={`${id}-heading`}>Explain</h2>
      <p className="text-body-secondary">Which limits a request of these would meet now, and on this node how fast each lets requests through.</p>
      <form className="form-grid" onSubmit={ask} noValidate aria-label="Explain a request">
        {(Object.keys(fields) as (keyof typeof fields)[]).map((name) => (
          <div className="field" key={name}>
            <label className="field-label" htmlFor={`${id}-${name}`}>
              {labels[name]}
            </label>
            <input
              id={`${id}-${name}`}
              className="form-control"
              name={name}
              value={fields[name]}
              onChange={(event) => {
                setFields((f) => ({ ...f, [name]: event.target.value }));
              }}
            />
          </div>
        ))}
        <div className="field field-full">
          <button type="submit" className="btn btn-primary" disabled={action.busy}>
            <i className="bi bi-question-circle" aria-hidden="true" /> <span className="btn-text">Explain</span>
          </button>
        </div>
      </form>
      <ProblemNotice error={action.error} explain={THROTTLING_ON_AN_OLDER_NODE} />
      {answer === null ? null : <Explanation answer={answer} />}
    </section>
  );
}

function Explanation({ answer }: { answer: ThrottleExplanation }) {
  return (
    <div role="status">
      <p>
        {answer.enabled ? 'Throttling is on' : 'Throttling is off: nothing below is enforced'}; mode{' '}
        {answer.mode === 'divided' ? `divided among ${String(answer.gateways)} gateways` : 'per node'}; revision{' '}
        {answer.revision}.
      </p>
      {answer.limits.length === 0 ? (
        <p>No limit applies to such a request.</p>
      ) : (
        <table className="table align-middle grid" aria-label="Limits that apply">
          <thead>
            <tr>
              <th scope="col">Scope</th>
              <th scope="col">Counted by</th>
              <th scope="col">Set by</th>
              <th scope="col">On this node</th>
              <th scope="col">When held back</th>
            </tr>
          </thead>
          <tbody>
            {answer.limits.map((limit) => (
              <tr key={`${limit.scope}:${limit.key}`}>
                <td data-label="Scope">{SCOPE_LABELS[limit.scope]}</td>
                <td data-label="Counted by">
                  <code>{limit.key}</code>
                </td>
                <td data-label="Set by">
                  {limit.entry === undefined ? 'The default' : `Entry ${limit.entry}`}
                  {limit.exists === false ? ' (names nothing now)' : ''}
                </td>
                <td data-label="On this node">
                  {intervalWords(limit.interval_us)}, bursts of {limit.burst}
                </td>
                <td data-label="When held back">
                  {limit.queue ? `Waits up to ${String(limit.max_wait_ms)} ms, ${String(limit.queue_depth)} at most` : 'Refused at once'}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}
