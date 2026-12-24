import { useCallback, useMemo, useState } from 'react';

import { api, unwrap, type PrefixCount } from '../api/client';
import { useLoad } from './hooks';

// How many objects and sub-buckets are under the rows of the object browser
// (PLAN BC.3), as POST /buckets/{bucket}/counts says.

/** The most prefixes one request counts under: the contract's most. */
export const MOST_PREFIXES_A_REQUEST = 1000;

/**
 * What a cell of the Objects or the Sub-buckets column says of a count: the
 * number, "N+" when the API could not count to the end in the time of a
 * request, and "-" when the caller may not list there.
 */
export function countLabel(count: number, complete: boolean, refused: boolean): string {
  if (refused) {
    return '-';
  }
  const figure = count.toLocaleString('en');
  return complete ? figure : `${figure}+`;
}

/** What is said in words, for a title, of a count. */
export function countHint(what: string, count: PrefixCount | undefined): string | undefined {
  if (count === undefined) {
    return undefined;
  }
  if (count.refused === true) {
    return `You may not list here: the ${what} are not counted`;
  }
  return count.complete ? undefined : `At least this many ${what}: not all could be counted in the time of a request`;
}

/** Splits prefixes into the requests that ask for them, at most MOST_PREFIXES_A_REQUEST each. */
export function batchesOf(prefixes: readonly string[]): string[][] {
  const batches: string[][] = [];
  for (let i = 0; i < prefixes.length; i += MOST_PREFIXES_A_REQUEST) {
    batches.push(prefixes.slice(i, i + MOST_PREFIXES_A_REQUEST));
  }
  return batches;
}

/** Asks the API for the counts under one batch of prefixes. */
export type AskCounts = (batch: string[], signal: AbortSignal) => Promise<{ counts: PrefixCount[] }>;

/** Asks POST /buckets/{bucket}/counts for the counts under one batch of prefixes of a bucket. */
function askingTheApi(bucket: string): AskCounts {
  return (batch, signal) => unwrap(api.POST('/buckets/{bucket}/counts', { params: { path: { bucket } }, body: { prefixes: batch }, signal }));
}

/**
 * Reads the counts under prefixes, a request of at most 1000 at a time, one
 * after the other - each a bounded piece of work for the API, never several
 * at once for one screen. Once the signal is aborted - the page shown
 * changed - no further request is made, and the read fails as aborted.
 */
export async function readCounts(prefixes: readonly string[], signal: AbortSignal, ask: AskCounts): Promise<Map<string, PrefixCount>> {
  const counts = new Map<string, PrefixCount>();
  for (const batch of batchesOf(prefixes)) {
    signal.throwIfAborted();
    const answer = await ask(batch, signal);
    for (const count of answer.counts) {
      counts.set(count.prefix, count);
    }
  }
  return counts;
}

/** The counts under prefixes, and how to ask for them again. */
export interface PrefixCounts {
  /** The counts by prefix; undefined while the first answer is awaited, or when the API could not say. */
  counts: ReadonlyMap<string, PrefixCount> | undefined;
  /** Asks for them again: after something was stored or deleted. */
  reload: () => void;
  /**
   * Whether the API answered for the prefixes asked now - with counts or a
   * failure - and not for others before them (PLAN BM.3): a sort by a count
   * waits for it.
   */
  settled: boolean;
  /** Whether that answer was a failure: then no count is known. */
  failed: boolean;
}

/** What one read of counts answered, and for which prefixes. */
interface CountsAnswer {
  /** The prefixes asked, as kept (JSON). */
  of: string;
  counts: ReadonlyMap<string, PrefixCount> | undefined;
  failed: boolean;
}

/**
 * Counts the objects and sub-buckets under prefixes of a bucket: once for
 * each set of prefixes asked - in one request for up to 1000, one request
 * after the other for more (readCounts) - and again
 * when reload is called. While it is not active nothing new is asked, and
 * the last answer stays; nothing is asked for no prefix. A count the API
 * refuses to give - a node of an older release without it, or a failure -
 * is no failure of the screen: the cells are left empty.
 */
export function usePrefixCounts(bucket: string, prefixes: readonly string[], active: boolean): PrefixCounts {
  // The same prefixes asked again are the same question: asked once. Written
  // out only when the list is another; a caller that keeps its list keeps
  // its key without writing out tens of thousands of prefixes a render.
  const key = useMemo(() => JSON.stringify(prefixes), [prefixes]);
  const [kept, setKept] = useState(active ? key : '[]');
  if (active && key !== kept) {
    setKept(key);
  }
  const asked = useMemo((): string[] => JSON.parse(kept) as string[], [kept]);
  const load = useCallback(
    async (signal: AbortSignal): Promise<CountsAnswer> => {
      if (asked.length === 0) {
        return { of: kept, counts: undefined, failed: false };
      }
      try {
        return { of: kept, counts: await readCounts(asked, signal, askingTheApi(bucket)), failed: false };
      } catch (error) {
        // Given up: nobody waits for it, and it is no answer.
        if (signal.aborted) {
          throw error;
        }
        return { of: kept, counts: undefined, failed: true };
      }
    },
    [bucket, asked, kept],
  );
  const loaded = useLoad(load);
  const answer = loaded.data;
  const settled = answer?.of === key;
  return { counts: answer?.counts, reload: loaded.reload, settled, failed: settled && answer.failed };
}
