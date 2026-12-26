import { useCallback, useEffect, useRef, useState, type FormEvent } from 'react';

import { api, unwrap, type BackupRun } from '../api/client';
import { routeHref } from '../router';
import { formatTime } from '../ui/format';
import { useAction, useLoad, usePolling } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { firstOf, LoadFailure, olderNode, onCode, refused } from '../ui/sections';
import {
  backupResource,
  classInWords,
  isLive,
  newestFirst,
  RUN_PHASES,
  RUN_STATES,
  runAmounts,
  stateOf,
  triggerOf,
} from './backupWords';

// Settings › Platform › Backups › History (ADR-0058, PLAN BQ.25): every
// backup, live while one runs, failures in words; Cancel, Verify, Restore
// and - with the password of the session - Delete. Each points at its
// records in the audit log, and a running one at Activities.

const BACKUPS_ON_AN_OLDER_NODE = olderNode('Backups are');

/** How often the list is asked for while a backup runs, and while none does. */
export const BACKUPS_LIVE_MS = 2000;
export const BACKUPS_IDLE_MS = 15000;

/** What the API answers a delete whose password it did not accept. */
const WRONG_PASSWORD = onCode('AccessDenied', 'The password is wrong, or you may not delete backups. Nothing was deleted.');
/** What it answers a delete of a backup that is read, or kept by its lock. */
const IN_USE = onCode('Conflict', 'The backup is being read by a restore or a verification, or its Object Lock still keeps it.');

interface HistoryProps {
  /** Whether the session was signed in to with a password: only such a session can delete a backup. */
  passwordSession: boolean;
  /** Told to restore from a backup. */
  onRestore: (run: BackupRun) => void;
  /** Grows when a backup was started elsewhere on the page: the list is asked for again. */
  round?: number;
}

/** The backups, newest first. */
export function BackupHistory({ passwordSession, onRestore, round = 0 }: HistoryProps) {
  const [plan, setPlan] = useState('');
  const [state, setState] = useState<'' | BackupRun['state']>('');
  const load = useCallback(
    (signal: AbortSignal) =>
      unwrap(
        api.GET('/backups', {
          params: { query: { ...(plan === '' ? {} : { plan }), ...(state === '' ? {} : { state }) } },
          signal,
        }),
      ),
    [plan, state],
  );
  const loaded = useLoad(load);
  const action = useAction();
  const [deleting, setDeleting] = useState<BackupRun | null>(null);
  const { reload } = loaded;
  const runs = loaded.data;
  const live = runs?.some(isLive) ?? false;

  // A backup started elsewhere on the page: asked for again at once.
  useEffect(() => {
    if (round > 0) {
      reload();
    }
  }, [round, reload]);

  // Asked again while the page is shown; not once the server refused.
  const forbidden = refused(loaded.error);
  usePolling(reload, live ? BACKUPS_LIVE_MS : BACKUPS_IDLE_MS, !forbidden);

  if (forbidden) {
    return <p role="note">You may not see the backups.</p>;
  }

  // By the moment each backup is of - its cut - so that imported backups,
  // registered all at once, sit where they were made; a backup not yet cut
  // by when it was started.
  const newest =
    runs === undefined
      ? []
      : [...runs].sort((a, b) => newestFirst(a.cut_time ?? a.created_at, b.cut_time ?? b.created_at));
  const plans = [...new Set((runs ?? []).map((r) => r.plan ?? '').filter((p) => p !== ''))].sort();

  const cancel = (run: BackupRun) => {
    void action.run(
      async () => {
        await unwrap(
          api.POST('/backups/{id}/cancel', { params: { path: { id: run.id } }, headers: { 'Content-Type': 'application/json' } }),
        );
        reload();
      },
      { done: `Stopping the backup of plan ${run.plan ?? ''}`, failed: `Could not stop the backup of plan ${run.plan ?? ''}` },
    );
  };
  const verify = (run: BackupRun, mode: 'quick' | 'full') => {
    void action.run(
      async () => {
        await unwrap(api.POST('/backups/{id}/verify', { params: { path: { id: run.id } }, body: { mode } }));
        reload();
      },
      {
        done: `Verified the backup of plan ${run.plan ?? ''}`,
        failed: `Could not verify the backup of plan ${run.plan ?? ''}`,
      },
    );
  };

  return (
    <section className="card card-body panel" aria-labelledby="backup-history">
      <h2 id="backup-history">Backups</h2>
      <div className="d-flex flex-wrap gap-2 align-items-end mb-2">
        <label className="field">
          <span>Plan</span>
          <select
            className="form-select"
            name="plan"
            value={plan}
            onChange={(event) => {
              setPlan(event.target.value);
            }}
          >
            <option value="">Every plan</option>
            {(plan === '' || plans.includes(plan) ? plans : [...plans, plan]).map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
        </label>
        <label className="field">
          <span>State</span>
          <select
            className="form-select"
            name="state"
            value={state}
            onChange={(event) => {
              setState(event.target.value as '' | BackupRun['state']);
            }}
          >
            <option value="">Every state</option>
            {(Object.keys(RUN_STATES) as BackupRun['state'][]).map((s) => (
              <option key={s} value={s}>
                {RUN_STATES[s].label}
              </option>
            ))}
          </select>
        </label>
        <button type="button" className="btn btn-outline-secondary" onClick={reload} title="Ask for the backups again now">
          <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Reload</span>
        </button>
      </div>
      <ProblemNotice error={action.error} explain={BACKUPS_ON_AN_OLDER_NODE} />
      {loaded.loading && runs === undefined ? <Loading /> : null}
      {loaded.error !== null && runs === undefined ? (
        <LoadFailure error={loaded.error} explain={BACKUPS_ON_AN_OLDER_NODE} onRetry={reload} what="the backups" />
      ) : null}
      {runs === undefined ? null : newest.length === 0 ? (
        <p>No backup yet.</p>
      ) : (
        <table className="table table-hover align-middle grid">
          <thead>
            <tr>
              <th scope="col">Started</th>
              <th scope="col">Plan</th>
              <th scope="col">State</th>
              <th scope="col">Point in time</th>
              <th scope="col">Holds</th>
              <th scope="col">Verified</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {newest.map((run) => (
              <RunRow
                key={run.id}
                run={run}
                busy={action.busy}
                passwordSession={passwordSession}
                onCancel={cancel}
                onVerify={verify}
                onRestore={onRestore}
                onDelete={setDeleting}
              />
            ))}
          </tbody>
        </table>
      )}
      {!passwordSession && newest.some((r) => r.state === 'succeeded') ? (
        <p className="text-body-secondary" role="note">
          Deleting a backup needs a console session signed in with a password: an API key cannot.
        </p>
      ) : null}
      {deleting === null ? null : (
        <DeleteBackup
          run={deleting}
          onDone={(deleted) => {
            setDeleting(null);
            if (deleted) {
              reload();
            }
          }}
        />
      )}
    </section>
  );
}

interface RunRowProps {
  run: BackupRun;
  busy: boolean;
  passwordSession: boolean;
  onCancel: (run: BackupRun) => void;
  onVerify: (run: BackupRun, mode: 'quick' | 'full') => void;
  onRestore: (run: BackupRun) => void;
  onDelete: (run: BackupRun) => void;
}

/** One backup. */
function RunRow({ run, busy, passwordSession, onCancel, onVerify, onRestore, onDelete }: RunRowProps) {
  const state = stateOf(RUN_STATES, run.state);
  const what = `backup of plan ${run.plan ?? ''} started ${formatTime(run.created_at)}`;
  return (
    <tr>
      <td data-label="Started">
        {formatTime(run.started_at ?? run.created_at)}
        <span className="d-block text-body-secondary">{triggerOf(run)}</span>
      </td>
      <td data-label="Plan">{run.plan ?? '-'}</td>
      <td data-label="State">
        <span className={`badge ${state.badge}`}>{run.cancel_requested && isLive(run) ? 'Stopping' : state.label}</span>
        {run.state === 'running' && run.phase !== undefined ? (
          <span className="d-block text-body-secondary">{RUN_PHASES[run.phase] ?? run.phase}</span>
        ) : null}
        {run.class === undefined ? null : <span className="d-block text-danger">{classInWords(run.class)}</span>}
        {run.cancelled_by === undefined ? null : <span className="d-block text-body-secondary">Stopped by {run.cancelled_by}</span>}
      </td>
      <td data-label="Point in time">{run.cut_time === undefined ? '-' : formatTime(run.cut_time)}</td>
      <td data-label="Holds">{runAmounts(run)}</td>
      <td data-label="Verified">
        {run.verified_at === undefined ? (
          'Not yet'
        ) : (
          <>
            {run.verified_mode === 'full' ? 'Full' : 'Quick'}, {formatTime(run.verified_at)}
            <span className={`d-block ${run.verify_class === undefined ? 'text-success' : 'text-danger'}`}>
              {run.verify_class === undefined ? 'Passed' : `Failed: ${classInWords(run.verify_class)}`}
            </span>
          </>
        )}
      </td>
      <td data-label="Actions">
        <span className="d-flex flex-wrap gap-2">
          {isLive(run) ? (
            <>
              <button
                type="button"
                className="btn btn-outline-danger"
                aria-label={`Stop the ${what}`}
                title="Stop this backup: what it wrote is swept later"
                disabled={busy || run.cancel_requested}
                onClick={() => {
                  onCancel(run);
                }}
              >
                <i className="bi bi-stop-circle" aria-hidden="true" /> <span className="btn-text">Cancel</span>
              </button>
              <a
                className="btn btn-outline-secondary"
                href={routeHref(['settings', 'activities'])}
                aria-label={`The nodes' work on the ${what}, in Activities`}
                title="See the nodes' part of this backup in Activities"
              >
                <i className="bi bi-activity" aria-hidden="true" /> <span className="btn-text">Activities</span>
              </a>
            </>
          ) : null}
          {run.state === 'succeeded' ? (
            <>
              <button
                type="button"
                className="btn btn-outline-secondary"
                aria-label={`Verify the ${what}`}
                title="Check that every object of it is there, of its size"
                disabled={busy}
                onClick={() => {
                  onVerify(run, 'quick');
                }}
              >
                <i className="bi bi-check2-circle" aria-hidden="true" /> <span className="btn-text">Verify</span>
              </button>
              <button
                type="button"
                className="btn btn-outline-secondary"
                aria-label={`Verify the ${what} in full`}
                title="Read and decrypt every object of it"
                disabled={busy}
                onClick={() => {
                  onVerify(run, 'full');
                }}
              >
                <i className="bi bi-shield-check" aria-hidden="true" /> <span className="btn-text">Full verify</span>
              </button>
              <button
                type="button"
                className="btn btn-outline-primary"
                aria-label={`Restore from the ${what}`}
                title="Restore buckets or configuration from this backup"
                onClick={() => {
                  onRestore(run);
                }}
              >
                <i className="bi bi-arrow-counterclockwise" aria-hidden="true" /> <span className="btn-text">Restore</span>
              </button>
              {passwordSession ? (
                <button
                  type="button"
                  className="btn btn-outline-danger"
                  aria-label={`Delete the ${what}`}
                  title="Delete this backup: it asks for your password first"
                  disabled={busy}
                  onClick={() => {
                    onDelete(run);
                  }}
                >
                  <i className="bi bi-trash" aria-hidden="true" /> <span className="btn-text">Delete</span>
                </button>
              ) : null}
            </>
          ) : null}
          <a
            className="btn btn-outline-secondary"
            href={routeHref(['audit'], { resource: backupResource(run.id) })}
            aria-label={`Audit records of the ${what}`}
            title="Open the audit log at the records of this backup"
          >
            <i className="bi bi-journal-text" aria-hidden="true" /> <span className="btn-text">Audit records</span>
          </a>
        </span>
      </td>
    </tr>
  );
}

/**
 * Deletes a backup with the password of the session, which the server
 * judges. The password is in the field and nowhere else: read from it when
 * the form is sent, and the field emptied.
 */
function DeleteBackup({ run, onDone }: { run: BackupRun; onDone: (deleted: boolean) => void }) {
  const action = useAction();
  const field = useRef<HTMLInputElement>(null);
  useEffect(() => {
    field.current?.focus();
  }, []);
  const submit = (event: FormEvent) => {
    event.preventDefault();
    const input = field.current;
    if (input === null || input.value === '') {
      return;
    }
    const password = input.value;
    input.value = '';
    void action
      .run(
        async () => {
          await unwrap(api.DELETE('/backups/{id}', { params: { path: { id: run.id } }, body: { password } }));
        },
        { done: `Deleted the backup of plan ${run.plan ?? ''}`, failed: `Could not delete the backup of plan ${run.plan ?? ''}` },
      )
      .then((ok) => {
        if (ok) {
          onDone(true);
        }
      });
  };
  return (
    <form className="form-grid" onSubmit={submit} aria-label="Delete a backup">
      <h3 className="field-full">Delete the backup of plan {run.plan ?? ''}</h3>
      <p className="field-full">
        The backup of {formatTime(run.cut_time ?? run.created_at)} is deleted for good: what no other backup holds is
        swept from the destination. Type your password to go on.
      </p>
      <label className="field">
        <span>Your password</span>
        <input ref={field} className="form-control" name="password" type="password" autoComplete="current-password" required />
      </label>
      <div className="form-actions d-flex flex-wrap gap-2 field-full">
        <button type="submit" className="btn btn-danger" disabled={action.busy}>
          <i className="bi bi-trash" aria-hidden="true" /> Delete the backup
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
        <ProblemNotice error={action.error} explain={firstOf(WRONG_PASSWORD, IN_USE, BACKUPS_ON_AN_OLDER_NODE)} />
      </div>
    </form>
  );
}
