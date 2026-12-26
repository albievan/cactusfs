import { ApiError, THROTTLED, type Problem } from '../api/client';

// The kind of limit of a 429 Throttled, as the API names it (`scope`), in words.
const THROTTLE_SCOPES: Record<string, string> = {
  user: "the user's limit",
  access_key: "the API key's limit",
  address: 'the limit of the address the request came from',
  bucket: "the bucket's limit",
  sub_bucket: "the sub-bucket's limit",
  node: "the answering node's queue",
};

/**
 * What a 429 `Throttled` of the deployment's request throttle (ADR-0059)
 * means, in words: which kind of limit held the request back - the API
 * names the kind only, never a rate or a key - and when to try again.
 * Undefined for any other problem. The console has sent the request again
 * already where it may (fetchRetryingThrottled): this is what is left.
 */
export function throttledWords(problem: Problem, retryAfter: number | undefined): string | undefined {
  if (problem.status !== 429 || problem.code !== THROTTLED) {
    return undefined;
  }
  const scope = problem.scope === undefined ? undefined : THROTTLE_SCOPES[problem.scope];
  const which = scope === undefined ? "the deployment's request limits" : scope;
  const when = retryAfter === undefined ? 'Try again in a moment.' : `Try again in ${String(retryAfter)} s.`;
  return `Too many requests: held back by ${which}. ${when}`;
}

/**
 * Why something was not done, in the words of the API: the title of its
 * problem and, where it gave one, the detail - or, for a request the
 * throttle held back, throttledWords.
 */
export function reasonOf(error: unknown, otherwise = 'The upload failed'): string {
  if (error instanceof ApiError) {
    const throttled = throttledWords(error.problem, error.retryAfter);
    if (throttled !== undefined) {
      return throttled;
    }
    return error.problem.detail === undefined || error.problem.detail === ''
      ? error.problem.title
      : `${error.problem.title}: ${error.problem.detail}`;
  }
  return error instanceof Error ? error.message : otherwise;
}
