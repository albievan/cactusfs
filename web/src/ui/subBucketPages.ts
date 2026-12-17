import { createContext, useCallback, useContext, useEffect, useRef, useState } from 'react';

import { api, unwrap, type SubBucketPage, type SubBucketSettings, type SubBucketSummary } from '../api/client';
import { useLoad } from './hooks';
import { refused } from './sections';

/**
 * The most levels a sub-bucket can have (ADR-0039, `bucket.MaxSubBucketDepth`):
 * the ceiling of the deployment's setting, and what the console goes by when
 * the setting cannot be read - the API then decides.
 */
export const MAX_SUB_BUCKET_DEPTH = 15;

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
 * What a path a sub-bucket can hold sub-buckets at is: 1 to 14 segments.
 * It must be the `pattern` of `SubBucketParentValue` in
 * `api/openapi/admin.yaml`, character for character - subBucketPages.test.ts
 * reads the contract and compares.
 */
export const SUB_BUCKET_PARENT_PATTERN = '^[a-z0-9]([a-z0-9-]*[a-z0-9])?(/[a-z0-9]([a-z0-9-]*[a-z0-9])?){0,13}$';

const PARENT_PATH = new RegExp(SUB_BUCKET_PARENT_PATTERN);

/**
 * The sub-bucket whose sub-buckets are those of a level of the object
 * browser: "" at the top of the bucket, `a/b` under the prefix `a/b/`.
 * Undefined for a prefix no sub-bucket can be - one not ending in a slash,
 * with an empty segment or a name no sub-bucket can have, or 15 levels
 * deep: nothing is asked of the API for it. Whether `a/b` is a sub-bucket
 * is the API's to say (404 `NoSuchSubBucket` when it is not).
 */
export function parentOfPrefix(prefix: string): string | undefined {
  if (prefix === '') {
    return '';
  }
  if (!prefix.endsWith('/')) {
    return undefined;
  }
  const path = prefix.slice(0, -1);
  return PARENT_PATH.test(path) ? path : undefined;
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
   * The deployment's maximum depth (`GET /settings/sub-buckets`), or
   * undefined while it is read and when it could not be: the API then
   * decides, and the console offers what the contract allows.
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
    maxDepth: loaded.data?.max_depth,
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

  const loadMore = useCallback(() => {
    if (page === undefined || next === undefined) {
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
          setFurther({ of: page, items: [...before, ...answer.items], next: answer.next_start_after });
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
  }, [bucket, prefix, limit, parent, page, next, items]);

  const { reload: reloadFirst } = first;
  const reload = useCallback(() => {
    asking.current?.abort();
    asking.current = null;
    setLoadingMore(false);
    setMoreError(null);
    reloadFirst();
  }, [reloadFirst]);

  return {
    items,
    loading: first.loading,
    error: first.error,
    more: next !== undefined,
    loadingMore,
    moreError,
    loadMore,
    reload,
  };
}
