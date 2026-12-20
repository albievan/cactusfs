import {
  ApiError,
  type NamePart,
  type NamePattern,
  type TransformOwner,
  type TransformRule,
  type TransformRuleV2,
} from '../api/client';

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
  too_large: 'the object is larger than the owner of the rules may upload',
  target_taken: "the numbered copy's name holds another object, which is never overwritten",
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

/** The most parts a name builder may have, as the contract says (`NameBuilder`). */
export const MOST_NAME_PARTS = 12;

/** The most sub-bucket parts a name builder may have: `{sub1}` to `{sub8}` (ADR-0049). */
export const MOST_SUB_PARTS = 8;

/** The most characters a fixed part may have, as the contract says (`NamePart`). */
export const MOST_PART_LENGTH = 255;

/** The most characters of a literal part's text, as the contract says (`NamePart`). */
export const MOST_LITERAL_LENGTH = 16;

/** The widest a padded number `{n:W}` may be, as the contract says (`TransformTarget`). */
export const MOST_NUMBER_WIDTH = 9;

/**
 * Whether a rule says something only a document of version 4 carries - a
 * name builder, a target template, nested sub-buckets left out - which the
 * API keeps only at metadata level 15 (ADR-0049). It chooses the words the
 * console says of a refusal and decides nothing: the API judges the rule.
 */
export function usesVersion4(rule: TransformRuleV2): boolean {
  return (
    rule.name !== undefined ||
    (rule.target.template !== undefined && rule.target.template !== '') ||
    rule.scope.exclude_nested === true
  );
}

/**
 * The rule of the form of `/transformations` that a rule of every version
 * is, or undefined for one only a document of version 4 carries: it is how
 * the sentence of a pattern's rule is made, as it always was.
 */
export function legacyOf(rule: TransformRuleV2): TransformRule | undefined {
  if (rule.pattern === undefined || usesVersion4(rule)) {
    return undefined;
  }
  const { scope, target } = rule;
  return {
    ...(rule.id === undefined ? {} : { id: rule.id }),
    ...(rule.label === undefined ? {} : { label: rule.label }),
    enabled: rule.enabled,
    ...(scope.prefix === undefined ? {} : { prefix: scope.prefix }),
    pattern: rule.pattern,
    target_bucket: target.bucket,
    ...(target.sub_bucket === undefined ? {} : { target_sub_bucket: target.sub_bucket }),
    ...(target.prefix === undefined ? {} : { target_prefix: target.prefix }),
    ...(target.suffix === undefined ? {} : { target_suffix: target.suffix }),
  };
}

/**
 * A rule as it is sent back: without `numbered`, which the API answers and
 * never takes. Everything else is sent as it was answered, so that a rule
 * of a pattern stays one and its document keeps its version.
 */
export function forSending(rule: TransformRuleV2): TransformRuleV2 {
  const { numbered: answered, ...sent } = rule;
  void answered;
  return sent;
}

/**
 * The name parts a pattern is (ADR-0049 item 1): the item, then the
 * sequence when it has one. The form starts its parts from them when a rule
 * of a pattern is given parts.
 */
export function patternPartsOf(pattern: NamePattern): NamePart[] {
  const parts: NamePart[] = [{ length: pattern.item_length, class: pattern.item_class, role: 'item' }];
  if (pattern.sequence_length > 0) {
    parts.push({ length: pattern.sequence_length, class: 'digits', role: 'seq' });
  }
  return parts;
}

/** What characters of a class are called, by how many. */
function classWords(part: NamePart, count: number): string {
  switch (part.class) {
    case 'digits':
      return count === 1 ? 'digit' : 'digits';
    case 'alnum':
      return count === 1 ? 'letter or digit' : 'letters and digits';
    default:
      return count === 1 ? 'character' : 'characters';
  }
}

/** What a part of a name is used as, in words; `sub` is the place of a sub-bucket part among them. */
function roleWords(part: NamePart, sub: number): string {
  switch (part.role) {
    case 'item':
      return 'the item';
    case 'sub':
      return `sub-bucket ${String(sub)} ({sub${String(sub)}})`;
    case 'seq':
      return 'the sequence';
    case 'ignore':
      return 'ignored';
    default:
      return part.role;
  }
}

/**
 * The parts of a name in words, in their order: "6 digits, the item; the
 * rest (any characters), ignored; the text _". It words what the parts say
 * and decides nothing.
 */
export function partsWords(parts: readonly NamePart[]): string {
  let sub = 0;
  return parts
    .map((part) => {
      if (part.role === 'literal') {
        return `the text ${part.text ?? ''}`;
      }
      if (part.role === 'sub') {
        sub += 1;
      }
      const size =
        part.rest === true
          ? `the rest (${part.class === 'any' || part.class === undefined ? 'any characters' : classWords(part, 2)})`
          : `${String(part.length ?? 0)} ${classWords(part, part.length ?? 0)}`;
      return `${size}, ${roleWords(part, sub)}`;
    })
    .join('; ');
}

/** What a rule's extension rule says, as the sentence ends a name. */
function extensionWords(extension: NamePattern['extension']): string {
  switch (extension) {
    case 'optional':
      return 'and an extension or none';
    case 'none':
      return 'and no extension';
    default:
      return 'and an extension';
  }
}

/**
 * Where a copy goes after its target bucket and sub-bucket: the template
 * as it is written, or the layout of a rule without one,
 * `[<prefix>/]<item>[/<suffix>]/<GUID>[.<ext>]`.
 */
function copyTailOf(rule: TransformRuleV2, extension: NamePattern['extension']): string {
  const template = rule.target.template ?? '';
  if (template !== '') {
    return template;
  }
  const before = rule.target.prefix ?? '';
  const after = rule.target.suffix ?? '';
  return `${before === '' ? '' : `${before}/`}<item>${after === '' ? '' : `/${after}`}/${GUID_PLACEHOLDER}${extension === 'none' ? '' : '.<ext>'}`;
}

/**
 * A rule of any version in one plain sentence. A rule of a pattern without
 * a version-4 feature is said as `transformSentenceOf` says it; any other
 * names its scope, its name parts, where the item comes from, where the
 * copies go and whether they are numbered: "Files in scans/, not in
 * sub-buckets below it, whose names are 6 digits, the item; the rest (any
 * characters), ignored; and an extension are copied to
 * catalogue/{item}/{item}_{n:4}.{ext}." It words what the rule says and
 * decides nothing: whether a rule may be kept is the API's.
 */
export function ruleSentenceOf(rule: TransformRuleV2): string {
  const legacy = legacyOf(rule);
  if (legacy !== undefined) {
    return transformSentenceOf(legacy);
  }
  const prefix = rule.scope.prefix ?? '';
  const nested = rule.scope.exclude_nested === true;
  let where = whereOf(prefix);
  if (nested) {
    where += prefix === '' ? ', not in its sub-buckets' : ', not in sub-buckets below it';
  }
  const parts = rule.name?.parts ?? (rule.pattern === undefined ? [] : patternPartsOf(rule.pattern));
  const extension = rule.name?.extension ?? rule.pattern?.extension ?? 'required';
  const target = rule.target.bucket === '' ? 'a target bucket not chosen yet' : rule.target.bucket;
  const under = rule.target.sub_bucket === undefined || rule.target.sub_bucket === '' ? '' : `${rule.target.sub_bucket}/`;
  const clauses: string[] = [];
  if (rule.name?.item_from === 'folder') {
    clauses.push('the item is the sub-bucket the object is in');
  }
  if (rule.numbered === true) {
    clauses.push("each item's copies are numbered from 1");
  }
  const sentence = `Files ${where}${nested ? ',' : ''} whose names are ${partsWords(parts)}; ${extensionWords(extension)} are copied to ${target}/${under}${copyTailOf(rule, extension)}`;
  return clauses.length === 0 ? `${sentence}.` : `${sentence} - ${clauses.join(', ')}.`;
}

/** Why a rule would not copy a name tried, in words, by the reasons of `TransformRuleTest`. */
const MISS_REASONS: Record<string, string> = {
  prefix: "the key is not under the rule's folder",
  scope: 'the scope leaves it out - it is in a nested sub-bucket, or in no sub-bucket that could be the item',
  pattern: 'the file name does not fit the name',
};

/** Why a rule would not copy a name tried, in words; a reason this console does not know, as it is. */
export function missReasonOf(reason: string): string {
  return Object.hasOwn(MISS_REASONS, reason) ? (MISS_REASONS[reason] ?? reason) : reason;
}

/** What may not go as hoped with a copy, in words, by the warnings of `TransformRuleTest`. */
const WARNINGS: Record<string, string> = {
  windows_reserved:
    "a part of the copy's key is a name Windows reserves (such as aux or con): it cannot be exported to a share Windows reads",
};

/** What may not go as hoped with a copy, in words; a warning this console does not know, as it is. */
export function warningOf(warning: string): string {
  return Object.hasOwn(WARNINGS, warning) ? (WARNINGS[warning] ?? warning) : warning;
}
