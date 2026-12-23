import { useCallback, useEffect, useRef, useState } from 'react';

import { api, unwrap, type ObjectList } from '../api/client';

// The objects of one level of a bucket as the object browser reads them
// (PLAN BA.2): pages of the API, 1000 a request, read as far as the page of
// rows shown needs, and how many rows a page of the browser has.

/** How many objects the object browser asks for in one request: the most the contract answers. */
export const OBJECT_PAGE_LIMIT = 1000;

/** The sizes of a page of rows the object browser offers by name; "a number" and "all" besides. */
export const ROWS_CHOICES: readonly number[] = [50, 100, 300, 500, 700];

/** How many rows a page of the object browser has until another size is chosen. */
export const DEFAULT_ROWS = 100;

/** The most rows a page of a number chosen may have. */
export const MOST_ROWS_CHOSEN = 10_000;

/** How many rows a page of the object browser has: a number, or every row. */
export type RowsPerPage = number | 'all';

/** Where this browser keeps the size of a page of the object browser. */
export const ROWS_KEY = 'cactusfs.objects.rowsPerPage';

/**
 * The number of rows a typed text asks for: a whole number from 1 to
 * MOST_ROWS_CHOSEN, in digits and nothing else; undefined for anything else.
 */
export function rowsChoiceOf(typed: string): number | undefined {
  const text = typed.trim();
  if (!/^\d{1,6}$/.test(text)) {
    return undefined;
  }
  const n = Number(text);
  return n >= 1 && n <= MOST_ROWS_CHOSEN ? n : undefined;
}

/** A size of a page as kept: "all", or a number as rowsChoiceOf reads it; DEFAULT_ROWS for anything else. */
export function rowsOfKept(kept: string | null): RowsPerPage {
  if (kept === 'all') {
    return 'all';
  }
  return (kept === null ? undefined : rowsChoiceOf(kept)) ?? DEFAULT_ROWS;
}

/** The size of a page this browser keeps, or DEFAULT_ROWS where it keeps none or cannot be read. */
export function readRowsPerPage(): RowsPerPage {
  try {
    return rowsOfKept(window.localStorage.getItem(ROWS_KEY));
  } catch {
    return DEFAULT_ROWS;
  }
}

/** Keeps the size of a page in this browser, where it can be kept. */
export function rememberRowsPerPage(rows: RowsPerPage): void {
  try {
    window.localStorage.setItem(ROWS_KEY, String(rows));
  } catch {
    // Not kept, then: the next visit has the default.
  }
}

/** Where a page of rows begins and ends in the whole list: `end` is past its last row, Infinity for "all". */
export interface PageBounds {
  start: number;
  end: number;
}

/** The rows of page `page` (from 0) of pages of `rows` rows. */
export function boundsOf(page: number, rows: RowsPerPage): PageBounds {
  return rows === 'all' ? { start: 0, end: Number.POSITIVE_INFINITY } : { start: page * rows, end: (page + 1) * rows };
}

/** How many pages `count` rows make: 1 at least, and 1 for "all". */
export function pageCountOf(count: number, rows: RowsPerPage): number {
  return rows === 'all' ? 1 : Math.max(1, Math.ceil(count / rows));
}

/**
 * The page shown of the page asked for: the last there is once every row is
 * read and the one asked for is past it - after a deletion, or a larger
 * size of page; the one asked for until then.
 */
export function pageShownOf(asked: number, count: number, rows: RowsPerPage, allRead: boolean): number {
  return allRead ? Math.min(asked, pageCountOf(count, rows) - 1) : asked;
}

/** What decides whether the next page of objects is read now. */
export interface ReadNeed {
  /** How many rows of the level are known: sub-buckets, folders and objects. */
  rows: number;
  /** Past the last row of the page shown; Infinity for "all". */
  end: number;
  /** Whether a page of objects follows those read. */
  more: boolean;
  /** Whether a page of objects is being read, or the first read again. */
  reading: boolean;
  /** Whether the last read failed: then the user asks again, not this. */
  failed: boolean;
  /** Whether the sub-buckets of the level are not all in yet: they fill rows too. */
  subBucketsComing: boolean;
  /**
   * Whether an object the address names (`open=`, PLAN BB.4) is looked for
   * and not found yet: it is read on for until it is, the page shown full
   * or not.
   */
  seeking?: boolean;
}

/**
 * Whether the object browser reads the next page of objects by itself: the
 * page shown is not full - or an object the address names is not found yet -
 * more follow, nothing is being read, the last read did not fail, and the
 * sub-buckets, which come first, are in.
 */
export function readsMoreObjects(need: ReadNeed): boolean {
  return (
    need.more &&
    !need.reading &&
    !need.failed &&
    !need.subBucketsComing &&
    (need.rows < need.end || need.seeking === true)
  );
}

/** The page, from 0, that holds the row at `index` (from 0) in pages of `rows` rows. */
export function pageOfRow(index: number, rows: RowsPerPage): number {
  return rows === 'all' ? 0 : Math.floor(index / rows);
}

/**
 * Whether key `a` comes after key `b` in the order a listing gives keys:
 * that of their bytes in UTF-8, which is the order of their code points -
 * not that of JavaScript's strings, whose UTF-16 units put U+E000-U+FFFF
 * after the characters beyond U+FFFF.
 */
export function sortsAfter(a: string, b: string): boolean {
  const left = [...a];
  const right = [...b];
  const shorter = Math.min(left.length, right.length);
  for (let i = 0; i < shorter; i++) {
    const x = left[i]?.codePointAt(0) ?? 0;
    const y = right[i]?.codePointAt(0) ?? 0;
    if (x !== y) {
      return x > y;
    }
  }
  return left.length > right.length;
}

/** An object as a listing has it. */
export type ObjectSummary = ObjectList['objects'][number];

/** The objects and folders of a level read so far, from its first page. */
export interface ObjectsRead {
  /** The objects, in the order the pages listed them. */
  objects: ObjectSummary[];
  /** The folders (common prefixes), each once, in the order the pages listed them. */
  prefixes: string[];
  /** Whether the listing says who uploaded its objects and how often they were downloaded. */
  accessIncluded: boolean;
  /** The continuation token of the page after those read; undefined once the last is read. */
  next: string | undefined;
  /** How many pages were read. */
  pages: number;
}

/** What was read with the page after it. */
export function withPage(read: ObjectsRead | undefined, page: ObjectList): ObjectsRead {
  const known = new Set(read?.prefixes ?? []);
  return {
    objects: [...(read?.objects ?? []), ...page.objects],
    prefixes: [...(read?.prefixes ?? []), ...page.common_prefixes.filter((p) => !known.has(p))],
    accessIncluded: page.access_included,
    next: page.truncated ? page.next_continuation_token : undefined,
    pages: (read?.pages ?? 0) + 1,
  };
}

/** The objects of a level as far as they were read, and how to read on. */
export interface ObjectPages {
  /** What was read; undefined until the first page is in. */
  read: ObjectsRead | undefined;
  /** True until the first read has ended. */
  loading: boolean;
  /** True while the next page is asked for. */
  readingMore: boolean;
  /** Why the last read failed, or null: what was read before stays. */
  error: unknown;
  /** Asks for the page after those read; nothing while another read is on its way. */
  readMore: () => void;
  /**
   * Reads again from the first page, as many pages as were read: what is
   * shown stays until they are in. It never changes between renders.
   */
  reload: () => void;
}

interface PagesState {
  /** The bucket and prefix it is of. */
  of: string;
  read: ObjectsRead | undefined;
  loading: boolean;
  readingMore: boolean;
  error: unknown;
}

/** Reads one page of a level of a bucket: 1000 objects at most, with who uploaded and downloaded them. */
function readObjectPage(bucket: string, prefix: string, token: string | undefined, signal: AbortSignal): Promise<ObjectList> {
  return unwrap(
    api.GET('/buckets/{bucket}/objects', {
      params: {
        path: { bucket },
        query: {
          prefix: prefix === '' ? undefined : prefix,
          delimiter: '/',
          continuation_token: token,
          limit: OBJECT_PAGE_LIMIT,
          // Who uploaded each object and how often it was downloaded, with
          // the listing: the API says whether the caller may see it.
          access: true,
        },
      },
      signal,
    }),
  );
}

/**
 * Reads the objects of one level of a bucket (`delimiter` `/`) a page of
 * OBJECT_PAGE_LIMIT after another: the first at once, each further one when
 * `readMore` asks. With `active` false nothing is read - while a search is
 * shown - and turned on again it reads from the first page. One read at a
 * time: a read again gives up the one on its way.
 */
export function useObjectPages(bucket: string, prefix: string, active: boolean): ObjectPages {
  const of = `${bucket}\n${prefix}`;
  const [state, setState] = useState<PagesState>({ of, read: undefined, loading: true, readingMore: false, error: null });
  const [round, setRound] = useState(0);
  // The read on its way, if one is.
  const inflight = useRef<AbortController | null>(null);
  // How many pages the next read from the first reads: as many as were read, when it is a read again.
  const depth = useRef(1);
  const current: PagesState =
    state.of === of ? state : { of, read: undefined, loading: true, readingMore: false, error: null };
  const pagesRead = useRef(0);
  useEffect(() => {
    pagesRead.current = current.read?.pages ?? 0;
  });

  useEffect(() => {
    const pages = depth.current;
    depth.current = 1;
    if (!active) {
      return undefined;
    }
    inflight.current?.abort();
    const controller = new AbortController();
    inflight.current = controller;
    void (async () => {
      let read: ObjectsRead | undefined;
      try {
        do {
          read = withPage(read, await readObjectPage(bucket, prefix, read?.next, controller.signal));
        } while (read.next !== undefined && read.pages < pages);
      } catch (error) {
        if (inflight.current === controller) {
          inflight.current = null;
          setState((before) => ({
            of,
            read: before.of === of ? before.read : undefined,
            loading: false,
            readingMore: false,
            error,
          }));
        }
        return;
      }
      if (inflight.current === controller) {
        inflight.current = null;
        setState({ of, read, loading: false, readingMore: false, error: null });
      }
    })();
    return () => {
      controller.abort();
      if (inflight.current === controller) {
        inflight.current = null;
      }
    };
  }, [bucket, prefix, of, active, round]);

  useEffect(
    () => () => {
      inflight.current?.abort();
    },
    [],
  );

  const { read } = current;
  const readMore = useCallback(() => {
    const token = read?.next;
    if (!active || token === undefined || inflight.current !== null) {
      return;
    }
    const controller = new AbortController();
    inflight.current = controller;
    setState((before) => (before.of === of ? { ...before, readingMore: true, error: null } : before));
    readObjectPage(bucket, prefix, token, controller.signal).then(
      (page) => {
        if (inflight.current === controller) {
          inflight.current = null;
          setState((before) =>
            before.of === of ? { ...before, read: withPage(before.read, page), readingMore: false, error: null } : before,
          );
        }
      },
      (error: unknown) => {
        if (inflight.current === controller) {
          inflight.current = null;
          setState((before) => (before.of === of ? { ...before, readingMore: false, error } : before));
        }
      },
    );
  }, [bucket, prefix, of, active, read]);

  const reload = useCallback(() => {
    depth.current = Math.max(1, pagesRead.current);
    setRound((n) => n + 1);
  }, []);

  return { read, loading: current.loading, readingMore: current.readingMore, error: current.error, readMore, reload };
}
