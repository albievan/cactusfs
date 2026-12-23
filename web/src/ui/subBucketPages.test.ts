import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';

import { describe, expect, it } from 'vitest';

import {
  canHoldSubBuckets,
  canNameSubBucket,
  depthLimitOf,
  folderNameOf,
  isSubBucketPath,
  MAX_SUB_BUCKET_PARENT_BYTES,
  MAX_SUB_BUCKET_PATH_BYTES,
  parentOfPrefix,
  SUB_BUCKET_PARENT_PATTERN,
  unregisteredFolders,
} from './subBucketPages';

/** A path of `count` levels: s0/s1/…. */
function levels(count: number): string {
  return Array.from({ length: count }, (_, i) => `s${String(i)}`).join('/');
}

/** A path of sub-buckets of exactly `bytes` bytes: names of 63 letters, and a shorter last one. */
function pathOfBytes(bytes: number): string {
  const segments: string[] = [];
  let left = bytes;
  while (left > 63) {
    segments.push('a'.repeat(63));
    left -= 64;
  }
  segments.push('b'.repeat(left));
  return segments.join('/');
}

/** The contract of the management API, as the repository has it. */
const contract = readFileSync(resolve(import.meta.dirname, '../../../api/openapi/admin.yaml'), 'utf8');

/** The `pattern` of a schema of the contract's components, as written there. */
function patternOf(schema: string): string | undefined {
  const at = contract.indexOf(`\n    ${schema}:\n`);
  if (at === -1) {
    return undefined;
  }
  // The schema's own lines, up to the next schema of the components.
  const rest = contract.slice(at + 1);
  const next = rest.slice(1).search(/\n {4}\S/);
  const body = next === -1 ? rest : rest.slice(0, next + 1);
  return /\n {6}pattern: '([^']*)'/.exec(body)?.[1];
}

/** The `maxLength` of a schema of the contract's components, as written there. */
function maxLengthOf(schema: string): number | undefined {
  const at = contract.indexOf(`\n    ${schema}:\n`);
  if (at === -1) {
    return undefined;
  }
  const rest = contract.slice(at + 1);
  const next = rest.slice(1).search(/\n {4}\S/);
  const body = next === -1 ? rest : rest.slice(0, next + 1);
  const found = /\n {6}maxLength: (\d+)/.exec(body)?.[1];
  return found === undefined ? undefined : Number(found);
}

describe('the sub-bucket a level of the object browser is (PLAN AO.1)', () => {
  it('is checked against the pattern of the contract, character for character', () => {
    expect(patternOf('SubBucketParentValue')).toBe(SUB_BUCKET_PARENT_PATTERN);
  });

  it('is bounded by the maxLength of the contract (ADR-0047)', () => {
    expect(maxLengthOf('SubBucketParentValue')).toBe(MAX_SUB_BUCKET_PARENT_BYTES);
  });

  it.each([
    ['', ''],
    ['videos/', 'videos'],
    ['videos/2026/', 'videos/2026'],
    [`${levels(14)}/`, levels(14)],
    // With no limit of depth (ADR-0047) a sub-bucket deeper than 15 levels holds sub-buckets too.
    [`${levels(15)}/`, levels(15)],
    [`${levels(40)}/`, levels(40)],
    [`${pathOfBytes(MAX_SUB_BUCKET_PARENT_BYTES)}/`, pathOfBytes(MAX_SUB_BUCKET_PARENT_BYTES)],
  ])('reads the prefix %j as the sub-bucket %j', (prefix, parent) => {
    expect(parentOfPrefix(prefix)).toBe(parent);
  });

  it.each([
    'videos',
    'Videos/',
    'holiday snaps/',
    'a//',
    '/',
    '-a/',
    'a-/',
    // One byte more than a sub-bucket that holds sub-buckets can have.
    `${pathOfBytes(MAX_SUB_BUCKET_PARENT_BYTES + 1)}/`,
  ])('is none for %j, which no sub-bucket can be', (prefix) => {
    expect(parentOfPrefix(prefix)).toBeUndefined();
  });
});

describe('how deep sub-buckets may be made (ADR-0047)', () => {
  it('has no depth limit when the setting says unlimited, and the setting otherwise', () => {
    expect(depthLimitOf({ max_depth: 15, unlimited: true })).toBe(Number.POSITIVE_INFINITY);
    expect(depthLimitOf({ max_depth: 15, unlimited: false })).toBe(15);
    expect(depthLimitOf({ max_depth: 5 })).toBe(5);
  });

  it('keeps the bound of 959 bytes a path has without a limit', () => {
    expect(MAX_SUB_BUCKET_PATH_BYTES).toBe(15 * 63 + 14);
    expect(MAX_SUB_BUCKET_PARENT_BYTES).toBe(MAX_SUB_BUCKET_PATH_BYTES - 2);
  });

  it.each([
    ['the bucket', '', 1, true],
    ['level 1', 'a', 1, false],
    ['level 14', levels(14), 15, true],
    ['level 15', levels(15), 15, false],
    ['level 15', levels(15), Number.POSITIVE_INFINITY, true],
    // 400 levels of one letter: 799 bytes.
    ['level 400', Array.from({ length: 400 }, () => 'a').join('/'), Number.POSITIVE_INFINITY, true],
    ['a path of 957 bytes', pathOfBytes(MAX_SUB_BUCKET_PARENT_BYTES), Number.POSITIVE_INFINITY, true],
    ['a path of 958 bytes', pathOfBytes(MAX_SUB_BUCKET_PARENT_BYTES + 1), Number.POSITIVE_INFINITY, false],
  ])('says whether %s can hold sub-buckets under a limit of %d', (_, parent, limit, can) => {
    expect(canHoldSubBuckets(parent, limit)).toBe(can);
  });
});

describe('the folders of a level that could be sub-buckets (Albie, 2026-12-18)', () => {
  it.each<[string, string, string, string | undefined]>([
    ['a folder at the top', 'tenant-logos/', '', 'tenant-logos'],
    ['a folder inside a sub-bucket', 'a/b/pics/', 'a/b', 'pics'],
    ['upper case', 'Logos/', '', undefined],
    ['an underscore', 'a_b/', '', undefined],
    ['a dot', 'a.b/', '', undefined],
    ['a hyphen at the end', 'logos-/', '', undefined],
    ['a name of 64 bytes', `${'a'.repeat(64)}/`, '', undefined],
    ['a name of 63 bytes', `${'a'.repeat(63)}/`, '', 'a'.repeat(63)],
    ['a prefix of another level', 'b/pics/', 'a', undefined],
    ['a prefix without a slash at the end', 'logos', '', undefined],
    ['an empty segment', '/', '', undefined],
  ])('names %s', (_, prefix, parent, name) => {
    expect(folderNameOf(prefix, parent)).toBe(name);
  });

  it('leaves out the folders that are sub-buckets, those not beginning with the filter, and those after the last read while more follow', () => {
    const registered = [{ name: 'b' }, { name: 'm' }];
    expect(unregisteredFolders(['a', 'b', 'c', 'z'], registered, false)).toEqual(['a', 'c', 'z']);
    expect(unregisteredFolders(['a', 'b', 'c', 'z'], registered, true)).toEqual(['a', 'c']);
    expect(unregisteredFolders(['a', 'b', 'c', 'z'], registered, false, 'c')).toEqual(['c']);
    expect(unregisteredFolders(['a', 'c'], [], true)).toEqual([]);
  });
});

describe("a path of sub-buckets around a transformation's item (PLAN Goal AQ)", () => {
  it.each<[string, string, boolean]>([
    ['one name', 'north', true],
    ['two names', 'north/east', true],
    ['digits and hyphens', '2026/q-4', true],
    ['nothing', '', false],
    ['a slash at the end', 'north/', false],
    ['a slash at the start', '/north', false],
    ['an empty segment', 'north//east', false],
    ['upper case', 'North', false],
    ['a dot', 'a.b', false],
    ['a space', 'a b', false],
    ['a hyphen at the end', 'north-', false],
    ['a name of 63 bytes', 'a'.repeat(63), true],
    ['a name of 64 bytes', 'a'.repeat(64), false],
    ['a path of 957 bytes', pathOfBytes(MAX_SUB_BUCKET_PARENT_BYTES), true],
    ['a path of 958 bytes', pathOfBytes(MAX_SUB_BUCKET_PARENT_BYTES + 1), false],
  ])('takes %s as one or not', (_, path, ok) => {
    expect(isSubBucketPath(path)).toBe(ok);
  });
});

describe('whether a name can name a sub-bucket (PLAN BF.1)', () => {
  it.each([
    { name: '022614', can: true },
    { name: 'inventory', can: true },
    { name: 'a-b', can: true },
    { name: 'a', can: true },
    { name: '7', can: true },
    { name: 'a--b', can: true },
    { name: 'a'.repeat(63), can: true },
    { name: 'CD03731', can: false },
    { name: 'CD26980', can: false },
    { name: 'Photos', can: false },
    { name: '-a', can: false },
    { name: 'a-', can: false },
    { name: '-', can: false },
    { name: '', can: false },
    { name: 'a'.repeat(64), can: false },
    { name: 'a_b', can: false },
    { name: 'a.b', can: false },
    { name: 'a b', can: false },
    { name: 'a/b', can: false },
    { name: 'é', can: false },
  ])('"$name": $can', ({ name, can }) => {
    expect(canNameSubBucket(name)).toBe(can);
  });
});
