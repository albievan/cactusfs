import { useCallback, useId, useState, type FormEvent, type ReactNode } from 'react';

import { api, unwrap, type BackupDestination, type BackupPlan, type BackupPlanPut, type BackupRun } from '../api/client';
import { ConfirmButton } from '../ui/ConfirmButton';
import { formatTime, joinNames, parseNames } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { LoadFailure, olderNode, refused } from '../ui/sections';

// Settings › Platform › Backups › Plans (ADR-0058, PLAN BQ.24): what is
// backed up, where to, when - with the next five runs the server reckons -
// how long backups are kept, how fast and how many at once, and the
// verification after each. Run now starts a backup by hand.

const BACKUPS_ON_AN_OLDER_NODE = olderNode('Backups are');

/** Seconds in a day: the minimum age is asked for in days. */
const DAY = 86400;

/** What the form holds; numbers as typed. */
interface Fields {
  dataDestination: string;
  configDestination: string;
  buckets: string;
  schedule: string;
  zone: string;
  enabled: boolean;
  keepLast: string;
  keepDaily: string;
  keepWeekly: string;
  keepMonthly: string;
  minAgeDays: string;
  rate: string;
  concurrency: string;
  verify: '' | 'quick' | 'full';
}

/** The form of a plan there is, or of a new one. */
function fieldsOf(p: BackupPlan | undefined): Fields {
  const r = p?.retention;
  return {
    dataDestination: p?.data_destination ?? '',
    configDestination: p?.config_destination ?? '',
    buckets: joinNames(p?.buckets ?? []),
    schedule: p?.schedule ?? '0 2 * * *',
    zone: p?.zone ?? 'UTC',
    enabled: p?.enabled ?? true,
    keepLast: String(r?.keep_last ?? 7),
    keepDaily: String(r?.keep_daily ?? 7),
    keepWeekly: String(r?.keep_weekly ?? 4),
    keepMonthly: String(r?.keep_monthly ?? 12),
    minAgeDays: String((r?.min_age_seconds ?? 0) / DAY),
    rate: String(p?.rate_mib ?? 0),
    concurrency: String(p?.concurrency ?? 4),
    verify: p?.verify ?? 'quick',
  };
}

/** A number as typed; what is not one goes to the API as it is, to be refused there. */
function numberOf(text: string): number {
  return text.trim() === '' ? 0 : Number(text);
}

/** The body of a PUT. */
function bodyOf(f: Fields): BackupPlanPut {
  const body: BackupPlanPut = {
    buckets: parseNames(f.buckets),
    zone: f.zone.trim() === '' ? 'UTC' : f.zone.trim(),
    enabled: f.enabled,
    retention: {
      keep_last: numberOf(f.keepLast),
      keep_daily: numberOf(f.keepDaily),
      keep_weekly: numberOf(f.keepWeekly),
      keep_monthly: numberOf(f.keepMonthly),
      min_age_seconds: Math.round(numberOf(f.minAgeDays) * DAY),
    },
    rate_mib: numberOf(f.rate),
    concurrency: numberOf(f.concurrency),
  };
  if (f.dataDestination !== '') {
    body.data_destination = f.dataDestination;
  }
  if (f.configDestination !== '') {
    body.config_destination = f.configDestination;
  }
  if (f.schedule.trim() !== '') {
    body.schedule = f.schedule.trim();
  }
  if (f.verify !== '') {
    body.verify = f.verify;
  }
  return body;
}

/** Which backups a plan keeps, in words. */
export function retentionOf(p: BackupPlan): string {
  const r = p.retention ?? {};
  const parts: string[] = [];
  for (const [n, words] of [
    [r.keep_last, 'last'],
    [r.keep_daily, 'daily'],
    [r.keep_weekly, 'weekly'],
    [r.keep_monthly, 'monthly'],
  ] as const) {
    if (n !== undefined && n > 0) {
      parts.push(`${String(n)} ${words}`);
    }
  }
  if (parts.length === 0) {
    return 'Every backup';
  }
  const age = r.min_age_seconds ?? 0;
  return `${parts.join(', ')}${age > 0 ? `; none younger than ${String(Math.round((age / DAY) * 10) / 10)} days` : ''}`;
}

/** What a plan backs up, in words. */
function scopeOf(p: BackupPlan): string {
  const buckets = p.buckets ?? [];
  return buckets.length === 0 ? 'Every bucket' : buckets.join(', ');
}

interface PlansProps {
  /** Told of a backup started by hand. */
  onStarted?: (run: BackupRun) => void;
}

/** The plans, Run now, and their forms. */
export function BackupPlans({ onStarted }: PlansProps) {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/backup/plans', { signal })), []);
  const loaded = useLoad(load);
  // The destinations a plan may name, for the form's choices.
  const loadDestinations = useCallback((signal: AbortSignal) => unwrap(api.GET('/backup/destinations', { signal })), []);
  const destinations = useLoad(loadDestinations).data;
  const action = useAction();
  const [editing, setEditing] = useState<string | null>(null);
  const { reload } = loaded;

  if (refused(loaded.error)) {
    return <p role="note">You may not see the backup plans.</p>;
  }
  const list = loaded.data;

  const runNow = (name: string) => {
    void action.run(
      async () => {
        const run = await unwrap(
          api.POST('/backup/plans/{name}/run', { params: { path: { name } }, headers: { 'Content-Type': 'application/json' } }),
        );
        onStarted?.(run);
      },
      { done: `Started a backup of plan ${name}`, failed: `Could not start a backup of plan ${name}` },
    );
  };

  const remove = (name: string) => {
    void action.run(
      async () => {
        await unwrap(api.DELETE('/backup/plans/{name}', { params: { path: { name } } }));
        reload();
      },
      { done: `Deleted backup plan ${name}`, failed: `Could not delete backup plan ${name}` },
    );
  };

  return (
    <section className="card card-body panel" aria-labelledby="backup-plans">
      <h2 id="backup-plans">Plans</h2>
      <p className="text-body-secondary">
        A plan backs up buckets and the deployment's configuration to its destinations, on a schedule or when it is
        started by hand. Each backup holds only what changed since the one before, and every one restores on its own.
      </p>
      <ProblemNotice error={action.error} explain={BACKUPS_ON_AN_OLDER_NODE} />
      {loaded.loading && list === undefined ? <Loading /> : null}
      {loaded.error !== null && list === undefined ? (
        <LoadFailure error={loaded.error} explain={BACKUPS_ON_AN_OLDER_NODE} onRetry={reload} what="the plans" />
      ) : null}
      {list === undefined ? null : list.length === 0 ? (
        <p>No plan yet.</p>
      ) : (
        <table className="table table-hover align-middle grid">
          <thead>
            <tr>
              <th scope="col">Name</th>
              <th scope="col">Backs up</th>
              <th scope="col">To</th>
              <th scope="col">Schedule</th>
              <th scope="col">Next runs</th>
              <th scope="col">Keeps</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {list.map((p) => (
              <tr key={p.name}>
                <td data-label="Name">{p.name}</td>
                <td data-label="Backs up">{scopeOf(p)}</td>
                <td data-label="To">
                  {p.data_destination ?? '-'} (objects), {p.config_destination ?? '-'} (configuration)
                </td>
                <td data-label="Schedule">
                  {p.schedule === undefined || p.schedule === '' ? (
                    'By hand only'
                  ) : (
                    <>
                      <code>{p.schedule}</code> in {p.zone ?? 'UTC'}
                      {p.enabled === false ? ' - paused' : ''}
                    </>
                  )}
                </td>
                <td data-label="Next runs">
                  {p.next_runs.length === 0 ? (
                    'None'
                  ) : (
                    <ol className="list-unstyled mb-0" aria-label={`Next runs of plan ${p.name}`}>
                      {p.next_runs.map((at) => (
                        <li key={at}>{formatTime(at)}</li>
                      ))}
                    </ol>
                  )}
                </td>
                <td data-label="Keeps">{retentionOf(p)}</td>
                <td data-label="Actions">
                  <span className="d-flex flex-wrap gap-2">
                    <button
                      type="button"
                      className="btn btn-outline-primary"
                      aria-label={`Run plan ${p.name} now`}
                      title="Start a backup of this plan now"
                      disabled={action.busy}
                      onClick={() => {
                        runNow(p.name);
                      }}
                    >
                      <i className="bi bi-play-fill" aria-hidden="true" /> <span className="btn-text">Run now</span>
                    </button>
                    <button
                      type="button"
                      className="btn btn-outline-secondary"
                      aria-label={`Edit plan ${p.name}`}
                      title="Change what, where, when and how long"
                      onClick={() => {
                        setEditing(p.name);
                      }}
                    >
                      <i className="bi bi-pencil" aria-hidden="true" /> <span className="btn-text">Edit</span>
                    </button>
                    <ConfirmButton
                      label="Delete"
                      question={`Delete plan ${p.name}? Its backups stay until they are deleted.`}
                      disabled={action.busy}
                      onConfirm={() => {
                        remove(p.name);
                      }}
                    />
                  </span>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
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
            <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">New plan</span>
          </button>
        </p>
      ) : (
        <PlanForm
          key={editing}
          current={list?.find((p) => p.name === editing)}
          destinations={destinations ?? []}
          onCancel={() => {
            setEditing(null);
          }}
          onSaved={() => {
            setEditing(null);
            reload();
          }}
        />
      )}
    </section>
  );
}

interface PlanFormProps {
  current: BackupPlan | undefined;
  destinations: BackupDestination[];
  onCancel: () => void;
  onSaved: () => void;
}

/** The form of a new plan, or of one there is. */
function PlanForm({ current, destinations, onCancel, onSaved }: PlanFormProps) {
  const [name, setName] = useState(current?.name ?? '');
  const [fields, setFields] = useState<Fields>(() => fieldsOf(current));
  const action = useAction();
  const set = (more: Partial<Fields>) => {
    setFields((now) => ({ ...now, ...more }));
  };
  const submit = (event: FormEvent) => {
    event.preventDefault();
    const target = name.trim();
    void action.run(
      async () => {
        await unwrap(api.PUT('/backup/plans/{name}', { params: { path: { name: target } }, body: bodyOf(fields) }));
        onSaved();
      },
      { done: `Saved backup plan ${target}`, failed: `Could not save backup plan ${target}` },
    );
  };
  const of = (purpose: BackupDestination['purpose']) => destinations.filter((d) => d.purpose === purpose);
  const number = (label: string, key: keyof Fields, min: number, max: number, step = 1) => (
    <label className="field">
      <span>{label}</span>
      <input
        className="form-control"
        name={key}
        type="number"
        min={min}
        max={max}
        step={step}
        disabled={action.busy}
        value={fields[key] as string}
        onChange={(event) => {
          set({ [key]: event.target.value });
        }}
      />
    </label>
  );
  return (
    <form className="form-grid" onSubmit={submit} autoComplete="off" aria-label={current === undefined ? 'New plan' : `Plan ${current.name}`}>
      <h3 className="field-full">{current === undefined ? 'New plan' : `Plan ${current.name}`}</h3>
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
        <span>Objects go to</span>
        <select
          className="form-select"
          name="data_destination"
          disabled={action.busy}
          value={fields.dataDestination}
          onChange={(event) => {
            set({ dataDestination: event.target.value });
          }}
        >
          <option value="">Choose a destination</option>
          {of('data').map((d) => (
            <option key={d.name} value={d.name}>
              {d.name}
            </option>
          ))}
        </select>
      </label>
      <label className="field">
        <span>Configuration goes to</span>
        <select
          className="form-select"
          name="config_destination"
          disabled={action.busy}
          value={fields.configDestination}
          onChange={(event) => {
            set({ configDestination: event.target.value });
          }}
        >
          <option value="">Choose a destination</option>
          {of('config').map((d) => (
            <option key={d.name} value={d.name}>
              {d.name}
            </option>
          ))}
        </select>
      </label>
      <Hinted className="field field-full" label="Buckets" hint="Names or patterns with *, separated by commas or lines. Empty backs up every bucket.">
        {(id, hintId) => (
          <textarea
            id={id}
            aria-describedby={hintId}
            className="form-control"
            name="buckets"
            rows={2}
            disabled={action.busy}
            value={fields.buckets}
            onChange={(event) => {
              set({ buckets: event.target.value });
            }}
          />
        )}
      </Hinted>
      <Hinted className="field" label="Schedule (cron)" hint="Five fields: minute hour day month weekday. Empty runs only by hand.">
        {(id, hintId) => (
          <input
            id={id}
            aria-describedby={hintId}
            className="form-control"
            name="schedule"
            spellCheck={false}
            disabled={action.busy}
            value={fields.schedule}
            onChange={(event) => {
              set({ schedule: event.target.value });
            }}
          />
        )}
      </Hinted>
      <Hinted className="field" label="Time zone" hint="The IANA zone the schedule and the days kept are read in, such as Europe/London.">
        {(id, hintId) => (
          <input
            id={id}
            aria-describedby={hintId}
            className="form-control"
            name="zone"
            spellCheck={false}
            disabled={action.busy}
            value={fields.zone}
            onChange={(event) => {
              set({ zone: event.target.value });
            }}
          />
        )}
      </Hinted>
      <label className="check field-full">
        <input
          className="form-check-input"
          type="checkbox"
          name="enabled"
          disabled={action.busy}
          checked={fields.enabled}
          onChange={(event) => {
            set({ enabled: event.target.checked });
          }}
        />{' '}
        The schedule starts backups
      </label>
      <p className="form-hint field-full mb-0">
        Kept: the last backups, and the newest of each of the last days, weeks and months. All 0 keeps every backup; the
        newest that succeeded is never deleted.
      </p>
      {number('Keep last', 'keepLast', 0, 10000)}
      {number('Keep daily', 'keepDaily', 0, 10000)}
      {number('Keep weekly', 'keepWeekly', 0, 10000)}
      {number('Keep monthly', 'keepMonthly', 0, 10000)}
      {number('None deleted younger than (days)', 'minAgeDays', 0, 3660, 0.5)}
      {number('Read at most (MiB/s, 0 no limit)', 'rate', 0, 10240)}
      {number('Objects at once', 'concurrency', 1, 16)}
      <label className="field">
        <span>Verify after each backup</span>
        <select
          className="form-select"
          name="verify"
          disabled={action.busy}
          value={fields.verify}
          onChange={(event) => {
            set({ verify: event.target.value as Fields['verify'] });
          }}
        >
          <option value="">No</option>
          <option value="quick">Quick: every object is there, of its size</option>
          <option value="full">Full: every object is read and decrypted</option>
        </select>
      </label>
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

interface HintedProps {
  className: string;
  label: string;
  hint: string;
  /** The field, given its id and the id of the hint under it. */
  children: (id: string, hintId: string) => ReactNode;
}

/** A labelled field with a hint under it that describes it. */
function Hinted({ className, label, hint, children }: HintedProps) {
  const id = useId();
  const hintId = useId();
  return (
    <div className={className}>
      <label className="field-label" htmlFor={id}>
        {label}
      </label>
      {children(id, hintId)}
      <p id={hintId} className="form-hint mb-0">
        {hint}
      </p>
    </div>
  );
}
