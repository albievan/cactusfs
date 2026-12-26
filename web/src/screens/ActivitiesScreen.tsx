import { useCallback, useEffect, useState } from 'react';

import { api, unwrap, type Activity, type ActivityList, type NodeLoad } from '../api/client';
import { countOf } from '../deletions/state';
import { carriesUploads } from '../uploads/UploadsProvider';
import { ConfirmButton } from '../ui/ConfirmButton';
import { formatBytes, formatTime } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { skipReasonOf } from '../ui/transforms';

/** How often the page asks how the activities stand, while it is shown. */
export const ACTIVITIES_REFRESH_MS = 2000;

/** What an activity does, in words. */
const KINDS: Record<string, string> = {
  'delete-keys': 'Delete selected',
  'delete-all': 'Delete all',
  upload: 'Upload',
  scrub: 'Scrub',
  heal: 'Heal',
  lifecycle: 'Lifecycle rules',
  gc: 'Garbage collection',
  'replication-resync': 'Replication resync',
  transform: 'Transformation',
  'transform-run': 'Transformation run',
  backup: 'Backup',
  restore: 'Restore',
};

/** What an activity does, in words: its kind as it is, for one this console does not know. */
function kindOf(a: Activity): string {
  return Object.hasOwn(KINDS, a.kind) ? (KINDS[a.kind] ?? a.kind) : a.kind;
}

/** Whether an activity is a deletion: its progress is of objects deleted. */
function isDeletion(a: Activity): boolean {
  return a.kind === 'delete-keys' || a.kind === 'delete-all';
}

/**
 * Whether an activity is a name transformation's (ADR-0044): the leader's
 * copying of new objects, or a run over those there are. Its progress is of
 * objects dealt with, and its refusals are objects skipped, by reason.
 */
function isTransform(a: Activity): boolean {
  return a.kind === 'transform' || a.kind === 'transform-run';
}

/** Why objects were not done, in words: a transformation's skips by their reasons, any other's as given. */
function refusalsOf(a: Activity): string {
  if (isTransform(a)) {
    return `Skipped: ${a.refusals.map((r) => `${skipReasonOf(r.reason)} (${countOf(r.count)})`).join('; ')}`;
  }
  return a.refusals.map((r) => `${r.reason} (${countOf(r.count)})`).join('; ');
}

/** A size in bytes, in the units of the console. */
function bytesOf(n: number): string {
  return formatBytes(n);
}

/** Where an activity stands, in words, and how it is marked. */
const STATES: Record<Activity['state'], { label: string; badge: string }> = {
  queued: { label: 'Queued', badge: 'text-bg-secondary' },
  running: { label: 'Running', badge: 'text-bg-primary' },
  cancelling: { label: 'Stopping', badge: 'text-bg-warning' },
  cancelled: { label: 'Stopped', badge: 'text-bg-warning' },
  done: { label: 'Done', badge: 'text-bg-success' },
  failed: { label: 'Failed', badge: 'text-bg-danger' },
  interrupted: { label: 'Interrupted', badge: 'text-bg-danger' },
};

function isFinal(a: Activity): boolean {
  return a.state === 'cancelled' || a.state === 'done' || a.state === 'failed' || a.state === 'interrupted';
}

/** Who started an activity: the user and how, or the root key. */
function initiatorOf(a: Activity): { who: string; how: string } {
  const { user, access_key_id: key, via, service } = a.initiator;
  if (via === 'service') {
    return { who: 'the node', how: service ?? 'service' };
  }
  if (via === 'root') {
    return { who: 'root', how: key === undefined ? 'root key' : `root key ${key}` };
  }
  return { who: user ?? '-', how: via === 'console' ? 'console' : `API key ${key ?? ''}`.trim() };
}

/** How far an activity is: what was answered, of how many; of an upload, its bytes. */
function progressOf(a: Activity): { done: number; total: number | null; share: number | undefined } {
  if (a.kind === 'upload') {
    return {
      done: a.bytes,
      total: a.bytes_total >= 0 ? a.bytes_total : null,
      share: a.bytes_total > 0 ? Math.min(1, a.bytes / a.bytes_total) : undefined,
    };
  }
  if (!isDeletion(a)) {
    // A pass does not know how many objects it will meet.
    return { done: a.deleted + a.failed, total: null, share: isFinal(a) ? 1 : undefined };
  }
  const done = a.deleted + a.failed;
  const total = a.total >= 0 ? a.total : null;
  const of = total ?? Math.max(a.listed, 1);
  return { done, total, share: of === 0 ? 1 : Math.min(1, done / of) };
}

/** "Delete all in photos under 2024/", "Upload in photos", "Scrub of every bucket". */
function whatOf(a: Activity): string {
  if (a.bucket === '') {
    return `${kindOf(a)} of every bucket`;
  }
  return `${kindOf(a)} in ${a.bucket}${a.prefix === undefined ? '' : ` under ${a.prefix}`}`;
}

/** What the progress cell says under its bar. */
function progressTextOf(a: Activity, total: number | null): string {
  if (a.kind === 'upload') {
    return `${bytesOf(a.bytes)} of ${a.bytes_total >= 0 ? bytesOf(a.bytes_total) : 'a size not given'}`;
  }
  if (isTransform(a)) {
    // A run counts its copies and those made before (a node of an older
    // release leaves them out); the leader's copying counts what it dealt with.
    const parts =
      a.kind === 'transform-run'
        ? [
            `Copied: ${countOf(a.copied ?? 0)}`,
            `copied before: ${countOf(a.already ?? 0)}`,
            `dealt with: ${countOf(a.deleted)}`,
          ]
        : [`Dealt with: ${countOf(a.deleted)}`];
    if (a.failed > 0) {
      parts.push(`${countOf(a.failed)} failed`);
    }
    return parts.join(' · ');
  }
  if (!isDeletion(a)) {
    const parts = [`${countOf(a.deleted)} objects dealt with`];
    if (a.failed > 0) {
      parts.push(`${countOf(a.failed)} failed`);
    }
    if (a.bytes > 0) {
      parts.push(bytesOf(a.bytes));
    }
    return parts.join(' · ');
  }
  const parts = [`${countOf(a.deleted)} deleted`];
  if (a.failed > 0) {
    parts.push(`${countOf(a.failed)} not deleted`);
  }
  if (a.skipped > 0) {
    parts.push(`${countOf(a.skipped)} not begun`);
  }
  return `${parts.join(' · ')} · of ${total === null ? `at least ${countOf(a.listed)}` : countOf(total)}`;
}

/**
 * Settings › Platform › Activities (PLAN Goal AG): the work every node does
 * in the background for its users - bulk deletions, which go on after the
 * browser is closed - with who started each, how far it is, and the workers
 * ("threads") and deletes in flight ("connections") it has; each node's load,
 * which background work gives way to; and a kill switch. A user sees what
 * they started; `admin:GetActivity` shows every one, `admin:CancelActivity`
 * stops any. What may be done is the server's to say (`may_cancel`).
 */
export function ActivitiesScreen() {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/activities', { signal })), []);
  const loaded = useLoad(load);
  const [showFinished, setShowFinished] = useState(true);
  const stop = useAction();
  const { reload } = loaded;

  // Live while the page is shown and the tab is visible.
  useEffect(() => {
    const timer = setInterval(() => {
      if (document.visibilityState !== 'hidden') {
        reload();
      }
    }, ACTIVITIES_REFRESH_MS);
    return () => {
      clearInterval(timer);
    };
  }, [reload]);

  const list: ActivityList | undefined = loaded.data;
  const running = list?.activities.filter((a) => !isFinal(a)) ?? [];
  const finished = list?.activities.filter(isFinal) ?? [];

  const kill = (a: Activity) => {
    void stop.run(
      async () => {
        await unwrap(api.POST('/activities/{id}/cancel', { params: { path: { id: a.id } } }));
        reload();
      },
      { done: `Stopping: ${whatOf(a)}`, failed: `Could not stop: ${whatOf(a)}` },
    );
  };

  return (
    <>
      <p className="page-trail text-body-secondary">Settings · Platform</p>
      <h1>Activities</h1>
      <p className="text-body-secondary activities-intro">
        What the nodes are doing: bulk deletions, which go on when the browser is closed; uploads, which the server commits
        once all their bytes have arrived; and the nodes' own work - scrub, heal, lifecycle rules, garbage collection,
        replication resync, name transformations. Uploads come first, then downloads: the background is given fewer workers, and the nodes' own
        work waits before each object, while they are served.
      </p>
      {carriesUploads() ? null : (
        <p className="text-body-secondary activities-intro" role="note">
          This browser cannot send an upload once its tab is closed: keep the tab open until your uploads are over. Chrome,
          Edge and other Chromium browsers send them on after the tab is closed.
        </p>
      )}
      <p>
        <button type="button" className="btn btn-outline-secondary" onClick={reload} title="Ask the nodes again now">
          <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Reload</span>
        </button>
      </p>
      <ProblemNotice error={stop.error ?? loaded.error} />
      {loaded.loading && list === undefined ? <Loading /> : null}
      {list === undefined ? null : (
        <>
          <NodeLoads nodes={list.nodes} unreachable={list.unreachable} />
          <section className="card card-body panel" aria-labelledby="activities-running">
            <h2 id="activities-running">Running</h2>
            {running.length === 0 ? (
              <p className="mb-0">Nothing is running.</p>
            ) : (
              <ActivityTable activities={running} onKill={kill} busy={stop.busy} silent={list.unreachable} />
            )}
          </section>
          <section className="card card-body panel" aria-labelledby="activities-finished">
            <div className="activities-head">
              <h2 id="activities-finished">Finished</h2>
              <button
                type="button"
                className="btn btn-sm btn-outline-secondary"
                aria-expanded={showFinished}
                aria-controls="activities-finished-table"
                onClick={() => {
                  setShowFinished(!showFinished);
                }}
              >
                <i className={showFinished ? 'bi bi-chevron-up' : 'bi bi-chevron-down'} aria-hidden="true" />{' '}
                <span className="btn-text">{showFinished ? 'Hide' : `Show ${String(finished.length)}`}</span>
              </button>
            </div>
            <div id="activities-finished-table" hidden={!showFinished}>
              {finished.length === 0 ? (
                <p className="mb-0">Nothing has finished in the last day.</p>
              ) : (
                <ActivityTable activities={finished} onKill={kill} busy={stop.busy} silent={list.unreachable} />
              )}
            </div>
          </section>
        </>
      )}
    </>
  );
}

/** Each node's load: what it serves, and what it gives the background. */
function NodeLoads({ nodes, unreachable }: { nodes: NodeLoad[]; unreachable: string[] }) {
  return (
    <section className="card card-body panel" aria-labelledby="activities-nodes">
      <h2 id="activities-nodes">Nodes</h2>
      <div className="table-responsive grid-scroll">
        <table className="table align-middle grid" aria-label="The load of each node">
          <thead>
            <tr>
              <th scope="col">Node</th>
              <th scope="col" title="Objects being uploaded now: they come first">
                Uploads
              </th>
              <th scope="col" title="Objects being downloaded now: they come next">
                Downloads
              </th>
              <th scope="col" title="Background workers alive, of those the node allows now, of the most it allows">
                Threads
              </th>
              <th scope="col" title="Deletes the background workers have in flight">
                Connections
              </th>
            </tr>
          </thead>
          <tbody>
            {nodes.map((node) => (
              <tr key={node.node}>
                <td data-label="Node">
                  <code>{node.node}</code>
                </td>
                <td data-label="Uploads">{countOf(node.uploads)}</td>
                <td data-label="Downloads">{countOf(node.downloads)}</td>
                <td data-label="Threads">
                  {countOf(node.threads)} of {countOf(node.budget)}{' '}
                  <span className="text-body-secondary">(most {countOf(node.max)})</span>
                </td>
                <td data-label="Connections">{countOf(node.connections)}</td>
              </tr>
            ))}
            {unreachable.map((node) => (
              <tr key={node} className="text-body-secondary">
                <td data-label="Node">
                  <code>{node}</code>
                </td>
                <td colSpan={4}>Did not answer: its activities are not shown.</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}

interface ActivityTableProps {
  activities: Activity[];
  onKill: (a: Activity) => void;
  busy: boolean;
  /** The nodes that did not answer: a stored deletion of one waits to be resumed. */
  silent: string[];
}

/** What is said under the state of a stored deletion that goes on (ADR-0041). */
function durableNoteOf(a: Activity, silent: string[]): string | null {
  if (a.durable !== true || isFinal(a)) {
    return null;
  }
  return silent.includes(a.node) || a.threads === 0 ? 'Waiting to be resumed' : 'Resumes if its node stops';
}

function ActivityTable({ activities, onKill, busy, silent }: ActivityTableProps) {
  return (
    <div className="table-responsive grid-scroll">
      <table className="table table-hover align-middle grid activities-table">
        <thead>
          <tr>
            <th scope="col">Started</th>
            <th scope="col">Activity</th>
            <th scope="col">Started by</th>
            <th scope="col">Node</th>
            <th scope="col">Progress</th>
            <th scope="col" title="Workers it has alive now">
              Threads
            </th>
            <th scope="col" title="Deletes it has in flight now">
              Connections
            </th>
            <th scope="col">State</th>
            <th scope="col">
              <span className="visually-hidden">Kill switch</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {activities.map((a) => {
            const by = initiatorOf(a);
            const progress = progressOf(a);
            const state = STATES[a.state];
            return (
              <tr key={a.id}>
                <td data-label="Started">{formatTime(a.created_at)}</td>
                <td data-label="Activity">
                  {kindOf(a)}
                  {a.bucket === '' ? null : (
                    <>
                      {' '}
                      <span className="text-body-secondary">in</span> <strong>{a.bucket}</strong>
                    </>
                  )}
                  {a.prefix === undefined ? null : (
                    <>
                      {' '}
                      <span className="text-body-secondary">under</span> <code>{a.prefix}</code>
                    </>
                  )}
                </td>
                <td data-label="Started by">
                  {by.who}
                  <br />
                  <small className="text-body-secondary">{by.how}</small>
                </td>
                <td data-label="Node">
                  <code>{a.node}</code>
                </td>
                <td data-label="Progress" className="activities-progress">
                  <progress
                    className="upload-bar"
                    value={progress.share}
                    max={1}
                    aria-label={`Progress of ${whatOf(a)}`}
                  />
                  <small>{progressTextOf(a, progress.total)}</small>
                  {a.refusals.length === 0 ? null : (
                    <small className="d-block text-body-secondary">
                      {refusalsOf(a)}
                    </small>
                  )}
                </td>
                <td data-label="Threads">{countOf(a.threads)}</td>
                <td data-label="Connections">{countOf(a.connections)}</td>
                <td data-label="State">
                  <span className={`badge ${state.badge}`}>{state.label}</span>
                  {a.stop_reason === undefined ? null : <small className="d-block text-body-secondary">{a.stop_reason}</small>}
                  {durableNoteOf(a, silent) === null ? null : (
                    <small className="d-block text-body-secondary">{durableNoteOf(a, silent)}</small>
                  )}
                </td>
                <td data-label="Kill switch">
                  {a.may_cancel ? (
                    <ConfirmButton
                      label="Kill"
                      question={`Stop ${whatOf(a)}? ${isTransform(a) ? 'What is not copied yet is not copied.' : 'What is not deleted yet stays.'}`}
                      disabled={busy}
                      onConfirm={() => {
                        onKill(a);
                      }}
                    />
                  ) : null}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
