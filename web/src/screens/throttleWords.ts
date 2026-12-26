import type { components } from '../api/schema';

// The words and the numbers of Settings › Platform › Throttling (ADR-0059,
// PLAN BR.15). They word what the API answers and turn what is typed into
// what it is sent; every rule - which values are allowed, what a limit
// means - is the API's, which refuses what it does not accept.

type Schemas = components['schemas'];
/** The deployment's throttle document. */
export type ThrottleSettings = Schemas['ThrottleSettings'];
/** A limit of one scope: its default, or one entry's. */
export type ThrottleLimit = Schemas['ThrottleLimit'];
/** A limit of one key of a scope. */
export type ThrottleEntry = Schemas['ThrottleEntry'];
/** What a limit is counted by. */
export type ThrottleScope = Schemas['ThrottleScope'];
/** Whether requests a limit holds back may wait. */
export type ThrottleQueueMode = Schemas['ThrottleQueueMode'];
/** Which limits a request meets, as a node enforces them. */
export type ThrottleExplanation = Schemas['ThrottleExplanation'];
/** How throttling stands on every node. */
export type ThrottleStatus = Schemas['ThrottleStatus'];
/** How throttling stands on one node. */
export type ThrottleNodeStatus = Schemas['ThrottleNodeStatus'];

/** The scopes that have a default, in the order they are shown. */
export const DEFAULT_SCOPES = ['user', 'access_key', 'address', 'bucket'] as const;
/** The scopes an entry may name, in the order they are offered. */
export const ENTRY_SCOPES: readonly ThrottleScope[] = ['user', 'access_key', 'address', 'bucket', 'sub_bucket'];

/** A scope in words. */
export const SCOPE_LABELS: Record<ThrottleScope, string> = {
  user: 'User',
  access_key: 'API key',
  address: 'Address',
  bucket: 'Bucket',
  sub_bucket: 'Sub-bucket',
};

/** The queue modes in words. */
export const QUEUE_MODE_LABELS: Record<ThrottleQueueMode, string> = {
  inherit: 'Inherit',
  on: 'Queue',
  off: 'Refuse at once',
};

/** What is said of a refused rate: before anything is sent. */
export const RATE_RULE = 'A rate is a number of requests a second, 0 or more (0 is no limit), such as 2 or 0.5.';

/**
 * What is said of a positive rate too small to send: it would round to 0
 * thousandths, which the API reads as no limit at all.
 */
export const RATE_SMALLEST = 'The smallest rate is 0.001 a second; 0 is no limit.';

/** A rate of thousandths of a request a second, as requests a second: 1500 is "1.5". */
export function rateText(milli: number): string {
  return String(milli / 1000);
}

/**
 * Requests a second as typed, as thousandths: "1.5" is 1500, "" is 0. It
 * throws RATE_RULE for what is not a number of 0 or more, and
 * RATE_SMALLEST for a positive rate that would round to 0 - no limit -
 * so that a limit meant to choke a client never exempts it.
 */
export function milliOf(text: string): number {
  const trimmed = text.trim();
  if (trimmed === '') {
    return 0;
  }
  const value = Number(trimmed);
  if (!Number.isFinite(value) || value < 0) {
    throw new Error(RATE_RULE);
  }
  const milli = Math.round(value * 1000);
  if (value > 0 && milli === 0) {
    throw new Error(RATE_SMALLEST);
  }
  return milli;
}

/** A whole number as typed; "" is 0, the API's "absent". What is not one is sent as it is, for the API to refuse. */
export function countOf(text: string): number {
  return text.trim() === '' ? 0 : Number(text);
}

/** A limit in words: "2 requests a second, bursts of 4" or "No limit". */
export function limitWords(limit: { rate_milli: number; burst?: number }): string {
  if (limit.rate_milli === 0) {
    return 'No limit';
  }
  const rate = limit.rate_milli / 1000;
  const per = rate === 1 ? '1 request a second' : `${String(rate)} requests a second`;
  return limit.burst === undefined || limit.burst === 0 ? per : `${per}, bursts of ${String(limit.burst)}`;
}

/** An interval of microseconds between requests on one node, as requests a second there. */
export function intervalWords(intervalUs: number): string {
  if (intervalUs <= 0) {
    return 'No limit';
  }
  const rate = Math.round((1_000_000 / intervalUs) * 1000) / 1000;
  return rate === 1 ? '1 request a second' : `${String(rate)} requests a second`;
}

/** The key of a sub-bucket entry: `bucket/path`. */
export function subBucketKey(bucket: string, path: string): string {
  return path === '' ? '' : `${bucket}/${path}`;
}

/**
 * The words of an entry's `exists`: an entry may name a user, a key, a
 * bucket or a sub-bucket that is not there (yet, or any more); it is kept,
 * and limits nobody until it is. Addresses always "exist".
 */
export function existsWords(entry: ThrottleEntry): string | undefined {
  return entry.exists === false ? `No such ${SCOPE_LABELS[entry.scope].toLowerCase()} now` : undefined;
}
