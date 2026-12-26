import { useCallback, useEffect } from 'react';

import { api, unwrap, type Restore } from '../api/client';
import { routeHref } from '../router';
import { formatTime } from '../ui/format';
import { useAction, useLoad, usePolling } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { LoadFailure, olderNode, refused } from '../ui/sections';
import { classInWords, newestFirst, RESTORE_STATES, restoreAmounts, restoreResource, stateOf } from './backupWords';

// Settings › Platform › Backups › Restores (ADR-0058, PLAN BQ.26): every
// restore, newest first, live while one runs, with a way to stop it and its
// records in the audit log.

const BACKUPS_ON_AN_OLDER_NODE = olderNode('Backups are');

/** How often the list is asked for while a restore runs, and while none does. */
export const RESTORES_LIVE_MS = 2000;
export const RESTORES_IDLE_MS = 15000;

/** What a restore restored, in words. */
function whatOf(r: Restore): string {
  if (r.request.kind === 'config') {
    return `Configuration: ${(r.request.sections ?? []).join(', ')}`;
  }
  const selections = r.request.selections ?? [];
  return selections
    .map((s) => {
      const into = s.target === undefined || s.target === s.bucket ? '' : ` into ${s.target}`;
      const under = s.prefixes === undefined || s.prefixes.length === 0 ? '' : ` (${s.prefixes.join(', ')})`;
      return `${s.bucket}${under}${into}`;
    })
    .join('; ');
}

/** The restores, newest first. */
export function RestoreHistory({ round = 0 }: { round?: number }) {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/restores', { signal })), []);
  const loaded = useLoad(load);
  const action = useAction();
  const { reload } = loaded;
  const restores = loaded.data;
  const live = restores?.some((r) => r.state === 'running') ?? false;

  useEffect(() => {
    if (round > 0) {
      reload();
    }
  }, [round, reload]);

  // Asked again while the page is shown; not once the server refused.
  const forbidden = refused(loaded.error);
  usePolling(reload, live ? RESTORES_LIVE_MS : RESTORES_IDLE_MS, !forbidden);

  if (forbidden) {
    return <p role="note">You may not see the restores.</p>;
  }
  const newest = restores === undefined ? [] : [...restores].sort((a, b) => newestFirst(a.created_at, b.created_at));

  const cancel = (r: Restore) => {
    void action.run(
      async () => {
        await unwrap(
          api.POST('/restores/{id}/cancel', { params: { path: { id: r.id } }, headers: { 'Content-Type': 'application/json' } }),
        );
        reload();
      },
      { done: 'Stopping the restore', failed: 'Could not stop the restore' },
    );
  };

  return (
    <section className="card card-body panel" aria-labelledby="restore-history">
      <h2 id="restore-history">Restores</h2>
      <ProblemNotice error={action.error} explain={BACKUPS_ON_AN_OLDER_NODE} />
      {loaded.loading && restores === undefined ? <Loading /> : null}
      {loaded.error !== null && restores === undefined ? (
        <LoadFailure error={loaded.error} explain={BACKUPS_ON_AN_OLDER_NODE} onRetry={reload} what="the restores" />
      ) : null}
      {restores === undefined ? null : newest.length === 0 ? (
        <p>No restore yet.</p>
      ) : (
        <table className="table table-hover align-middle grid">
          <thead>
            <tr>
              <th scope="col">Started</th>
              <th scope="col">What</th>
              <th scope="col">State</th>
              <th scope="col">Restored</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {newest.map((r) => {
              const state = stateOf(RESTORE_STATES, r.state);
              const when = `restore started ${formatTime(r.created_at)}`;
              return (
                <tr key={r.id}>
                  <td data-label="Started">
                    {formatTime(r.created_at)}
                    <span className="d-block text-body-secondary">By {r.initiator}</span>
                  </td>
                  <td data-label="What">
                    {whatOf(r)}
                    <span className="d-block text-body-secondary">
                      {r.request.kind === 'data' ? (r.request.mode === 'faithful' ? 'As it was' : 'Into buckets in use') : ''}
                    </span>
                  </td>
                  <td data-label="State">
                    <span className={`badge ${state.badge}`}>{r.cancel_requested && r.state === 'running' ? 'Stopping' : state.label}</span>
                    {r.class === undefined ? null : <span className="d-block text-danger">{classInWords(r.class)}</span>}
                    {r.cancelled_by === undefined ? null : <span className="d-block text-body-secondary">Stopped by {r.cancelled_by}</span>}
                  </td>
                  <td data-label="Restored">{restoreAmounts(r)}</td>
                  <td data-label="Actions">
                    <span className="d-flex flex-wrap gap-2">
                      {r.state === 'running' ? (
                        <button
                          type="button"
                          className="btn btn-outline-danger"
                          aria-label={`Stop the ${when}`}
                          title="Stop this restore: what it wrote stays"
                          disabled={action.busy || r.cancel_requested}
                          onClick={() => {
                            cancel(r);
                          }}
                        >
                          <i className="bi bi-stop-circle" aria-hidden="true" /> <span className="btn-text">Cancel</span>
                        </button>
                      ) : null}
                      <a
                        className="btn btn-outline-secondary"
                        href={routeHref(['audit'], { resource: restoreResource(r.id) })}
                        aria-label={`Audit records of the ${when}`}
                        title="Open the audit log at the records of this restore"
                      >
                        <i className="bi bi-journal-text" aria-hidden="true" /> <span className="btn-text">Audit records</span>
                      </a>
                    </span>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </section>
  );
}
