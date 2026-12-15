import { useCallback, useEffect, useRef, useState } from 'react';

import { api, unwrap, type SubBucketPage, type SubBucketSummary } from '../api/client';
import { useLoad } from './hooks';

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
 * The whole path of a sub-bucket a page listed under `parent`. A node of a
 * release before nesting answers no `path`: its sub-buckets are of the
 * first level, and the name is the path.
 */
export function pathOf(summary: { name: string; path?: string }, parent: string): string {
  return summary.path ?? childPath(parent, summary.name);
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
 */
export function readSubBucketPage(bucket: string, ask: SubBucketPageAsk, signal?: AbortSignal): Promise<SubBucketPage> {
  return unwrap(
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
}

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
}

async function readSubBucketDepth(signal: AbortSignal): Promise<number | undefined> {
  try {
    const settings = await unwrap(api.GET('/settings/sub-buckets', { signal }));
    return settings.max_depth;
  } catch {
    // Refused, below level 12 or not answered: the API decides each change.
    return undefined;
  }
}

/** Reads the deployment's maximum depth of sub-buckets, once. */
export function useSubBucketDepth(): SubBucketDepth {
  const loaded = useLoad(readSubBucketDepth);
  return { maxDepth: loaded.data, loading: loaded.loading };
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
 * sub-buckets inside that one are read (ADR-0039).
 */
export function useSubBucketPages(
  bucket: string,
  prefix: string,
  limit = SUB_BUCKET_PAGE_SIZE,
  parent = '',
): SubBucketPages {
  const load = useCallback(
    (signal: AbortSignal) => readSubBucketPage(bucket, { parent, prefix, limit }, signal),
    [bucket, prefix, limit, parent],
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
