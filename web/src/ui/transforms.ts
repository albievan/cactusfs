import { ApiError, type NamePattern, type TransformOwner, type TransformRule } from '../api/client';

/** The most characters an item may have, as the contract says (`NamePattern`). */
export const MOST_ITEM_LENGTH = 63;

/** The most digits a sequence may have, as the contract says (`NamePattern`). */
export const MOST_SEQUENCE_LENGTH = 9;

/** What a copy is named, where a write is given its own UUID (ADR-0044). */
export const GUID_PLACEHOLDER = '<GUID>';

/** The extension the examples of a pattern show. */
const EXAMPLE_EXTENSION = 'jpg';

/** The digits an example item is made of: Albie's 023123 first. */
const ITEM_DIGITS = '0231234567890123456789';

/** The letters and digits an example item is made of. */
const ITEM_ALNUM = 'a1b2c3d4e5f6g7h8i9j0k1m2n3p4q5r6s7t8u9v0';

/** The digits an example sequence is made of. */
const SEQUENCE_DIGITS = '123456789';

/** The first `length` characters of `source`, repeated as often as it takes. */
function repeated(source: string, length: number): string {
  let out = '';
  while (out.length < length) {
    out += source;
  }
  return out.slice(0, length);
}

/** The parts of an example name a pattern fits: `0231231.jpg` for Albie's. */
export interface ExampleName {
  item: string;
  sequence: string;
  /** The extension without its dot; empty for a pattern without one. */
  extension: string;
  /** The whole file name. */
  name: string;
}

/**
 * A file name the pattern fits, made from it: digits as in 0231231, letters
 * and digits as in a1b2c3. It shows what a pattern means and decides nothing.
 */
export function exampleOf(pattern: NamePattern): ExampleName {
  const itemLength = Math.max(1, Math.min(MOST_ITEM_LENGTH, Math.trunc(pattern.item_length)));
  const sequenceLength = Math.max(0, Math.min(MOST_SEQUENCE_LENGTH, Math.trunc(pattern.sequence_length)));
  const item = repeated(pattern.item_class === 'digits' ? ITEM_DIGITS : ITEM_ALNUM, itemLength);
  const sequence = SEQUENCE_DIGITS.slice(0, sequenceLength);
  const extension = pattern.extension === 'none' ? '' : EXAMPLE_EXTENSION;
  return { item, sequence, extension, name: `${item}${sequence}${extension === '' ? '' : `.${extension}`}` };
}

/** A count of things in words: "1 digit", "6 digits". */
function counted(count: number, one: string, many: string): string {
  return count === 1 ? `1 ${one}` : `${String(count)} ${many}`;
}

/** Where a rule looks, as the sentence says it. */
function whereOf(prefix: string): string {
  if (prefix === '') {
    return 'in this bucket';
  }
  if (prefix.endsWith('/')) {
    return `in ${prefix}`;
  }
  return `under keys beginning with ${prefix}`;
}

/**
 * The sub-buckets around the item (PLAN Goal AQ), as the sentence says them:
 * "north before the item and photos after it are made when missing", or ""
 * for a rule with neither.
 */
function aroundOf(before: string, after: string): string {
  const parts: string[] = [];
  if (before !== '') {
    parts.push(`${before} before the item`);
  }
  if (after !== '') {
    parts.push(`${after} after ${before === '' ? 'the item' : 'it'}`);
  }
  if (parts.length === 0) {
    return '';
  }
  const many = before.includes('/') || after.includes('/') || parts.length > 1;
  return `${parts.join(' and ')} ${many ? 'are' : 'is'} made when missing`;
}

/**
 * A rule in one plain sentence, with an example name made from its pattern:
 * "Files like 0231231.jpg in this bucket are copied to
 * catalogue/023123/<GUID>.jpg - the first 6 digits name the sub-bucket (made
 * when missing), the last digit is kept as metadata." With a target
 * sub-bucket the copy is under it: catalogue/a/b/023123/<GUID>.jpg
 * (ADR-0045); with sub-buckets before and after the item (PLAN Goal AQ)
 * they are around it: catalogue/a/north/023123/photos/<GUID>.jpg. It words what the rule says and decides nothing: whether a
 * rule may be kept is the API's.
 */
export function transformSentenceOf(rule: TransformRule): string {
  const { pattern } = rule;
  const example = exampleOf(pattern);
  const itemLength = example.item.length;
  const sequenceLength = example.sequence.length;
  let like = `Files like ${example.name}`;
  if (pattern.extension === 'optional') {
    like = `Files like ${example.name} (or ${example.item}${example.sequence}, without an extension)`;
  } else if (pattern.extension === 'none') {
    like = `Files like ${example.name} (without an extension)`;
  }
  const target = rule.target_bucket === '' ? 'a target bucket not chosen yet' : rule.target_bucket;
  const under = rule.target_sub_bucket === undefined || rule.target_sub_bucket === '' ? '' : `${rule.target_sub_bucket}/`;
  const before = rule.target_prefix ?? '';
  const after = rule.target_suffix ?? '';
  const copy = `${target}/${under}${before === '' ? '' : `${before}/`}${example.item}${after === '' ? '' : `/${after}`}/${GUID_PLACEHOLDER}${example.extension === '' ? '' : `.${example.extension}`}`;
  const item =
    pattern.item_class === 'digits'
      ? `the first ${itemLength === 1 ? 'digit names' : `${String(itemLength)} digits name`} the sub-bucket (made when missing)`
      : `the first ${itemLength === 1 ? 'letter or digit, lower-cased, names' : `${String(itemLength)} letters and digits, lower-cased, name`} the sub-bucket (made when missing)`;
  const clauses = [item];
  const around = aroundOf(before, after);
  if (around !== '') {
    clauses.push(around);
  }
  if (sequenceLength === 1) {
    clauses.push('the last digit is kept as metadata');
  } else if (sequenceLength > 1) {
    clauses.push(`the last ${counted(sequenceLength, 'digit', 'digits')} are kept as metadata`);
  }
  return `${like} ${whereOf(rule.prefix ?? '')} are copied to ${copy} - ${clauses.join(', ')}.`;
}

/** Why objects were not copied, in words, by the reasons of `TransformSkip`. */
const SKIP_REASONS: Record<string, string> = {
  no_match: 'no enabled rule fits the name',
  owner_gone: 'the owner of the rules no longer has the access they set them with',
  access_denied: 'the owner of the rules may not read the object, make the sub-bucket or write the copy',
  no_target_bucket: 'the target bucket is not there',
  no_target_sub_bucket: 'the target sub-bucket is not there any more - it is never made again; change the rule',
  sub_bucket_too_deep: "the item's sub-bucket would be deeper than the deployment allows",
  quota: 'the target bucket has no room left under its quota',
  sse_c: "the object is encrypted with a customer's key, which is never read",
  transform_output: 'the object is a copy a transformation made',
  source_gone: 'the object was replaced or deleted before it was copied',
  replica: 'the object arrived by replication',
  rejected: 'the target refused the copy',
  gave_up: 'copies kept failing for a day and were given up - Run now copies them',
};

/** Why objects were not copied, in words; a reason this console does not know, as it is. */
export function skipReasonOf(reason: string): string {
  return Object.hasOwn(SKIP_REASONS, reason) ? (SKIP_REASONS[reason] ?? reason) : reason;
}

/** Who the copies are made as, in words: "alice", "alice, with API key AK…", "the root key". */
export function ownerOf(owner: TransformOwner): string {
  if (owner.via === 'root' || owner.user === undefined) {
    return owner.access_key_id === undefined ? 'the root key' : `the root key ${owner.access_key_id}`;
  }
  if (owner.via === 'console') {
    return owner.user;
  }
  return owner.access_key_id === undefined ? owner.user : `${owner.user}, with API key ${owner.access_key_id}`;
}

/**
 * The problem code of a change that was made - a password set, a user
 * disabled - after which the user's name transformations could not be
 * turned off now (503, ADR-0044). Asking again turns them off.
 */
export const OWNED_NOT_STOPPED = 'OwnedNotStopped';

/** Whether the API answered that the change was made but the user's name transformations are not turned off yet. */
export function ownedNotStopped(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 503 && error.problem.code === OWNED_NOT_STOPPED;
}

/** What is said of a user whose name transformations could not be turned off yet, after a revocation. */
export const RULES_NOT_STOPPED_ON_REVOKE =
  'their name transformations could not be turned off yet - they will be retried; revoke again if this stays';

/** What is said of a user whose name transformations could not be turned off yet, after a change of them was saved. */
export const RULES_NOT_STOPPED_ON_SAVE =
  'Their name transformations could not be turned off yet - they will be retried; save again if this stays.';
