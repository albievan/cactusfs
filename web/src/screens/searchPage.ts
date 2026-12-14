import { api, unwrap, type SearchResults } from '../api/client';

// One page of a search (GET /search), as the Search screen and the object
// browser of a bucket ask for it.

/** How the API says it read the query, in words. */
export const READ_AS: Record<SearchResults['match'], string> = {
  substring: 'text',
  wildcard: 'a wildcard',
  regex: 'a regular expression',
};

/** The problem code of "you are searching already, or the node is busy searching". */
const TOO_MANY_REQUESTS = 'TooManyRequests';
/** How long to wait before asking again when the API does not say, and the longest wait, in seconds. */
const RETRY_AFTER_DEFAULT = 1;
const RETRY_AFTER_MOST = 3;

/** What a search is asked: the query, where to search, and where to go on. */
export interface SearchQuery {
  q: string;
  /** Only the keys of this bucket. */
  bucket?: string;
  /** With bucket: only the keys under this prefix, matched below it. */
  prefix?: string;
  continuation?: string;
}

/** How many milliseconds an answer asks to wait before the request is made again. */
function retryAfter(response: Response): number {
  const seconds = Number(response.headers.get('Retry-After') ?? '');
  const wait = Number.isFinite(seconds) && seconds > 0 ? seconds : RETRY_AFTER_DEFAULT;
  return Math.min(wait, RETRY_AFTER_MOST) * 1000;
}

/** Waits, unless the signal says that nobody waits for the outcome any more: then it rejects. */
function pause(milliseconds: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const givenUp = () => {
      clearTimeout(timer);
      reject(new DOMException('The search was given up', 'AbortError'));
    };
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', givenUp);
      resolve();
    }, milliseconds);
    if (signal.aborted) {
      givenUp();
      return;
    }
    signal.addEventListener('abort', givenUp, { once: true });
  });
}

/**
 * Asks the API for one page of a search.
 *
 * The API runs one search at a time for a caller. A search that was given up
 * a moment ago - the query was refined - may not have let go of its place
 * yet, and the API then refuses the next with 429 `TooManyRequests`: for the
 * user's own previous search, which they no longer wait for. That refusal is
 * not shown: the page is asked for once more after the time the API names,
 * and what comes then is the answer, whatever it is. While waiting, the
 * signal is honoured like during the request.
 */
export async function searchPage(query: SearchQuery, signal: AbortSignal): Promise<SearchResults> {
  const ask = () => api.GET('/search', { params: { query }, signal });
  let answer = await ask();
  if (answer.response.status === 429 && answer.error?.code === TOO_MANY_REQUESTS) {
    await pause(retryAfter(answer.response), signal);
    answer = await ask();
  }
  return unwrap(Promise.resolve(answer));
}

