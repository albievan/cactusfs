import { describe, expect, it, vi } from 'vitest';

import { batchesOf, countHint, countLabel, MOST_PREFIXES_A_REQUEST, readCounts, type AskCounts } from './prefixCounts';

// The counts of the rows of the object browser (PLAN BC.3), without a screen.

describe('the counts of the rows of the object browser', () => {
  it.each([
    { count: 0, complete: true, refused: false, label: '0' },
    { count: 12, complete: true, refused: false, label: '12' },
    { count: 1234567, complete: true, refused: false, label: '1,234,567' },
    { count: 1000, complete: false, refused: false, label: '1,000+' },
    { count: 0, complete: false, refused: false, label: '0+' },
    { count: 0, complete: false, refused: true, label: '-' },
    { count: 7, complete: true, refused: true, label: '-' },
  ])('says $count (complete: $complete, refused: $refused) as "$label"', ({ count, complete, refused, label }) => {
    expect(countLabel(count, complete, refused)).toBe(label);
  });

  it('says in words what a count that is not all, or refused, means', () => {
    const count = { prefix: 'a/', objects: 3, sub_buckets: 1, complete: true };
    expect(countHint('objects', undefined)).toBeUndefined();
    expect(countHint('objects', count)).toBeUndefined();
    expect(countHint('objects', { ...count, complete: false })).toBe(
      'At least this many objects: not all could be counted in the time of a request',
    );
    expect(countHint('sub-buckets', { ...count, complete: false, refused: true })).toBe(
      'You may not list here: the sub-buckets are not counted',
    );
  });

  it.each([
    { asked: 0, batches: [] },
    { asked: 1, batches: [1] },
    { asked: MOST_PREFIXES_A_REQUEST, batches: [MOST_PREFIXES_A_REQUEST] },
    { asked: MOST_PREFIXES_A_REQUEST + 1, batches: [MOST_PREFIXES_A_REQUEST, 1] },
    { asked: 2500, batches: [1000, 1000, 500] },
  ])('asks for $asked prefixes in requests of $batches', ({ asked, batches }) => {
    const prefixes = Array.from({ length: asked }, (_, i) => `p${String(i)}/`);
    const made = batchesOf(prefixes);
    expect(made.map((batch) => batch.length)).toEqual(batches);
    expect(made.flat()).toEqual(prefixes);
  });
});

describe('reading the counts of many prefixes', () => {
  /** An answer to a batch: nothing under any of its prefixes. */
  const answerOf = (batch: string[]) => ({ counts: batch.map((prefix) => ({ prefix, objects: 0, sub_buckets: 0, complete: true })) });
  /** A request not yet answered, and the way to answer it. */
  interface Asked {
    batch: string[];
    answer: () => void;
  }

  it('asks one batch after the other, never two at once, in order', async () => {
    const prefixes = Array.from({ length: 2500 }, (_, i) => `p${String(i)}/`);
    const asked: Asked[] = [];
    let pending = 0;
    let most = 0;
    const ask: AskCounts = (batch) =>
      new Promise((resolve) => {
        pending++;
        most = Math.max(most, pending);
        asked.push({
          batch,
          answer: () => {
            pending--;
            resolve(answerOf(batch));
          },
        });
      });
    const read = readCounts(prefixes, new AbortController().signal, ask);

    for (const want of [0, 1, 2]) {
      await vi.waitFor(() => {
        expect(asked).toHaveLength(want + 1);
      });
      asked[want]?.answer();
    }
    const counts = await read;
    expect(most).toBe(1);
    expect(asked.map((one) => one.batch[0])).toEqual(['p0/', 'p1000/', 'p2000/']);
    expect(counts.size).toBe(2500);
  });

  it('asks nothing more once the page shown changed', async () => {
    const prefixes = Array.from({ length: 2500 }, (_, i) => `p${String(i)}/`);
    const asked: Asked[] = [];
    const ask: AskCounts = (batch) =>
      new Promise((resolve) => {
        asked.push({ batch, answer: () => resolve(answerOf(batch)) });
      });
    const changed = new AbortController();
    const read = readCounts(prefixes, changed.signal, ask);
    await vi.waitFor(() => {
      expect(asked).toHaveLength(1);
    });
    changed.abort();
    asked[0]?.answer();
    await expect(read).rejects.toThrow();
    expect(asked).toHaveLength(1);
  });
});
