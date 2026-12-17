import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';

import { describe, expect, it } from 'vitest';

import { parentOfPrefix, SUB_BUCKET_PARENT_PATTERN } from './subBucketPages';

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

describe('the sub-bucket a level of the object browser is (PLAN AO.1)', () => {
  it('is checked against the pattern of the contract, character for character', () => {
    expect(patternOf('SubBucketParentValue')).toBe(SUB_BUCKET_PARENT_PATTERN);
  });

  it.each([
    ['', ''],
    ['videos/', 'videos'],
    ['videos/2026/', 'videos/2026'],
    [`${Array.from({ length: 14 }, (_, i) => `s${String(i)}`).join('/')}/`, Array.from({ length: 14 }, (_, i) => `s${String(i)}`).join('/')],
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
    `${Array.from({ length: 15 }, (_, i) => `s${String(i)}`).join('/')}/`,
  ])('is none for %j, which no sub-bucket can be', (prefix) => {
    expect(parentOfPrefix(prefix)).toBeUndefined();
  });
});
