import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { fakeApi, json, refusal, throttled } from '../test/fakeApi';
import { throttledWords } from '../ui/reason';
import { api, ApiError, retriesWhenThrottled, THROTTLE_RETRIES, unwrap } from './client';

// PLAN BR.14 (ADR-0059 items 25, 30): the console honours the throttle's
// 429 - a read, or a change with an Idempotency-Key, is sent again after
// Retry-After, at most 10 s and 3 times; then the refusal is said in words.
describe('a request the throttle holds back', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('is sent again after Retry-After, and its answer is the answer', async () => {
    let n = 0;
    const fake = fakeApi({
      'GET /buckets': () => {
        n += 1;
        return n === 1 ? throttled(2) : json(200, []);
      },
    });
    const asked = unwrap(api.GET('/buckets'));
    await vi.advanceTimersByTimeAsync(1999);
    expect(fake.calls).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    await expect(asked).resolves.toEqual([]);
    expect(fake.calls).toHaveLength(2);
  });

  it('is sent again at most 3 times, then refused with the wait the API named', async () => {
    const fake = fakeApi({ 'GET /buckets': () => throttled(1, 'address') });
    const asked = unwrap(api.GET('/buckets'));
    const refused = expect(asked).rejects.toMatchObject({
      problem: { status: 429, code: 'Throttled', scope: 'address' },
      retryAfter: 1,
    });
    await vi.advanceTimersByTimeAsync(10_000);
    await refused;
    expect(fake.calls).toHaveLength(1 + THROTTLE_RETRIES);
  });

  it.each([
    ['a wait longer than 10 s', () => throttled(11)],
    ['another 429', () => refusal(429, 'TooManyRequests', 'Too many requests at once', { 'Retry-After': '1' })],
  ])('is not sent again for %s', async (_name, answer) => {
    const fake = fakeApi({ 'GET /buckets': answer });
    const asked = unwrap(api.GET('/buckets'));
    const refused = expect(asked).rejects.toBeInstanceOf(ApiError);
    await vi.advanceTimersByTimeAsync(20_000);
    await refused;
    expect(fake.calls).toHaveLength(1);
  });

  it('takes 1 s when the API names no wait', async () => {
    let n = 0;
    const fake = fakeApi({
      'GET /buckets': () => {
        n += 1;
        return n === 1 ? throttled(undefined) : json(200, []);
      },
    });
    const asked = unwrap(api.GET('/buckets'));
    await vi.advanceTimersByTimeAsync(1000);
    await expect(asked).resolves.toEqual([]);
    expect(fake.calls).toHaveLength(2);
  });

  it('sends a change again with the same Idempotency-Key and the same body', async () => {
    let n = 0;
    const fake = fakeApi({
      'POST /buckets': () => {
        n += 1;
        return n === 1 ? throttled(1) : json(201, { name: 'photos', created_at: '2026-10-01T00:00:00Z' });
      },
    });
    const made = unwrap(api.POST('/buckets', { body: { name: 'photos' } }));
    await vi.advanceTimersByTimeAsync(1000);
    await made;
    const [first, second] = fake.callsTo('POST', '/buckets');
    expect(second?.headers.get('Idempotency-Key')).toBe(first?.headers.get('Idempotency-Key'));
    expect(first?.headers.get('Idempotency-Key')).toBeTruthy();
    expect(second?.body).toBe(first?.body);
    expect(JSON.parse(second?.body ?? '')).toEqual({ name: 'photos' });
  });

  it('stops waiting when the request is given up', async () => {
    const fake = fakeApi({ 'GET /buckets': () => throttled(5) });
    const stop = new AbortController();
    const asked = unwrap(api.GET('/buckets', { signal: stop.signal }));
    const refused = expect(asked).rejects.toBeInstanceOf(ApiError);
    await vi.advanceTimersByTimeAsync(1000);
    stop.abort();
    await vi.advanceTimersByTimeAsync(0);
    await refused;
    expect(fake.calls).toHaveLength(1);
  });
});

describe('retriesWhenThrottled', () => {
  it.each([
    ['GET', false, true],
    ['HEAD', false, true],
    ['POST', true, true],
    ['PUT', true, true],
    ['DELETE', true, true],
    ['PATCH', false, false],
    ['POST', false, false],
  ])('%s with a key: %s -> %s', (method, key, want) => {
    const headers = new Headers(key ? { 'Idempotency-Key': 'k' } : {});
    expect(retriesWhenThrottled(method, headers)).toBe(want);
  });
});

describe('throttledWords', () => {
  const problem = { type: 'about:blank', title: 'Too many requests', status: 429, code: 'Throttled' };
  it.each([
    ['user', 3, "Too many requests: held back by the user's limit. Try again in 3 s."],
    ['access_key', 1, "Too many requests: held back by the API key's limit. Try again in 1 s."],
    ['bucket', undefined, "Too many requests: held back by the bucket's limit. Try again in a moment."],
    ['sub_bucket', 2, "Too many requests: held back by the sub-bucket's limit. Try again in 2 s."],
    ['node', 1, "Too many requests: held back by the answering node's queue. Try again in 1 s."],
    ['something new', 1, "Too many requests: held back by the deployment's request limits. Try again in 1 s."],
  ])('says the scope %s in words', (scope, retryAfter, words) => {
    expect(throttledWords({ ...problem, scope }, retryAfter)).toBe(words);
  });

  it('says nothing of another problem', () => {
    expect(throttledWords({ ...problem, code: 'TooManyAttempts' }, 1)).toBeUndefined();
  });
});
