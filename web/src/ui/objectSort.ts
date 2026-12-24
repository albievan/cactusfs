// The order of the rows of the object browser when a column is sorted
// (PLAN BM.2): pure, without a screen. The rows are read whole before they
// are sorted - never the pages read so far - and keep their groups:
// sub-buckets, then folders, then objects, each sorted within.

/** A column of the object browser the rows can be sorted by. */
export type SortKey =
  | 'name'
  | 'size'
  | 'modified'
  | 'objects'
  | 'subBuckets'
  | 'uploadedBy'
  | 'uploaded'
  | 'downloads'
  | 'copies'
  | 'lastDownloaded';

/** Which way a column is sorted, in the words of `aria-sort`. */
export type SortDirection = 'ascending' | 'descending';

/** A column sorted and which way. */
export interface Sort {
  key: SortKey;
  direction: SortDirection;
}

/** The most rows of one level the object browser reads whole to sort them. */
export const MOST_ROWS_SORTED = 50_000;

/** The columns that say who uploaded an object and how often it was downloaded, when the listing has them. */
const ACCESS_KEYS: readonly SortKey[] = ['uploadedBy', 'uploaded', 'downloads', 'copies', 'lastDownloaded'];

/**
 * The columns the rows can be sorted by, in the order of the grid: every
 * column but Select and Actions, those of uploads and downloads only where
 * the listing has them.
 */
export function sortableColumns(withAccess: boolean): SortKey[] {
  return ['name', 'size', 'modified', 'objects', 'subBuckets', ...(withAccess ? ACCESS_KEYS : [])];
}

/**
 * The sort after a heading is pressed: another column is sorted ascending,
 * the column sorted ascending turns descending, and the column sorted
 * descending goes back to the listing's order (null).
 */
export function nextSort(current: Sort | null, key: SortKey): Sort | null {
  if (current?.key !== key) {
    return { key, direction: 'ascending' };
  }
  return current.direction === 'ascending' ? { key, direction: 'descending' } : null;
}

/** A count of a sub-bucket or a folder as the API said it: `complete` false for "N+". */
export interface SortCount {
  count: number;
  complete: boolean;
}

/** The group of a row, in the order the groups are shown. */
export type SortGroup = 'sub-bucket' | 'folder' | 'object';

/**
 * What a row is sorted by. A value left out - a folder has no size, an
 * object nobody downloaded has no last download, a count refused or not
 * given - is missing, and missing values come last whichever way.
 */
export interface SortValues {
  group: SortGroup;
  /** The name as the row shows it. */
  name: string;
  size?: number;
  /** When it was last modified, as the API says a time (RFC 3339). */
  modified?: string;
  objects?: SortCount;
  subBuckets?: SortCount;
  uploadedBy?: string;
  /** When it was uploaded (RFC 3339). */
  uploaded?: string;
  downloads?: number;
  copies?: number;
  /** When it was last downloaded (RFC 3339). */
  lastDownloaded?: string;
}

const GROUP_ORDER: Readonly<Record<SortGroup, number>> = { 'sub-bucket': 0, folder: 1, object: 2 };

/**
 * How names are compared: as a person reads them - "file2" before
 * "file10", whatever their case or accents - and not by their code units.
 */
const NAMES = new Intl.Collator('en', { numeric: true, sensitivity: 'base' });

/** A time as a number of milliseconds; undefined for none, or for what is not a time. */
function timeOf(text: string | undefined): number | undefined {
  if (text === undefined || text === '') {
    return undefined;
  }
  const at = Date.parse(text);
  return Number.isNaN(at) ? undefined : at;
}

/** A number, or undefined for none or for what is not a finite number. */
function numberOf(n: number | undefined): number | undefined {
  return n === undefined || !Number.isFinite(n) ? undefined : n;
}

/** A text, or undefined for none or an empty one. */
function textOf(text: string | undefined): string | undefined {
  return text === undefined || text === '' ? undefined : text;
}

/** Compares two numbers ascending. */
function byNumber(a: number, b: number): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

/**
 * Compares two counts ascending: by the number, and "N+" after N, as it
 * says there may be more.
 */
function byCount(a: SortCount, b: SortCount): number {
  return byNumber(a.count, b.count) || byNumber(a.complete ? 0 : 1, b.complete ? 0 : 1);
}

/** A count, or undefined for none or one that is not a finite number. */
function countOf(count: SortCount | undefined): SortCount | undefined {
  return count === undefined || !Number.isFinite(count.count) ? undefined : count;
}

/** What a row is compared by in a column; undefined where it has no value there. */
function valueIn(key: SortKey, v: SortValues): string | number | SortCount | undefined {
  switch (key) {
    case 'name':
      return v.name;
    case 'size':
      return numberOf(v.size);
    case 'modified':
      return timeOf(v.modified);
    case 'objects':
      return countOf(v.objects);
    case 'subBuckets':
      return countOf(v.subBuckets);
    case 'uploadedBy':
      return textOf(v.uploadedBy);
    case 'uploaded':
      return timeOf(v.uploaded);
    case 'downloads':
      return numberOf(v.downloads);
    case 'copies':
      return numberOf(v.copies);
    case 'lastDownloaded':
      return timeOf(v.lastDownloaded);
  }
}

/** Compares two values of one column ascending: names as a person reads them, numbers and times by size, counts by byCount. */
function compareValues(a: string | number | SortCount, b: string | number | SortCount): number {
  if (typeof a === 'string' && typeof b === 'string') {
    return NAMES.compare(a, b);
  }
  if (typeof a === 'number' && typeof b === 'number') {
    return byNumber(a, b);
  }
  if (typeof a === 'object' && typeof b === 'object') {
    return byCount(a, b);
  }
  return 0;
}

/**
 * The rows in the order of a sort: the groups in their order - sub-buckets,
 * folders, objects - each sorted within by the column, ascending or
 * descending; a row without a value in the column after those with one,
 * whichever way; rows alike in the column in the order they were given
 * (stable). Without a sort, the rows as given. The rows given are not
 * changed.
 */
export function sortRows<T>(rows: readonly T[], sort: Sort | null, valuesOf: (row: T) => SortValues): T[] {
  if (sort === null) {
    return [...rows];
  }
  const sign = sort.direction === 'ascending' ? 1 : -1;
  const placed = rows.map((row, index) => ({ row, index, values: valuesOf(row) }));
  placed.sort((a, b) => {
    const group = GROUP_ORDER[a.values.group] - GROUP_ORDER[b.values.group];
    if (group !== 0) {
      return group;
    }
    const x = valueIn(sort.key, a.values);
    const y = valueIn(sort.key, b.values);
    if (x === undefined || y === undefined) {
      // Missing values last whichever way, in the order they were given.
      return x === y ? a.index - b.index : x === undefined ? 1 : -1;
    }
    return compareValues(x, y) * sign || a.index - b.index;
  });
  return placed.map((one) => one.row);
}
