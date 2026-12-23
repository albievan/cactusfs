import { describe, expect, it } from 'vitest';

import {
  boundsOf,
  DEFAULT_ROWS,
  MOST_ROWS_CHOSEN,
  pageCountOf,
  pageOfRow,
  pageShownOf,
  readsMoreObjects,
  rowsChoiceOf,
  rowsOfKept,
  sortsAfter,
  withPage,
  type ReadNeed,
} from './objectPages';

// The pages of rows of the object browser (PLAN BA.2), without a screen.

describe('the rows of a page of the object browser', () => {
  it.each([
    { typed: '1', rows: 1 },
    { typed: '250', rows: 250 },
    { typed: ' 42 ', rows: 42 },
    { typed: String(MOST_ROWS_CHOSEN), rows: MOST_ROWS_CHOSEN },
    { typed: '0', rows: undefined },
    { typed: String(MOST_ROWS_CHOSEN + 1), rows: undefined },
    { typed: '-5', rows: undefined },
    { typed: '2.5', rows: undefined },
    { typed: '1e3', rows: undefined },
    { typed: '0x10', rows: undefined },
    { typed: '', rows: undefined },
    { typed: 'all', rows: undefined },
    { typed: '1000000000', rows: undefined },
  ])('reads "$typed" as $rows rows', ({ typed, rows }) => {
    expect(rowsChoiceOf(typed)).toBe(rows);
  });

  it.each([
    { kept: null, rows: DEFAULT_ROWS },
    { kept: 'all', rows: 'all' },
    { kept: '50', rows: 50 },
    { kept: '9999', rows: 9999 },
    { kept: '0', rows: DEFAULT_ROWS },
    { kept: 'All', rows: DEFAULT_ROWS },
    { kept: '', rows: DEFAULT_ROWS },
  ])('reads the size kept "$kept" as $rows', ({ kept, rows }) => {
    expect(rowsOfKept(kept)).toBe(rows);
  });

  it.each([
    { page: 0, rows: 100 as const, start: 0, end: 100 },
    { page: 2, rows: 50 as const, start: 100, end: 150 },
    { page: 3, rows: 'all' as const, start: 0, end: Number.POSITIVE_INFINITY },
  ])('cuts page $page of $rows rows from $start to $end', ({ page, rows, start, end }) => {
    expect(boundsOf(page, rows)).toEqual({ start, end });
  });

  it.each([
    { count: 0, rows: 100 as const, pages: 1 },
    { count: 100, rows: 100 as const, pages: 1 },
    { count: 101, rows: 100 as const, pages: 2 },
    { count: 107, rows: 50 as const, pages: 3 },
    { count: 5000, rows: 'all' as const, pages: 1 },
  ])('counts $pages pages of $count rows of $rows', ({ count, rows, pages }) => {
    expect(pageCountOf(count, rows)).toBe(pages);
  });

  it.each([
    { asked: 5, count: 120, rows: 50 as const, allRead: true, shown: 2 },
    { asked: 1, count: 120, rows: 50 as const, allRead: true, shown: 1 },
    { asked: 5, count: 120, rows: 50 as const, allRead: false, shown: 5 },
    { asked: 3, count: 0, rows: 100 as const, allRead: true, shown: 0 },
    { asked: 4, count: 900, rows: 'all' as const, allRead: true, shown: 0 },
  ])('shows page $shown when $asked is asked of $count rows (all read: $allRead)', ({ asked, count, rows, allRead, shown }) => {
    expect(pageShownOf(asked, count, rows, allRead)).toBe(shown);
  });

  const need: ReadNeed = { rows: 1000, end: 1100, more: true, reading: false, failed: false, subBucketsComing: false };
  it.each([
    { what: 'a page not full, more to read', change: {}, reads: true },
    { what: 'a full page', change: { end: 1000 }, reads: false },
    { what: 'all of them', change: { end: Number.POSITIVE_INFINITY }, reads: true },
    { what: 'nothing more to read', change: { more: false }, reads: false },
    { what: 'a read on its way', change: { reading: true }, reads: false },
    { what: 'a read that failed', change: { failed: true }, reads: false },
    { what: 'sub-buckets still coming', change: { subBucketsComing: true }, reads: false },
    // An object the address names, not found yet (PLAN BB.4).
    { what: 'a full page and an object looked for', change: { end: 1000, seeking: true }, reads: true },
    { what: 'a full page and nothing looked for', change: { end: 1000, seeking: false }, reads: false },
    { what: 'an object looked for, nothing more to read', change: { end: 1000, seeking: true, more: false }, reads: false },
    { what: 'an object looked for, a read on its way', change: { end: 1000, seeking: true, reading: true }, reads: false },
    { what: 'an object looked for, sub-buckets coming', change: { seeking: true, subBucketsComing: true }, reads: false },
  ])('reads the next page of objects by itself for $what: $reads', ({ change, reads }) => {
    expect(readsMoreObjects({ ...need, ...change })).toBe(reads);
  });

  it.each([
    { index: 0, rows: 100 as const, page: 0 },
    { index: 99, rows: 100 as const, page: 0 },
    { index: 100, rows: 100 as const, page: 1 },
    { index: 2100, rows: 50 as const, page: 42 },
    { index: 5000, rows: 'all' as const, page: 0 },
  ])('holds row $index on page $page of $rows rows', ({ index, rows, page }) => {
    expect(pageOfRow(index, rows)).toBe(page);
  });

  it('adds a page to what was read, each folder once, and the token of the page after', () => {
    const object = (key: string) => ({ key, size: 1, etag: '"e"', last_modified: '2026-12-23T00:00:00Z' });
    const first = withPage(undefined, {
      objects: [object('a')],
      common_prefixes: ['x/', 'y/'],
      truncated: true,
      next_continuation_token: 'a',
      access_included: true,
    });
    expect(first).toEqual({ objects: [object('a')], prefixes: ['x/', 'y/'], accessIncluded: true, next: 'a', pages: 1 });
    const both = withPage(first, { objects: [object('b')], common_prefixes: ['y/', 'z/'], truncated: false, access_included: true });
    expect(both).toEqual({
      objects: [object('a'), object('b')],
      prefixes: ['x/', 'y/', 'z/'],
      accessIncluded: true,
      next: undefined,
      pages: 2,
    });
  });
});

describe('the order of keys in a listing', () => {
  it.each([
    { a: 'b', b: 'a', after: true },
    { a: 'a', b: 'b', after: false },
    { a: 'ab', b: 'a', after: true },
    { a: 'a', b: 'a', after: false },
    { a: 'k01999', b: 'k00999z', after: true },
    { a: 'Z', b: 'a', after: false },
    // UTF-8 puts U+FFFD before U+1F600; JavaScript's strings put it after.
    { a: '\u{1F600}', b: '\uFFFD', after: true },
    { a: '\uFFFD', b: '\u{1F600}', after: false },
  ])('puts "$a" after "$b": $after', ({ a, b, after }) => {
    expect(sortsAfter(a, b)).toBe(after);
  });
});
