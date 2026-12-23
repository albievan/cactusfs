import { api, ApiError, SESSION_LOCKED, unwrap, type Activity, type SubBucketRemoval } from '../api/client';
import type { NoticeInput } from '../notices/state';
import { routeHref } from '../router';
import { reasonOf } from '../ui/reason';
import {
  deletionsReducer,
  NO_DELETIONS,
  outcomeOf,
  type DeletionsAction,
  type DeletionsState,
  type Expected,
  type NewDeletion,
} from './state';

/**
 * How often the console asks how a deletion stands, in milliseconds. The
 * deletion itself runs on the server (PLAN Goal AG): this is only how fresh
 * its progress is.
 */
export const POLL_MS = 1000;

/** How many keys one request to the server names: the API's bound. */
export const KEYS_PER_REQUEST = 1000;

/**
 * How many times one deletion asks the server to remove its sub-buckets:
 * a call removes at most 1000 and says when it stopped, and is made again
 * while it removes some.
 */
export const MOST_REMOVAL_CALLS = 100;

/** What a deletions engine can be made with. */
export interface DeletionsOptions {
  /** How often to ask how a deletion stands: POLL_MS unless given. The tests give it. */
  pollMs?: number;
  /**
   * The user signed in. Their console deletions still running on the server
   * are picked up when the engine is made - after a reload, or when the
   * console is opened again - and followed to their end.
   */
  user?: string;
}

/** What is told to whoever listens to the deletions. */
export type DeletionEvent =
  | {
      /** More objects were deleted: what is listed is behind. */
      type: 'progress';
      id: string;
      bucket: string;
    }
  | {
      /** A deletion is over. */
      type: 'settled';
      id: string;
      bucket: string;
      deleted: number;
      refused: number;
      /** The keys asked for, of "Delete selected" of which none was left: they are gone. */
      keys?: readonly string[];
      /** The sub-buckets it was to remove: their paths, or 'all'. */
      subBuckets?: readonly string[] | 'all';
      /** The plain folders of "Delete selected" whose objects it was to delete (PLAN BA.1): their prefixes. */
      folders?: readonly string[];
    };

/** What the console can do with deletions. None of it changes between renders. */
export interface DeletionsActions {
  /**
   * Deletes these keys of a bucket, on the server; returns the deletion.
   * With `subBuckets` (PLAN Goal AW) it deletes every object under each of
   * them as well, one after the other, and then asks the server to remove
   * them with the sub-buckets inside them. With `folders` (PLAN BA.1) - the
   * prefixes of plain folders, each ending in `/` - it deletes every object
   * under each of them too, after the sub-buckets' objects, and removes no
   * sub-bucket for them: a folder is none.
   */
  deleteKeys: (
    bucket: string,
    keys: readonly string[],
    subBuckets?: readonly string[],
    folders?: readonly string[],
  ) => string;
  /**
   * Deletes every object of a bucket, on the server, which walks its
   * listing. `expected` is what the bucket's usage said, for the progress.
   * The password, where one is asked for, is checked before this is
   * called: this starts the deletion and nothing else.
   */
  deleteAll: (bucket: string, expected?: Expected, withSubBuckets?: boolean) => string;
  /** Stops a deletion on the server: what has not begun is not; what is on its way finishes and is counted. */
  cancel: (id: string) => void;
  /** Stops every deletion that is on its way. */
  cancelAll: () => void;
  /** Whether a deletion is on its way, asked at the moment something is to be done about it. */
  busy: () => boolean;
  /** Forgets the deletions that are over, of a bucket or all. */
  dismissFinished: (bucket?: string) => void;
  /** Tells the listener when objects were deleted and when a deletion is over; returns what removes it. */
  listen: (listener: (event: DeletionEvent) => void) => () => void;
}

/** The deletions of the console: what can be done with them, and how they stand. */
export interface DeletionsEngine extends DeletionsActions {
  /** How the deletions stand. */
  getState: () => DeletionsState;
  /** Calls `onChange` whenever getState has another answer; returns what removes it. */
  subscribe: (onChange: () => void) => () => void;
  /**
   * Stops following the deletions, without a word: the console is going
   * away. They go on on the server, and are in Settings › Platform ›
   * Activities.
   */
  dispose: () => void;
}

/** A request of a deletion to the server: keys, or every object - under a prefix, that of a sub-bucket. */
type DeletionBody = { keys: string[] } | { all: true; prefix?: string };

/** What a deletion asks the server to remove once its objects are deleted. */
type RemovalBody = { paths: string[] } | { all: true };

// What following a deletion needs and its state does not show.
interface Job {
  id: string;
  bucket: string;
  /** The requests not yet sent: the keys of "Delete selected", at most KEYS_PER_REQUEST a request, then the sub-buckets' objects, then the folders'. */
  waiting: DeletionBody[];
  /** The sub-buckets removed once every request is done, where some are. */
  removal?: RemovalBody;
  /** Every key of "Delete selected". */
  keys?: readonly string[];
  /** The prefixes of the plain folders of "Delete selected", whose objects are deleted after the sub-buckets'. */
  folders?: readonly string[];
  /** The activities of the server it is, newest last, as they were last answered. */
  activities: Activity[];
  /** Set once it is cancelled here, or it ended. */
  stopping: boolean;
  timer?: ReturnType<typeof setTimeout>;
}

/**
 * Makes a request, and once more should its answer be a 401 to tokens an
 * unlock replaced while it was on its way (`ApiError.staleTokens`): such a
 * request never reached the authorizer, and sent again it carries the new
 * tokens. Once only: a second such answer is an answer.
 */
async function withFreshTokens<T>(request: () => Promise<T>): Promise<T> {
  try {
    return await request();
  } catch (error) {
    if (error instanceof ApiError && error.staleTokens) {
      return request();
    }
    throw error;
  }
}

/** Why a deletion could not be started, in words. */
function refusalOf(error: unknown): string {
  if (error instanceof ApiError && !error.staleTokens) {
    if (error.problem.status === 401) {
      return 'The session ended.';
    }
    if (error.problem.status === 423 && error.problem.code === SESSION_LOCKED) {
      return 'The session was locked.';
    }
    if (error.problem.status === 429) {
      return 'As many deletions of yours are under way as may be: wait for one to end, or stop one in Settings › Platform › Activities.';
    }
  }
  return `It could not be started: ${reasonOf(error, 'the request failed')}.`;
}

/** Why the server says an activity stopped, where it did not end by itself or a kill. */
const LOST = 'The node that ran it restarted or left: what it had not deleted is still there. Delete it again.';

function isFinal(state: Activity['state']): boolean {
  return state === 'cancelled' || state === 'done' || state === 'failed' || state === 'interrupted';
}

/**
 * Makes the deletions of one console: the state, and following them. A
 * deletion runs on the server as an activity (PLAN Goal AG, ADR-0040): it
 * goes on when the console is closed and the session ends, as fast as the
 * server can spare, and is in Settings › Platform › Activities with its kill
 * switch. The console starts it, asks every POLL_MS how it stands, and can
 * stop it. The server deletes each object as the user who started it: the
 * authorizer judges each one, and nothing here decides what may be deleted.
 *
 * `notify` is told once what became of a deletion, not once an object.
 */
export function createDeletions(
  notify: (notice: NoticeInput) => void,
  { pollMs = POLL_MS, user }: DeletionsOptions = {},
): DeletionsEngine {
  let state = NO_DELETIONS;
  let disposed = false;
  const jobs = new Map<string, Job>();
  const subscribers = new Set<() => void>();
  const listeners = new Set<(event: DeletionEvent) => void>();

  const apply = (action: DeletionsAction) => {
    const next = deletionsReducer(state, action);
    if (next !== state) {
      state = next;
      for (const onChange of subscribers) {
        onChange();
      }
    }
  };

  const tell = (event: DeletionEvent) => {
    for (const listener of listeners) {
      listener(event);
    }
  };

  // The progress of a job: its activities summed, and the keys it has not
  // sent yet counted as not begun once it has stopped.
  const report = (job: Job) => {
    const before = state.deletions.find((d) => d.id === job.id)?.deleted ?? 0;
    let listed = 0;
    let listedAll = true;
    let deleted = 0;
    let refused = 0;
    let notBegun = 0;
    const refusals = new Map<string, number>();
    for (const a of job.activities) {
      listed += a.listed;
      listedAll &&= a.total >= 0;
      deleted += a.deleted;
      refused += a.failed;
      notBegun += a.skipped;
      for (const r of a.refusals) {
        refusals.set(r.reason, (refusals.get(r.reason) ?? 0) + r.count);
      }
    }
    if (job.keys !== undefined) {
      // The keys are known from the start; the objects of sub-buckets as
      // their listings are walked.
      const walked = job.activities.filter((a) => a.kind === 'delete-all');
      listed = job.keys.length + walked.reduce((n, a) => n + a.listed, 0);
      listedAll = !job.waiting.some((body) => 'all' in body) && walked.every((a) => a.total >= 0);
      if (job.stopping) {
        notBegun += job.waiting.reduce((n, body) => n + ('keys' in body ? body.keys.length : 0), 0);
      }
    }
    apply({
      type: 'progress',
      id: job.id,
      listed,
      listedAll,
      deleted,
      refused,
      notBegun,
      refusals: [...refusals].map(([reason, count]) => ({ reason, count })),
    });
    if (deleted > before) {
      tell({ type: 'progress', id: job.id, bucket: job.bucket });
    }
  };

  const settle = (job: Job) => {
    if (job.timer !== undefined) {
      clearTimeout(job.timer);
    }
    job.stopping = true;
    report(job);
    // How the server ended it: a kill from Activities is a cancel; a
    // failure or an interruption is said with the server's reason.
    for (const a of job.activities) {
      if (a.state === 'cancelled') {
        apply({ type: 'cancelled', id: job.id });
      } else if ((a.state === 'failed' || a.state === 'interrupted') && a.stop_reason !== undefined) {
        apply({ type: 'stopped', id: job.id, reason: `${a.stop_reason.charAt(0).toUpperCase()}${a.stop_reason.slice(1)}.` });
      }
    }
    apply({ type: 'over', id: job.id });
    jobs.delete(job.id);
    const deletion = state.deletions.find((d) => d.id === job.id);
    if (deletion === undefined || disposed) {
      return;
    }
    notify({
      ...outcomeOf(deletion),
      link: { href: routeHref(['buckets', job.bucket]), label: `Open ${job.bucket}` },
    });
    tell({
      type: 'settled',
      id: job.id,
      bucket: job.bucket,
      deleted: deletion.deleted,
      refused: deletion.refused,
      keys: job.keys !== undefined && deletion.refused === 0 && deletion.notBegun === 0 ? job.keys : undefined,
      subBuckets: job.removal === undefined ? undefined : 'all' in job.removal ? 'all' : job.removal.paths,
      folders: job.folders,
    });
  };

  // Starts the next request of a job's keys, or its walk; false when it
  // could not be started, and the job has stopped.
  const start = async (job: Job, body: DeletionBody): Promise<boolean> => {
    try {
      const activity = await withFreshTokens(() =>
        unwrap(api.POST('/buckets/{bucket}/deletions', { params: { path: { bucket: job.bucket } }, body })),
      );
      job.activities.push(activity);
      return true;
    } catch (error) {
      apply({ type: 'stopped', id: job.id, reason: refusalOf(error) });
      return false;
    }
  };

  // Asks how the job's running activity stands, and goes on: the next
  // request of keys when one ends, the end when the last does.
  const poll = async (job: Job) => {
    job.timer = undefined;
    if (disposed) {
      return;
    }
    const current = job.activities.at(-1);
    if (current !== undefined && !isFinal(current.state)) {
      try {
        const now = await unwrap(api.GET('/activities/{id}', { params: { path: { id: current.id } } }));
        job.activities[job.activities.length - 1] = now;
      } catch (error) {
        if (error instanceof ApiError && error.problem.status === 404) {
          apply({ type: 'stopped', id: job.id, reason: LOST });
          settle(job);
          return;
        }
        // A locked session, a node that does not answer for a moment: the
        // deletion goes on on the server, and is asked about again.
      }
    }
    if (disposed) {
      return;
    }
    const last = job.activities.at(-1);
    if (last !== undefined && isFinal(last.state)) {
      const next = job.waiting.shift();
      if (next !== undefined && last.state === 'done' && !job.stopping) {
        report(job);
        if (!(await start(job, next))) {
          settle(job);
          return;
        }
      } else {
        if (job.removal !== undefined && next === undefined && last.state === 'done' && !job.stopping) {
          report(job);
          await removeSubBuckets(job, job.removal);
        }
        settle(job);
        return;
      }
    }
    report(job);
    job.timer = setTimeout(() => void poll(job), pollMs);
  };

  // Asks the server to remove the sub-buckets of a job, as often as it
  // says it stopped and removed some, and keeps what it answered.
  const removeSubBuckets = async (job: Job, body: RemovalBody) => {
    let removed = 0;
    let last: SubBucketRemoval | undefined;
    try {
      for (let call = 0; call < MOST_REMOVAL_CALLS; call++) {
        last = await withFreshTokens(() =>
          unwrap(api.POST('/buckets/{bucket}/subbucket-removals', { params: { path: { bucket: job.bucket } }, body })),
        );
        removed += last.removed;
        // Cancelled, it stops here: what is left stays.
        if (!last.truncated || last.removed === 0 || disposed || job.stopping) {
          break;
        }
      }
    } catch (error) {
      apply({
        type: 'notRemoved',
        id: job.id,
        reason:
          // A node without the endpoint answers that it has no such endpoint.
          error instanceof ApiError && error.problem.status === 404 && error.problem.code === 'NotFound'
            ? 'the node that answered is of a release that cannot remove them yet.'
            : `${reasonOf(error, 'the request failed')}.`,
      });
      return;
    }
    const keptWhy = new Map<string, number>();
    for (const result of last?.results ?? []) {
      if (result.outcome === 'kept') {
        const reason = result.reason ?? 'kept';
        keptWhy.set(reason, (keptWhy.get(reason) ?? 0) + 1);
      }
    }
    apply({
      type: 'removed',
      id: job.id,
      removed,
      kept: last?.kept ?? 0,
      keptWhy: [...keptWhy].map(([reason, count]) => ({ reason, count })),
    });
  };

  const begin = (
    bucket: string,
    deletion: Omit<NewDeletion, 'id' | 'bucket'>,
    keys?: readonly string[],
    subBuckets?: readonly string[],
    folders?: readonly string[],
  ): Job => {
    const job: Job = { id: crypto.randomUUID(), bucket, waiting: [], keys, activities: [], stopping: false };
    if (keys !== undefined) {
      for (let i = 0; i < keys.length; i += KEYS_PER_REQUEST) {
        job.waiting.push({ keys: keys.slice(i, i + KEYS_PER_REQUEST) });
      }
    }
    if (subBuckets !== undefined && subBuckets.length > 0) {
      for (const path of subBuckets) {
        job.waiting.push({ all: true, prefix: `${path}/` });
      }
      job.removal = { paths: [...subBuckets] };
    }
    // A plain folder's objects are deleted as a sub-bucket's are, through
    // the same request of every object under a prefix; nothing is removed
    // after them.
    if (folders !== undefined && folders.length > 0) {
      for (const folder of folders) {
        job.waiting.push({ all: true, prefix: folder });
      }
      job.folders = [...folders];
    }
    jobs.set(job.id, job);
    apply({ type: 'begun', deletion: { id: job.id, bucket, ...deletion } });
    return job;
  };

  // Asks the server to stop the job's running activity.
  const kill = (job: Job) => {
    const current = job.activities.at(-1);
    if (current !== undefined && !isFinal(current.state)) {
      void unwrap(api.POST('/activities/{id}/cancel', { params: { path: { id: current.id } } })).then(
        (now) => {
          job.activities[job.activities.length - 1] = now;
          // How it ended is asked at once, not at the next turn.
          if (job.timer !== undefined) {
            clearTimeout(job.timer);
            void poll(job);
          }
        },
        () => {
          // Asked about at the next turn: the server says how it stands.
        },
      );
    }
  };

  const run = (job: Job, body: DeletionBody) => {
    void start(job, body).then((started) => {
      if (!started) {
        settle(job);
        return;
      }
      // Cancelled while the server was being asked to start it.
      if (job.stopping) {
        kill(job);
      }
      void poll(job);
    });
  };

  const deleteKeys = (
    bucket: string,
    keys: readonly string[],
    subBuckets?: readonly string[],
    folders?: readonly string[],
  ): string => {
    const withSubs = subBuckets !== undefined && subBuckets.length > 0;
    const job = begin(
      bucket,
      { kind: 'selected', keys: keys.length, ...(withSubs ? { subBuckets: subBuckets.length } : {}) },
      keys,
      subBuckets,
      folders,
    );
    const first = job.waiting.shift() ?? { keys: [] };
    run(job, first);
    return job.id;
  };

  const deleteAll = (bucket: string, expected?: Expected, withSubBuckets = false): string => {
    const job = begin(bucket, { kind: 'all', expected, ...(withSubBuckets ? { subBuckets: 'all' as const } : {}) });
    if (withSubBuckets) {
      job.removal = { all: true };
    }
    run(job, { all: true });
    return job.id;
  };

  const cancel = (id: string) => {
    const job = jobs.get(id);
    if (job === undefined || job.stopping) {
      return;
    }
    job.stopping = true;
    apply({ type: 'cancelled', id });
    kill(job);
  };

  // The user's console deletions that run on the server and are followed by
  // nobody here: after a reload, or a console opened again.
  const pickUp = async () => {
    let list;
    try {
      list = await unwrap(api.GET('/activities', { params: { query: { state: 'running' } } }));
    } catch {
      return;
    }
    for (const a of [...list.activities].reverse()) {
      const followed = [...jobs.values()].some((job) => job.activities.some((known) => known.id === a.id));
      const deletion = a.kind === 'delete-all' || a.kind === 'delete-keys';
      if (disposed || followed || !deletion || a.initiator.user !== user || a.initiator.via !== 'console') {
        continue;
      }
      const job = begin(a.bucket, a.kind === 'delete-all' ? { kind: 'all' } : { kind: 'selected', keys: a.total });
      job.activities.push(a);
      void poll(job);
    }
  };
  if (user !== undefined) {
    void pickUp();
  }

  return {
    deleteKeys,
    deleteAll,
    cancel,
    cancelAll: () => {
      for (const id of [...jobs.keys()]) {
        cancel(id);
      }
    },
    busy: () => state.deletions.some((d) => d.running),
    dismissFinished: (bucket) => {
      apply({
        type: 'dismissed',
        ids: state.deletions.filter((d) => !d.running && (bucket === undefined || d.bucket === bucket)).map((d) => d.id),
      });
    },
    listen: (listener) => {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    getState: () => state,
    subscribe: (onChange) => {
      subscribers.add(onChange);
      return () => {
        subscribers.delete(onChange);
      };
    },
    dispose: () => {
      disposed = true;
      for (const job of jobs.values()) {
        if (job.timer !== undefined) {
          clearTimeout(job.timer);
        }
      }
      jobs.clear();
    },
  };
}
