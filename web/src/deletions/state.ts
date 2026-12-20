// What is known about the deletions of the visit. This file holds no React
// and sends nothing: a pure reducer, and what is read from its state and said
// of it.

/**
 * What a deletion is of: the keys that were ticked on a page, or every
 * object of the bucket, found by walking its listing.
 */
export type DeletionKind = 'selected' | 'all';

/**
 * How many objects a deletion of every object was told to expect, as the
 * bucket's usage counted them when it began. `atLeast` is set where the
 * count stopped at its bound: the bucket holds that many or more.
 */
export interface Expected {
  count: number;
  atLeast: boolean;
}

/** Why some objects were not deleted, in the words of the API, and of how many. */
export interface Refusal {
  reason: string;
  count: number;
}

/**
 * The sub-buckets a deletion removes once their objects are deleted (PLAN
 * Goal AW): how many were asked for - or every one of the bucket - and,
 * once the server answered, how many were removed and why some stay.
 */
export interface SubBucketsOfDeletion {
  /** How many were ticked, or `all` for every sub-bucket of the bucket. */
  asked: number | 'all';
  /** Removed, nested ones included, as the server counted them; undefined until it answered. */
  removed?: number;
  /** The trees asked for that stay. */
  kept?: number;
  /** Why they stay, in the words of the API, and of how many. */
  keptWhy?: Refusal[];
  /** Why they could not be asked to be removed at all, where they could not. */
  failed?: string;
}

/** One deletion of several objects of a bucket, and how far it is. */
export interface Deletion {
  /** Which deletion this is, among all of the visit. */
  id: string;
  bucket: string;
  kind: DeletionKind;
  /** For `all`: what the usage of the bucket said when it began, if it said anything. */
  expected?: Expected;
  /** The keys found so far: of `selected` all of them from the start; of `all` as the listing is walked. */
  listed: number;
  /** Whether every key there is to delete has been found: the listing has no page left. */
  listedAll: boolean;
  /** Deleted, as the API answered. */
  deleted: number;
  /** Refused by the API, or failed: not deleted. */
  refused: number;
  /** Why, as the API said it, first reason first. */
  refusals: Refusal[];
  /** Not sent, because the deletion was cancelled or stopped before their turn came. */
  notBegun: number;
  /** Whether it is still on its way. */
  running: boolean;
  /** Whether somebody cancelled it. */
  cancelled: boolean;
  /** Why it stopped before it was over, where it did: the listing failed, the session was locked. */
  stopped?: string;
  /** The sub-buckets it removes as well, where it does. */
  subBuckets?: SubBucketsOfDeletion;
}

/** The deletions of the visit that were not dismissed, in the order they were asked for. */
export interface DeletionsState {
  deletions: Deletion[];
}

/** A deletion that begins. */
export interface NewDeletion {
  id: string;
  bucket: string;
  kind: DeletionKind;
  expected?: Expected;
  /** The keys of `selected`, which are known from the start. */
  keys?: number;
  /** The sub-buckets it removes as well: how many were ticked, or `all`. */
  subBuckets?: number | 'all';
}

export type DeletionsAction =
  | { type: 'begun'; deletion: NewDeletion }
  | { type: 'listed'; id: string; keys: number; last: boolean }
  | {
      /** How it stands, as the server counts it: absolute counts, which replace those before. */
      type: 'progress';
      id: string;
      listed: number;
      listedAll: boolean;
      deleted: number;
      refused: number;
      notBegun: number;
      refusals: Refusal[];
    }
  | { type: 'deleted'; id: string }
  | { type: 'refused'; id: string; reason: string }
  | { type: 'skipped'; id: string; keys: number }
  | { type: 'cancelled'; id: string }
  | { type: 'stopped'; id: string; reason: string }
  | {
      /** What the server answered of the removal of the sub-buckets. */
      type: 'removed';
      id: string;
      removed: number;
      kept: number;
      keptWhy: Refusal[];
    }
  | { type: 'notRemoved'; id: string; reason: string }
  | { type: 'over'; id: string }
  | { type: 'dismissed'; ids: readonly string[] };

/** No deletions yet. */
export const NO_DELETIONS: DeletionsState = { deletions: [] };

// Changes the deletion of that id; the state is the one it was when there is none.
function changeOne(state: DeletionsState, id: string, each: (deletion: Deletion) => Deletion): DeletionsState {
  let changed = false;
  const deletions = state.deletions.map((deletion) => {
    if (deletion.id !== id) {
      return deletion;
    }
    const next = each(deletion);
    changed ||= next !== deletion;
    return next;
  });
  return changed ? { deletions } : state;
}

/** What becomes of the deletions when something happens to one of them. */
export function deletionsReducer(state: DeletionsState, action: DeletionsAction): DeletionsState {
  switch (action.type) {
    case 'begun': {
      const { id, bucket, kind, expected, keys, subBuckets } = action.deletion;
      return {
        deletions: [
          ...state.deletions,
          {
            id,
            bucket,
            kind,
            expected,
            listed: keys ?? 0,
            listedAll: keys !== undefined,
            deleted: 0,
            refused: 0,
            refusals: [],
            notBegun: 0,
            running: true,
            cancelled: false,
            ...(subBuckets === undefined ? {} : { subBuckets: { asked: subBuckets } }),
          },
        ],
      };
    }
    case 'listed':
      return changeOne(state, action.id, (d) => ({ ...d, listed: d.listed + action.keys, listedAll: action.last }));
    case 'progress':
      return changeOne(state, action.id, (d) => ({
        ...d,
        listed: action.listed,
        listedAll: action.listedAll,
        deleted: action.deleted,
        refused: action.refused,
        notBegun: action.notBegun,
        refusals: action.refusals,
      }));
    case 'deleted':
      return changeOne(state, action.id, (d) => ({ ...d, deleted: d.deleted + 1 }));
    case 'refused':
      return changeOne(state, action.id, (d) => {
        const known = d.refusals.find((refusal) => refusal.reason === action.reason);
        const refusals =
          known === undefined
            ? [...d.refusals, { reason: action.reason, count: 1 }]
            : d.refusals.map((refusal) => (refusal === known ? { ...refusal, count: refusal.count + 1 } : refusal));
        return { ...d, refused: d.refused + 1, refusals };
      });
    case 'skipped':
      return changeOne(state, action.id, (d) => ({ ...d, notBegun: d.notBegun + action.keys }));
    case 'cancelled':
      return changeOne(state, action.id, (d) => (d.running && !d.cancelled ? { ...d, cancelled: true } : d));
    case 'stopped':
      return changeOne(state, action.id, (d) => (d.stopped === undefined ? { ...d, stopped: action.reason } : d));
    case 'removed':
      return changeOne(state, action.id, (d) =>
        d.subBuckets === undefined
          ? d
          : { ...d, subBuckets: { ...d.subBuckets, removed: action.removed, kept: action.kept, keptWhy: action.keptWhy } },
      );
    case 'notRemoved':
      return changeOne(state, action.id, (d) =>
        d.subBuckets === undefined ? d : { ...d, subBuckets: { ...d.subBuckets, failed: action.reason } },
      );
    case 'over':
      return changeOne(state, action.id, (d) => (d.running ? { ...d, running: false } : d));
    case 'dismissed': {
      const deletions = state.deletions.filter((d) => d.running || !action.ids.includes(d.id));
      return deletions.length === state.deletions.length ? state : { deletions };
    }
  }
}

/**
 * A count as the deletions say it: digits in groups of three with a space
 * between them - "1 200", "5 000" - which reads the same in every language.
 */
export function countOf(n: number): string {
  return String(n).replace(/\B(?=(\d{3})+(?!\d))/g, ' ');
}

/** "1 object", "1 200 objects". */
export function objectsOf(n: number): string {
  return n === 1 ? '1 object' : `${countOf(n)} objects`;
}

/** "1 sub-bucket", "12 sub-buckets". */
export function subBucketsOf(n: number): string {
  return n === 1 ? '1 sub-bucket' : `${countOf(n)} sub-buckets`;
}

/** Why a sub-bucket stays, in words, by the reasons of the API (`SubBucketRemovalResult.reason`). */
const KEPT_WHY: Record<string, string> = {
  not_empty: 'it still holds objects, older versions or delete markers - a bucket that keeps versions keeps them',
  inner_kept: 'a sub-bucket inside it stays',
  own_policy: 'it has a policy of its own, which only whoever may delete sub-buckets removes',
  access_denied: 'you may not remove it',
  not_reached: 'it was not reached - delete again to go on',
  unavailable: 'it could not be reached just now - delete again to go on',
};

/** Why a sub-bucket stays, in words; a reason this console does not know, as it is. */
export function keptWhyOf(reason: string): string {
  return Object.hasOwn(KEPT_WHY, reason) ? (KEPT_WHY[reason] ?? reason) : reason;
}

/**
 * What became of the sub-buckets of a deletion, in a sentence, or undefined
 * for one without them: "2 sub-buckets removed; 1 kept: it still holds
 * objects...". Nothing is said of them when the objects were not all
 * deleted and nothing was asked of the server.
 */
export function subBucketsLineOf(deletion: Deletion): string | undefined {
  const subs = deletion.subBuckets;
  if (subs === undefined) {
    return undefined;
  }
  if (subs.failed !== undefined) {
    return `The sub-buckets were not removed: ${subs.failed}`;
  }
  if (subs.removed === undefined) {
    return deletion.running ? undefined : 'The sub-buckets were not removed: the deletion of their objects did not end.';
  }
  const parts = [`${subBucketsOf(subs.removed)} removed`];
  if ((subs.kept ?? 0) > 0) {
    const why = (subs.keptWhy ?? []).map((one) => (one.count === 1 ? keptWhyOf(one.reason) : `${keptWhyOf(one.reason)} (${countOf(one.count)})`));
    parts.push(`${countOf(subs.kept ?? 0)} kept${why.length === 0 ? '' : `: ${why.join('; ')}`}`);
  }
  return `${parts.join('; ')}.`;
}

/** Whether some sub-buckets of a deletion were not removed. */
function subBucketsLeft(deletion: Deletion): boolean {
  const subs = deletion.subBuckets;
  return subs !== undefined && (subs.failed !== undefined || subs.removed === undefined || (subs.kept ?? 0) > 0);
}

/** How many have been answered: deleted or refused. */
export function doneOf(deletion: Deletion): number {
  return deletion.deleted + deletion.refused;
}

/**
 * Of how many, as far as it is known: every key, once the listing has been
 * walked to its end; until then what the usage of the bucket said, or - when
 * more have been found than it said, or it said nothing - what was found,
 * which is a least.
 */
export function totalOf(deletion: Deletion): { count: number; atLeast: boolean } {
  if (deletion.listedAll) {
    return { count: deletion.listed, atLeast: false };
  }
  const { expected } = deletion;
  if (expected !== undefined && expected.count >= deletion.listed) {
    return expected;
  }
  return { count: deletion.listed, atLeast: true };
}

/**
 * The line of a deletion on its way: "Deleting 1 200 of 5 000 from photos",
 * with how many were not deleted so far. `withBucket` false leaves the
 * bucket out, for a page that names none.
 */
export function progressLineOf(deletion: Deletion, withBucket = true): string {
  const total = totalOf(deletion);
  const of = `${total.atLeast ? 'at least ' : ''}${countOf(total.count)}`;
  const parts = [`Deleting ${countOf(doneOf(deletion))} of ${of}${withBucket ? ` from ${deletion.bucket}` : ''}`];
  if (deletion.refused > 0) {
    parts.push(`${countOf(deletion.refused)} not deleted`);
  }
  if (deletion.cancelled) {
    parts.push('cancelling');
  }
  return parts.join(' · ');
}

/** Why some were not deleted, in one line: each reason with how many, the first reason first. */
export function reasonsOf(deletion: Deletion): string {
  return deletion.refusals
    .map((refusal) => (refusal.count === 1 ? refusal.reason : `${refusal.reason} (${countOf(refusal.count)} objects)`))
    .join('; ');
}

/** What is said of a deletion that is over: a title, and why some were not deleted. */
export interface Outcome {
  kind: 'success' | 'error' | 'info';
  title: string;
  detail?: string;
}

/**
 * How a deletion ended, in words: what was deleted, what was not and why,
 * what was cancelled or never begun - and, of every object of a bucket, that
 * an object stored while it ran may be left.
 */
export function outcomeOf(deletion: Deletion): Outcome {
  const { bucket, deleted, refused, notBegun } = deletion;
  const details: string[] = [];
  if (deletion.stopped !== undefined) {
    details.push(deletion.stopped);
  }
  if (refused > 0) {
    details.push(`Not deleted: ${reasonsOf(deletion)}`);
  }
  const subLine = subBucketsLineOf(deletion);
  if (subLine !== undefined) {
    details.push(subLine);
  }
  if (deletion.kind === 'all') {
    details.push('An object stored in the bucket while the deletion ran may be left.');
  }
  const detail = details.length === 0 ? undefined : details.join(' ');
  const notDeleted = refused > 0 ? `, ${countOf(refused)} not deleted` : '';
  if (deletion.cancelled) {
    const left = notBegun > 0 ? `, ${countOf(notBegun)} not begun` : '';
    return {
      kind: refused > 0 ? 'error' : 'info',
      title: `The deletion from ${bucket} was cancelled: ${objectsOf(deleted)} deleted${notDeleted}${left}`,
      detail,
    };
  }
  if (deletion.stopped !== undefined) {
    return {
      kind: 'error',
      title: `Deleted ${objectsOf(deleted)} from ${bucket}${notDeleted}, and stopped`,
      detail,
    };
  }
  if (refused > 0) {
    return {
      kind: 'error',
      title: `Deleted ${countOf(deleted)} of ${objectsOf(deleted + refused)} from ${bucket}: ${countOf(refused)} not deleted`,
      detail,
    };
  }
  const subs = deletion.subBuckets;
  if (subs !== undefined) {
    const removed = subs.removed ?? 0;
    return {
      kind: subBucketsLeft(deletion) ? 'error' : 'success',
      title:
        deletion.kind === 'all'
          ? `Deleted every object of ${bucket}: ${objectsOf(deleted)}, and ${subBucketsOf(removed)}`
          : `Deleted ${objectsOf(deleted)} and ${subBucketsOf(removed)} from ${bucket}`,
      detail,
    };
  }
  return {
    kind: 'success',
    title:
      deletion.kind === 'all'
        ? `Deleted every object of ${bucket}: ${objectsOf(deleted)}`
        : `Deleted ${objectsOf(deleted)} from ${bucket}`,
    detail,
  };
}
