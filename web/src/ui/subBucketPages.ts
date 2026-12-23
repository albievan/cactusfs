import { createContext, useCallback, useContext, useEffect, useRef, useState } from 'react';

import { api, ApiError, unwrap, type SubBucketPage, type SubBucketSettings, type SubBucketSummary } from '../api/client';
import { useLoad } from './hooks';
import { refused } from './sections';

/**
 * The deepest a set depth of sub-buckets can be (ADR-0039,
 * `bucket.MaxSubBucketDepth`): the ceiling of a depth set as a number, and
 * what the console goes by when the setting cannot be read - the API then
 * decides. With no limit (ADR-0047) sub-buckets go deeper, as far as
 * MAX_SUB_BUCKET_PATH_BYTES holds.
 */
export const MAX_SUB_BUCKET_DEPTH = 15;

/**
 * The most bytes the path of a sub-bucket can have (ADR-0047,
 * `bucket.MaxSubBucketPathBytes`): 15 x 63 + 14, the bound of a deployment
 * with no limit of depth. Names are of ASCII letters, digits and hyphens, so
 * a path has as many bytes as characters.
 */
export const MAX_SUB_BUCKET_PATH_BYTES = 959;

/**
 * The most bytes the path of a sub-bucket that holds sub-buckets can have
 * (ADR-0047, `bucket.MaxSubBucketParentBytes`, the `maxLength` of
 * `SubBucketParentValue`): room is left for `/` and a name of one character.
 */
export const MAX_SUB_BUCKET_PARENT_BYTES = MAX_SUB_BUCKET_PATH_BYTES - 2;

/**
 * The deepest a transformation's target sub-bucket can be (ADR-0045,
 * `target_sub_bucket` of the contract): 14 levels, whatever the deployment's
 * depth. Their document is replicated, and is not deepened by a deployment
 * without a limit (ADR-0047).
 */
export const MAX_TARGET_SUB_BUCKET_DEPTH = 14;

/**
 * How many levels a sub-bucket may be made at, as the console goes by it:
 * the setting's `max_depth`, or Infinity when it says `unlimited` (ADR-0047;
 * `max_depth` then reads 15) - a path then has only its bytes as its bound.
 */
export function depthLimitOf(settings: SubBucketSettings): number {
  return settings.unlimited === true ? Number.POSITIVE_INFINITY : settings.max_depth;
}

/**
 * Whether sub-buckets can be made inside `parent` under a limit of depth
 * (`depthLimitOf`): its depth is below the limit, and its path leaves room
 * for one more level (MAX_SUB_BUCKET_PARENT_BYTES). The API decides; this
 * only chooses what is offered.
 */
export function canHoldSubBuckets(parent: string, limit: number): boolean {
  return depthOf(parent) < limit && parent.length <= MAX_SUB_BUCKET_PARENT_BYTES;
}

/** How many levels a path of sub-buckets has: `a/b/c` is 3, the bucket itself ("") 0. */
export function depthOf(path: string): number {
  return path === '' ? 0 : path.split('/').length;
}

/** The path a parent's child of this name has: `a/b` for `b` in `a`. */
export function childPath(parent: string, name: string): string {
  return parent === '' ? name : `${parent}/${name}`;
}

/**
 * The whole path of a sub-bucket a page listed. A node of a release before
 * nesting (before metadata level 12) answers no `path` and ignores
 * `parent`: what it lists are always the first level, where the name is
 * the path. `readSubBucketPage` refuses such a page for any other level
 * (`OlderNodeNesting`), so the name stands for the path only at the first.
 */
export function pathOf(summary: { name: string; path?: string }): string {
  return summary.path ?? summary.name;
}

/**
 * What reading the sub-buckets inside a sub-bucket fails with when the node
 * that answered is of a release before nesting: it ignored `parent` and
 * listed the first level, without a `path` - children that are not there.
 */
export class OlderNodeNesting extends Error {
  constructor(parent: string) {
    super(
      `The sub-buckets inside ${parent} cannot be read from the node that answered: it is of an older release, without sub-buckets inside sub-buckets (metadata level 12); try again.`,
    );
    this.name = 'OlderNodeNesting';
  }
}

/** What one page of sub-buckets is asked with, beyond the bucket. */
export interface SubBucketPageAsk {
  /** The sub-bucket whose children are listed; "" for the first level. */
  parent: string;
  /** Only names beginning with this; "" for every name. */
  prefix: string;
  /** The `next_start_after` of the page before; undefined for the first page. */
  startAfter?: string;
  limit: number;
}

/**
 * Reads one page of the sub-buckets of a bucket, or of one of its
 * sub-buckets, through `GET /buckets/{bucket}/subbucket-pages` - the only
 * listing of sub-buckets the console uses. What is left out is not sent.
 * A page inside a sub-bucket whose items have no `path` came from a node
 * of an older release, which listed the first level instead: it fails with
 * `OlderNodeNesting` rather than show those as children. (An empty page
 * from such a node cannot be told from an empty sub-bucket.)
 */
export async function readSubBucketPage(bucket: string, ask: SubBucketPageAsk, signal?: AbortSignal): Promise<SubBucketPage> {
  const page = await unwrap(
    api.GET('/buckets/{bucket}/subbucket-pages', {
      params: {
        path: { bucket },
        query: {
          limit: ask.limit,
          ...(ask.parent === '' ? {} : { parent: ask.parent }),
          ...(ask.prefix === '' ? {} : { prefix: ask.prefix }),
          ...(ask.startAfter === undefined ? {} : { start_after: ask.startAfter }),
        },
      },
      signal,
    }),
  );
  if (ask.parent !== '' && page.items.some((item: { path?: string }) => item.path === undefined)) {
    throw new OlderNodeNesting(ask.parent);
  }
  return page;
}

/**
 * What a path a sub-bucket can hold sub-buckets at is: segments joined by
 * `/`, at most MAX_SUB_BUCKET_PARENT_BYTES in all (ADR-0047). It must be the
 * `pattern` of `SubBucketParentValue` in `api/openapi/admin.yaml`, character
 * for character - subBucketPages.test.ts reads the contract and compares.
 */
export const SUB_BUCKET_PARENT_PATTERN = '^[a-z0-9]([a-z0-9-]*[a-z0-9])?(/[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$';

const PARENT_PATH = new RegExp(SUB_BUCKET_PARENT_PATTERN);

/** The longest a sub-bucket's name can be. */
export const MAX_SUB_BUCKET_NAME_LENGTH = 63;

const SUB_BUCKET_NAME = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/;

/**
 * Whether a name can name a sub-bucket, by the node's rule
 * (`ValidateSubBucketName`, part of the replicated format): 1 to 63
 * lower-case letters, digits and hyphens, neither first nor last a hyphen.
 * A folder whose name cannot is never a sub-bucket (PLAN BF.1); one whose
 * name can may be one or not - only the API says which are.
 */
export function canNameSubBucket(name: string): boolean {
  return name.length <= MAX_SUB_BUCKET_NAME_LENGTH && SUB_BUCKET_NAME.test(name);
}

/**
 * The sub-bucket whose sub-buckets are those of a level of the object
 * browser: "" at the top of the bucket, `a/b` under the prefix `a/b/`.
 * Undefined for a prefix no sub-bucket can be - one not ending in a slash,
 * with an empty segment or a name no sub-bucket can have, or longer than
 * MAX_SUB_BUCKET_PARENT_BYTES: nothing is asked of the API for it. Whether
 * `a/b` is a sub-bucket is the API's to say (404 `NoSuchSubBucket` when it
 * is not), as is how deep one can be on this deployment.
 */
export function parentOfPrefix(prefix: string): string | undefined {
  if (prefix === '') {
    return '';
  }
  if (!prefix.endsWith('/')) {
    return undefined;
  }
  const path = prefix.slice(0, -1);
  // The length first: the pattern is never tried on a longer prefix.
  return path.length <= MAX_SUB_BUCKET_PARENT_BYTES && PARENT_PATH.test(path) ? path : undefined;
}

/**
 * The most bytes the name of one sub-bucket can have (`maxLength` of
 * `SubBucketNameValue` in the contract): one segment of a path.
 */
export const MAX_SUB_BUCKET_NAME_BYTES = 63;

/**
 * Whether `path` is a path of one or more sub-bucket names joined by `/`, as
 * the console checks one: what `parentOfPrefix` accepts of `path/`, every
 * name at most MAX_SUB_BUCKET_NAME_BYTES. "" is not one. A transformation's
 * `target_prefix` and `target_suffix` (PLAN Goal AQ) are checked so while
 * they are typed; the API judges again, and decides the bound of their
 * whole path and the depth.
 */
export function isSubBucketPath(path: string): boolean {
  return (
    path !== '' &&
    parentOfPrefix(`${path}/`) === path &&
    path.split('/').every((name) => name.length <= MAX_SUB_BUCKET_NAME_BYTES)
  );
}

/**
 * The sub-bucket name a folder of a level is, when it can be one: the
 * listing's common prefix `<parent>/<name>/` (or `<name>/` at the top), whose
 * path is one `parentOfPrefix` accepts - the console's check of a path of
 * sub-buckets - and whose last segment has at most 63 bytes. Undefined for a
 * prefix of another level and for a folder no sub-bucket can be named after
 * (upper case, a dot, an underscore, too long). The API judges again when
 * the folder is made a sub-bucket.
 */
export function folderNameOf(commonPrefix: string, parent: string): string | undefined {
  const above = parent === '' ? '' : `${parent}/`;
  if (!commonPrefix.startsWith(above)) {
    return undefined;
  }
  const path = parentOfPrefix(commonPrefix);
  if (path === undefined || path === '') {
    return undefined;
  }
  const name = path.slice(above.length);
  return name !== '' && !name.includes('/') && name.length <= MAX_SUB_BUCKET_NAME_BYTES ? name : undefined;
}

/** The folders of one level of a bucket, as the first page of its listing has them. */
export interface LevelFolders {
  /** The names of the folders that can be sub-buckets, in the order the listing gave them (name order). */
  names: string[];
  /** Whether the listing went on beyond the page read: there may be more folders. */
  truncated: boolean;
}

/**
 * How many keys and folders the one page of a level's listing asks for: the
 * most the contract answers. Only that page is read for folders.
 */
export const FOLDER_PAGE_SIZE = 1000;

/**
 * Reads the folders of a level of a bucket - "" for the top, a sub-bucket's
 * path for those inside it - from the first page of
 * `GET /buckets/{bucket}/objects` with the delimiter `/`: its common
 * prefixes whose names could be sub-buckets (`folderNameOf`). A folder is
 * made by uploads; whether it is a sub-bucket is for the caller to compare
 * with the sub-buckets listed. Who may list the bucket is the API's to say.
 */
export async function readLevelFolders(bucket: string, parent: string, signal?: AbortSignal): Promise<LevelFolders> {
  const prefix = parent === '' ? '' : `${parent}/`;
  const page = await unwrap(
    api.GET('/buckets/{bucket}/objects', {
      params: {
        path: { bucket },
        query: { ...(prefix === '' ? {} : { prefix }), delimiter: '/', limit: FOLDER_PAGE_SIZE },
      },
      signal,
    }),
  );
  const names: string[] = [];
  for (const common of page.common_prefixes) {
    const name = folderNameOf(common, parent);
    if (name !== undefined && !names.includes(name)) {
      names.push(name);
    }
  }
  return { names, truncated: page.truncated };
}

/**
 * The folders of a level that are not sub-buckets: those not among the
 * sub-buckets read, beginning with `filter`. Sub-buckets are read a page at
 * a time in name order, so while more follow (`more`) a folder named after
 * the last one read may be a sub-bucket not read yet: it is left out until
 * they are.
 */
export function unregisteredFolders(
  folders: readonly string[],
  registered: readonly { name: string }[],
  more: boolean,
  filter = '',
): string[] {
  const known = new Set(registered.map((one) => one.name));
  const last = registered.at(-1)?.name;
  return folders.filter(
    (name) => !known.has(name) && name.startsWith(filter) && (!more || (last !== undefined && name < last)),
  );
}

/**
 * Makes a folder a sub-bucket, with no policy of its own, through the call
 * the form "Create a sub-bucket" makes: `PUT
 * /buckets/{bucket}/subbuckets/{name}` with `If-None-Match: *`, create
 * only. Its objects stay where they are. One that is a sub-bucket already
 * (`SubBucketExists`, 412 - or 409 from a node that answers so) counts as
 * made: it is never replaced. Any other refusal is thrown, for the caller to
 * say.
 */
export async function makeFolderSubBucket(bucket: string, path: string): Promise<void> {
  try {
    await unwrap(
      api.PUT('/buckets/{bucket}/subbuckets/{name}', {
        params: { path: { bucket, name: path }, header: { 'If-None-Match': '*' } },
        body: {},
        bodySerializer: () => '{}',
      }),
    );
  } catch (error) {
    if (isSubBucketThere(error)) {
      return;
    }
    throw error;
  }
}

/** Whether a creation was refused because the sub-bucket is there already. */
function isSubBucketThere(error: unknown): boolean {
  return (
    error instanceof ApiError &&
    (error.problem.status === 412 || error.problem.status === 409) &&
    error.problem.code === 'SubBucketExists'
  );
}

/**
 * Told when a sub-bucket was made or deleted from a part of a screen, so
 * that another part of it that lists sub-buckets reads them again - the
 * object browser lists those of its level as folders. Outside a provider
 * nobody is told.
 */
export const SubBucketsChanged = createContext<() => void>(() => undefined);

/** What to call once a sub-bucket was made or deleted. */
export function useSubBucketsChanged(): () => void {
  return useContext(SubBucketsChanged);
}

/**
 * Whether the deployment's depth of sub-buckets is known: `loading` until
 * `GET /settings/sub-buckets` answered; `read` when it answered 200;
 * `refused` when it answered 403 - the caller may not read the setting,
 * which says nothing of the metadata level; `unavailable` for any other
 * failure - 503 below metadata level 12, 404 from a node of an older
 * release, no answer - when a target sub-bucket may not be kept.
 */
export type SubBucketDepthState = 'loading' | 'read' | 'refused' | 'unavailable';

/** What the console knows of how deep sub-buckets may nest. */
export interface SubBucketDepth {
  /**
   * The deployment's maximum depth (`GET /settings/sub-buckets`, read by
   * `depthLimitOf`): Infinity when it has no limit (ADR-0047), undefined
   * while it is read and when it could not be - the API then decides, and
   * the console offers what the contract allows.
   */
  maxDepth: number | undefined;
  /** True until the setting was answered. */
  loading: boolean;
  /** Whether it was read, and if not why not. */
  state: SubBucketDepthState;
  /** Why it could not be read, or null. */
  error: unknown;
  /** Asks for the setting again. */
  reload: () => void;
}

function readSubBucketDepth(signal: AbortSignal): Promise<SubBucketSettings> {
  return unwrap(api.GET('/settings/sub-buckets', { signal }));
}

/** Reads the deployment's maximum depth of sub-buckets, once. */
export function useSubBucketDepth(): SubBucketDepth {
  const loaded = useLoad(readSubBucketDepth);
  const state: SubBucketDepthState =
    loaded.data !== undefined
      ? 'read'
      : loaded.loading
        ? 'loading'
        : refused(loaded.error)
          ? 'refused'
          : 'unavailable';
  return {
    maxDepth: loaded.data === undefined ? undefined : depthLimitOf(loaded.data),
    loading: loaded.loading,
    state,
    error: loaded.error,
    reload: loaded.reload,
  };
}

/**
 * How many sub-buckets the console asks for a page at a time. A bucket may
 * have any number of them (ADR-0043); the contract answers at most 1000 a
 * page, and a list a person reads needs fewer.
 */
export const SUB_BUCKET_PAGE_SIZE = 100;

/** How long a filter waits after the last key typed before the API is asked for its names. */
export const SUB_BUCKET_FILTER_DELAY_MS = 250;

/**
 * The value as it was once it stopped changing for `delay` milliseconds:
 * what is typed into a filter asks the API once, not at every key.
 */
export function useDebounced<T>(value: T, delay = SUB_BUCKET_FILTER_DELAY_MS): T {
  const [settled, setSettled] = useState(value);
  useEffect(() => {
    const timer = setTimeout(() => {
      setSettled(value);
    }, delay);
    return () => {
      clearTimeout(timer);
    };
  }, [value, delay]);
  return settled;
}

/** The sub-buckets of a bucket as far as they were read, a page at a time. */
export interface SubBucketPages {
  /** Those read so far, in name order; undefined until the first page is read. */
  items: SubBucketSummary[] | undefined;
  /** True until the first page has been answered. */
  loading: boolean;
  /** Why the first page could not be read, or null. */
  error: unknown;
  /** Whether more follow those read: a page without `next_start_after` is the last. */
  more: boolean;
  /** How many pages were read: the first and those after it. */
  pages: number;
  /**
   * True while the list is read again from its first page: what is shown is
   * still the earlier read, and no page after it is asked for.
   */
  reloading: boolean;
  /** True while the next page is asked for. */
  loadingMore: boolean;
  /** Why the next page could not be read, or null. */
  moreError: unknown;
  /** Asks for the page after those read. */
  loadMore: () => void;
  /** Reads the list again from its first page. */
  reload: () => void;
}

/** What was read after the first page, and of which first page. */
interface Further {
  of: SubBucketPage;
  items: SubBucketSummary[];
  next: string | undefined;
  /** The pages read, the first included. */
  pages: number;
}

/**
 * Reads the sub-buckets of a bucket whose names begin with `prefix` through
 * `GET /buckets/{bucket}/subbucket-pages`, the first page at once and each
 * further one when it is asked for. Who is shown which is the API's to say;
 * a page may hold fewer than asked and still be followed by another. A new
 * prefix, or reading again, starts from the first page. With `parent` the
 * sub-buckets inside that one are read (ADR-0039). With `ask` false
 * nothing is asked and the list is empty: for a level that cannot hold
 * sub-buckets.
 */
export function useSubBucketPages(
  bucket: string,
  prefix: string,
  limit = SUB_BUCKET_PAGE_SIZE,
  parent = '',
  ask = true,
): SubBucketPages {
  const load = useCallback(
    (signal: AbortSignal): Promise<SubBucketPage> =>
      ask ? readSubBucketPage(bucket, { parent, prefix, limit }, signal) : Promise.resolve({ items: [] }),
    [bucket, prefix, limit, parent, ask],
  );
  const first = useLoad(load);
  // The pages after the first, kept with the first page they follow: once
  // that is read again, or for another prefix, they are no longer shown.
  const [further, setFurther] = useState<Further | null>(null);
  const [loadingMore, setLoadingMore] = useState(false);
  const [moreError, setMoreError] = useState<unknown>(null);
  const asking = useRef<AbortController | null>(null);
  // The first page that was being shown when the list was asked to be read
  // again: while it is still the one shown, the new read is not in.
  const [reloadedFrom, setReloadedFrom] = useState<SubBucketPage | undefined>(undefined);
  useEffect(
    () => () => {
      asking.current?.abort();
    },
    [],
  );

  const page = first.data;
  const current = further !== null && further.of === page ? further : null;
  const items = page === undefined ? undefined : current === null ? page.items : current.items;
  const next = page === undefined ? undefined : current === null ? page.next_start_after : current.next;
  const pages = page === undefined ? 0 : current === null ? 1 : current.pages;
  const reloading = page !== undefined && page === reloadedFrom && first.error === null;

  const loadMore = useCallback(() => {
    if (page === undefined || next === undefined || reloading) {
      return;
    }
    asking.current?.abort();
    const controller = new AbortController();
    asking.current = controller;
    const before = items ?? [];
    setLoadingMore(true);
    setMoreError(null);
    readSubBucketPage(bucket, { parent, prefix, limit, startAfter: next }, controller.signal).then(
      (answer) => {
        if (asking.current === controller) {
          setFurther({ of: page, items: [...before, ...answer.items], next: answer.next_start_after, pages: pages + 1 });
          setLoadingMore(false);
        }
      },
      (error: unknown) => {
        if (asking.current === controller) {
          setMoreError(error);
          setLoadingMore(false);
        }
      },
    );
  }, [bucket, prefix, limit, parent, page, next, items, pages, reloading]);

  const { reload: reloadFirst } = first;
  const reload = useCallback(() => {
    asking.current?.abort();
    asking.current = null;
    setLoadingMore(false);
    setMoreError(null);
    setReloadedFrom(page);
    reloadFirst();
  }, [reloadFirst, page]);

  return {
    items,
    loading: first.loading,
    error: first.error,
    more: next !== undefined,
    pages,
    reloading,
    loadingMore,
    moreError,
    loadMore,
    reload,
  };
}
