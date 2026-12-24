import { describe, expect, it } from 'vitest';

import { MOST_ROWS_SORTED, nextSort, sortableColumns, sortRows, type Sort, type SortKey, type SortValues } from './objectSort';

// The order of the rows of the object browser (PLAN BM.2), without a screen.

/** Rows that are their own values, named by `name`. */
const names = (rows: readonly SortValues[]) => rows.map((row) => row.name);
const sorted = (rows: readonly SortValues[], key: SortKey, direction: Sort['direction']) =>
  names(sortRows(rows, { key, direction }, (row) => row));

/** An object row: a name and what a test adds. */
const obj = (name: string, more: Partial<SortValues> = {}): SortValues => ({ group: 'object', name, ...more });

describe('the columns the rows can be sorted by', () => {
  it('are every column but Select and Actions, those of uploads only with them', () => {
    expect(sortableColumns(false)).toEqual(['name', 'size', 'modified', 'objects', 'subBuckets']);
    expect(sortableColumns(true)).toEqual([
      'name',
      'size',
      'modified',
      'objects',
      'subBuckets',
      'uploadedBy',
      'uploaded',
      'downloads',
      'copies',
      'lastDownloaded',
    ]);
  });

  it('read at most 50 000 rows whole', () => {
    expect(MOST_ROWS_SORTED).toBe(50_000);
  });
});

describe('a heading pressed', () => {
  it.each<{ current: Sort | null; key: SortKey; next: Sort | null }>([
    { current: null, key: 'name', next: { key: 'name', direction: 'ascending' } },
    { current: { key: 'name', direction: 'ascending' }, key: 'name', next: { key: 'name', direction: 'descending' } },
    // The third press gives the listing's order back.
    { current: { key: 'name', direction: 'descending' }, key: 'name', next: null },
    { current: { key: 'name', direction: 'descending' }, key: 'size', next: { key: 'size', direction: 'ascending' } },
    { current: { key: 'size', direction: 'ascending' }, key: 'copies', next: { key: 'copies', direction: 'ascending' } },
  ])('$key after $current is $next', ({ current, key, next }) => {
    expect(nextSort(current, key)).toEqual(next);
  });

  it('three times over gives the rows back in the order they were given', () => {
    const rows = [obj('b', { size: 2 }), obj('a', { size: 3 }), obj('c', { size: 1 })];
    let sort: Sort | null = null;
    const seen: string[][] = [];
    for (let press = 0; press < 3; press++) {
      sort = nextSort(sort, 'size');
      seen.push(names(sortRows(rows, sort, (row) => row)));
    }
    expect(seen).toEqual([
      ['c', 'b', 'a'],
      ['a', 'b', 'c'],
      ['b', 'a', 'c'],
    ]);
  });
});

describe('the order of the rows of one column', () => {
  const a = obj('a', {
    size: 30,
    modified: '2026-12-03T00:00:00Z',
    objects: { count: 1, complete: true },
    subBuckets: { count: 0, complete: true },
    uploadedBy: 'carol',
    uploaded: '2026-12-01T00:00:00Z',
    downloads: 5,
    copies: 0,
    lastDownloaded: '2026-12-20T00:00:00Z',
  });
  const b = obj('B', {
    size: 10,
    modified: '2026-12-01T00:00:00Z',
    objects: { count: 3, complete: true },
    subBuckets: { count: 2, complete: true },
    uploadedBy: 'alice',
    uploaded: '2026-12-03T00:00:00Z',
    downloads: 1,
    copies: 7,
    lastDownloaded: '2026-12-22T00:00:00Z',
  });
  const c = obj('c', {
    size: 20,
    modified: '2026-12-02T00:00:00Z',
    objects: { count: 2, complete: true },
    subBuckets: { count: 1, complete: true },
    uploadedBy: 'Bob',
    uploaded: '2026-12-02T00:00:00Z',
    downloads: 9,
    copies: 3,
    lastDownloaded: '2026-12-21T00:00:00Z',
  });
  const rows = [a, b, c];

  it.each<{ key: SortKey; ascending: string[] }>([
    { key: 'name', ascending: ['a', 'B', 'c'] },
    { key: 'size', ascending: ['B', 'c', 'a'] },
    { key: 'modified', ascending: ['B', 'c', 'a'] },
    { key: 'objects', ascending: ['a', 'c', 'B'] },
    { key: 'subBuckets', ascending: ['a', 'c', 'B'] },
    { key: 'uploadedBy', ascending: ['B', 'c', 'a'] },
    { key: 'uploaded', ascending: ['a', 'c', 'B'] },
    { key: 'downloads', ascending: ['B', 'a', 'c'] },
    { key: 'copies', ascending: ['a', 'c', 'B'] },
    { key: 'lastDownloaded', ascending: ['a', 'c', 'B'] },
  ])('$key: $ascending ascending, the other way descending', ({ key, ascending }) => {
    expect(sorted(rows, key, 'ascending')).toEqual(ascending);
    expect(sorted(rows, key, 'descending')).toEqual([...ascending].reverse());
  });

  it('leaves the rows given as they were', () => {
    const given = [...rows];
    sortRows(given, { key: 'size', direction: 'ascending' }, (row) => row);
    expect(given).toEqual(rows);
  });

  it('gives the rows as they are without a sort', () => {
    expect(names(sortRows(rows, null, (row) => row))).toEqual(['a', 'B', 'c']);
  });
});

describe('the groups, ties and missing values', () => {
  it('keeps sub-buckets, then folders, then objects, each sorted within, either way', () => {
    const rows: SortValues[] = [
      obj('z.txt', { size: 1 }),
      { group: 'folder', name: 'm/' },
      { group: 'sub-bucket', name: 'b' },
      obj('a.txt', { size: 2 }),
      { group: 'folder', name: 'c/' },
      { group: 'sub-bucket', name: 'a' },
    ];
    expect(sorted(rows, 'name', 'ascending')).toEqual(['a', 'b', 'c/', 'm/', 'a.txt', 'z.txt']);
    expect(sorted(rows, 'name', 'descending')).toEqual(['b', 'a', 'm/', 'c/', 'z.txt', 'a.txt']);
    // A folder has no size: the folders keep their order, after the sub-buckets.
    expect(sorted(rows, 'size', 'descending')).toEqual(['b', 'a', 'm/', 'c/', 'a.txt', 'z.txt']);
  });

  it.each<Sort['direction']>(['ascending', 'descending'])('keeps rows alike in the order given, %s', (direction) => {
    const rows = [obj('one', { size: 5 }), obj('two', { size: 1 }), obj('three', { size: 5 }), obj('four', { size: 5 })];
    const order = sorted(rows, 'size', direction);
    expect(order.filter((name) => name !== 'two')).toEqual(['one', 'three', 'four']);
    expect(order.indexOf('two')).toBe(direction === 'ascending' ? 0 : 3);
  });

  it('takes names alike whatever their case or accents as ties, in the order given', () => {
    const rows = [obj('Résumé'), obj('resume'), obj('RESUME')];
    expect(sorted(rows, 'name', 'ascending')).toEqual(['Résumé', 'resume', 'RESUME']);
    expect(sorted(rows, 'name', 'descending')).toEqual(['Résumé', 'resume', 'RESUME']);
  });

  it('reads the numbers in names as numbers', () => {
    const rows = [obj('file10'), obj('file2'), obj('file1'), obj('file02b')];
    expect(sorted(rows, 'name', 'ascending')).toEqual(['file1', 'file2', 'file02b', 'file10']);
  });

  it.each<{ key: SortKey; missing: Partial<SortValues> }>([
    { key: 'size', missing: {} },
    { key: 'size', missing: { size: Number.NaN } },
    { key: 'modified', missing: { modified: '' } },
    { key: 'modified', missing: { modified: 'not a time' } },
    { key: 'objects', missing: {} },
    { key: 'subBuckets', missing: { subBuckets: { count: Number.NaN, complete: true } } },
    { key: 'uploadedBy', missing: { uploadedBy: '' } },
    { key: 'uploaded', missing: {} },
    { key: 'downloads', missing: {} },
    { key: 'copies', missing: {} },
    { key: 'lastDownloaded', missing: {} },
  ])('puts a row without $key ($missing) last, whichever way', ({ key, missing }) => {
    const values: Partial<SortValues> = {
      size: 1,
      modified: '2026-12-01T00:00:00Z',
      objects: { count: 1, complete: true },
      subBuckets: { count: 1, complete: true },
      uploadedBy: 'alice',
      uploaded: '2026-12-01T00:00:00Z',
      downloads: 1,
      copies: 1,
      lastDownloaded: '2026-12-01T00:00:00Z',
    };
    const bigger: Partial<SortValues> = {
      size: 2,
      modified: '2026-12-02T00:00:00Z',
      objects: { count: 2, complete: true },
      subBuckets: { count: 2, complete: true },
      uploadedBy: 'bob',
      uploaded: '2026-12-02T00:00:00Z',
      downloads: 2,
      copies: 2,
      lastDownloaded: '2026-12-02T00:00:00Z',
    };
    // The values but that of the column.
    const but = Object.fromEntries(Object.entries(values).filter(([name]) => name !== key)) as Partial<SortValues>;
    const without: SortValues = { group: 'object', name: 'none', ...but, ...missing };
    const second: SortValues = { group: 'object', name: 'none either', ...but };
    const rows = [without, obj('small', values), second, obj('big', bigger)];
    expect(sorted(rows, key, 'ascending')).toEqual(['small', 'big', 'none', 'none either']);
    expect(sorted(rows, key, 'descending')).toEqual(['big', 'small', 'none', 'none either']);
  });

  it('puts "N+" after N, and below N+1', () => {
    const rows: SortValues[] = [
      { group: 'folder', name: 'more/', objects: { count: 1000, complete: false } },
      { group: 'folder', name: 'exact/', objects: { count: 1000, complete: true } },
      { group: 'folder', name: 'above/', objects: { count: 1001, complete: true } },
      { group: 'folder', name: 'few/', objects: { count: 3, complete: true } },
      // Refused: "-" in the cell, no value.
      { group: 'folder', name: 'secret/' },
    ];
    expect(sorted(rows, 'objects', 'ascending')).toEqual(['few/', 'exact/', 'more/', 'above/', 'secret/']);
    expect(sorted(rows, 'objects', 'descending')).toEqual(['above/', 'more/', 'exact/', 'few/', 'secret/']);
  });

  it('sorts names beyond U+FFFF with the others, as a person reads them', () => {
    const rows = [obj('\u{1F335} cactus'), obj('b'), obj('\u{20000}'), obj('a'), obj('\uFFFD')];
    const ascending = sorted(rows, 'name', 'ascending');
    expect(ascending.indexOf('a')).toBeLessThan(ascending.indexOf('b'));
    // Han after Latin, as the collation of Unicode has the scripts.
    expect(ascending.indexOf('b')).toBeLessThan(ascending.indexOf('\u{20000}'));
    expect(new Set(ascending)).toEqual(new Set(names(rows)));
    expect(sorted(rows, 'name', 'descending')).toEqual([...ascending].reverse());
    // The same rows in another order are sorted the same.
    expect(names(sortRows([...rows].reverse(), { key: 'name', direction: 'ascending' }, (row) => row))).toEqual(ascending);
  });

  it('sorts 50 000 rows', () => {
    const rows = Array.from({ length: MOST_ROWS_SORTED }, (_, i) => obj(`k${String((i * 7919) % MOST_ROWS_SORTED)}`, { size: i % 97 }));
    const order = sortRows(rows, { key: 'size', direction: 'descending' }, (row) => row);
    expect(order).toHaveLength(MOST_ROWS_SORTED);
    const outOfOrder = order.findIndex((row, i) => i > 0 && (order[i - 1]?.size ?? 0) < (row.size ?? 0));
    expect(outOfOrder).toBe(-1);
  });
});
