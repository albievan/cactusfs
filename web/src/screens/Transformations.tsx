import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from 'react';

import {
  api,
  isCsrfRefusal,
  unwrap,
  type BucketTransformations,
  type NamePattern,
  type TransformRule,
  type TransformStatus,
  type TransformTest,
} from '../api/client';
import { countOf } from '../deletions/state';
import { routeHref } from '../router';
import { ConfirmButton } from '../ui/ConfirmButton';
import { formatTime } from '../ui/format';
import { useAction, useLoad, type Action } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import {
  isSubBucketPath,
  makeFolderSubBucket,
  MAX_SUB_BUCKET_NAME_BYTES,
  MAX_SUB_BUCKET_PATH_BYTES,
  MAX_TARGET_SUB_BUCKET_DEPTH,
  useSubBucketDepth,
} from '../ui/subBucketPages';
import { SubBucketTree } from '../ui/SubBucketTree';
import { firstOf, Fold, LoadFailure, olderNode, onCode, refused, Said, type Explain } from '../ui/sections';
import {
  exampleOf,
  MOST_ITEM_LENGTH,
  MOST_SEQUENCE_LENGTH,
  ownerOf,
  skipReasonOf,
  transformSentenceOf,
} from '../ui/transforms';

const TRANSFORMS_ON_AN_OLDER_NODE = olderNode('Name transformations are');

/** What is said once the rules were saved. */
export const TRANSFORMS_SAVED =
  'Saved. New objects whose names fit a rule are copied from now on; to copy those already in the bucket, use Run now.';

/**
 * What is said in place of the tree of a target bucket when the deployment's
 * setting of sub-buckets could not be read - 503 below metadata level 12, a
 * node of an older release, no answer: a node of a release before 12 would
 * keep a rule with a target sub-bucket as one into the bucket itself.
 */
export const SUB_BUCKET_CHOICE_NEEDS_LEVEL_12 =
  'Choosing a sub-bucket needs every node at metadata level 12, and the setting of sub-buckets could not be read (Settings › Sub-buckets): the copies go into the target bucket itself.';

/**
 * What is said above the tree when the caller may not read the setting of
 * sub-buckets: the level cannot be told, and the save says what was kept.
 */
export const SUB_BUCKET_LEVEL_NOT_KNOWN =
  'You may not read the setting of sub-buckets, so it cannot be told whether every node is at metadata level 12, which a target sub-bucket needs; the save says if it was not kept.';

/**
 * What is said once a folder, not a sub-bucket yet, is chosen as the target
 * (Albie, 2026-12-18): a rule's target must be a registered sub-bucket
 * (ADR-0045), so saving the rule first makes it one.
 */
export function folderTargetWords(bucket: string, path: string): string {
  const slash = path.lastIndexOf('/');
  const name = slash < 0 ? path : path.slice(slash + 1);
  const place = slash < 0 ? bucket : `${bucket}/${path.slice(0, slash)}`;
  return `${name} is a folder, not a sub-bucket yet: saving the rule makes it a sub-bucket of ${place} (you need to be allowed to create sub-buckets there).`;
}

/** What is said of a folder chosen as the target that could not be made a sub-bucket: the rule was not saved. */
function folderNotMadeOf(bucket: string, path: string): Explain {
  const slash = path.lastIndexOf('/');
  const place = slash < 0 ? `bucket ${bucket}` : `sub-bucket ${path.slice(0, slash)} of bucket ${bucket}`;
  return firstOf(
    olderNode('Sub-buckets are'),
    (problem) =>
      problem.status === 403
        ? `You may not create sub-buckets in ${place}, so folder ${path} was not made a sub-bucket and the rule was not saved.`
        : undefined,
    () => `Folder ${path} could not be made a sub-bucket of ${place}, so the rule was not saved.`,
  );
}

/**
 * What is said when a folder chosen as the target was made a sub-bucket and
 * the rules were then refused: the folder stays a registered sub-bucket,
 * which saving the rule again uses and does not make twice.
 */
export function folderMadeWords(bucket: string, path: string): string {
  const slash = path.lastIndexOf('/');
  const place = slash < 0 ? `bucket ${bucket}` : `sub-bucket ${path.slice(0, slash)} of bucket ${bucket}`;
  return `Folder ${path} is now a registered sub-bucket of ${place}, though the rule was not saved: it stays one, and saving the rule again uses it. Delete it under Sub-buckets if it is not wanted.`;
}

/**
 * Whether a problem is the refusal of a deployment below the metadata level
 * a change needs: a 503 whose detail names the level, as the API says it
 * ("the cluster is at metadata level 13, ... from 14"). Any other 503 - no
 * leader, a node shutting down - is not.
 */
export function namesMetadataLevel(problem: { status: number; detail?: string }): boolean {
  return problem.status === 503 && /\bmetadata level \d+\b/.test(problem.detail ?? '');
}

/** Where the copies of a rule go, in words: a sub-bucket of a bucket, or the bucket itself. */
function placeOf(bucket: string, path: string): string {
  return path === '' ? `bucket ${bucket} itself` : `${bucket}/${path}`;
}

/** What one rule was sent with and kept with, when the two differ in their target sub-bucket. */
export interface IgnoredTarget {
  name: string;
  bucket: string;
  sent: string;
  kept: string;
}

/**
 * The rules whose target sub-bucket the API's answer does not have as it
 * was sent: a node of a release before metadata level 12 ignores
 * `target_sub_bucket` and keeps the rule as one into the bucket itself.
 */
function ignoredTargetsOf(sent: TransformRule[], answer: BucketTransformations): IgnoredTarget[] {
  const ignored: IgnoredTarget[] = [];
  sent.forEach((rule, index) => {
    const wanted = rule.target_sub_bucket ?? '';
    const kept = answer.rules[index]?.target_sub_bucket ?? '';
    if (wanted !== kept) {
      ignored.push({ name: nameOf(rule, index), bucket: rule.target_bucket, sent: wanted, kept });
    }
  });
  return ignored;
}

/** What is said when an older node ignored the target sub-bucket of rules it saved. */
export function ignoredTargetWords(ignored: IgnoredTarget[]): string {
  const each = ignored.map((one) => `${one.name} was saved into ${placeOf(one.bucket, one.kept)}, not into ${placeOf(one.bucket, one.sent)}`);
  return `An older node ignored the target sub-bucket: ${each.join('; ')}. Its copies go there until it is changed. A target sub-bucket needs every node at metadata level 12: once Settings › Sub-buckets can be read, edit the rule and save it again.`;
}

/**
 * What is said of sub-buckets before the item that are not a path of
 * sub-bucket names (PLAN Goal AQ): the save is held back until they are.
 */
export const TARGET_PREFIX_RULE =
  'Sub-buckets before the item: type one or more sub-bucket names separated by / - north, or north/east - each 1 to 63 lower-case letters, digits and hyphens, beginning and ending with a letter or digit. Leave it empty for none.';

/** What is said of sub-buckets after the item that are not a path of sub-bucket names (PLAN Goal AQ). */
export const TARGET_SUFFIX_RULE =
  'Sub-buckets after the item: type one or more sub-bucket names separated by / - photos, or photos/large - each 1 to 63 lower-case letters, digits and hyphens, beginning and ending with a letter or digit. Leave it empty for none.';

/**
 * What is said when a rule with sub-buckets around the item is refused with
 * a 503 that names the metadata level (namesMetadataLevel): they need entry
 * schema 14 (ADR-0047 item 10), which a cluster reaches once every node runs
 * a release that has it.
 */
export const AROUND_NEEDS_LEVEL_14 =
  'Sub-buckets before or after the item need every node on release 0.12.0 or later, with the cluster at metadata level 14: the rules were not changed. Save the rule without them, or once every node is upgraded.';

/** What is said when the deepest sub-bucket of a rule with sub-buckets around the item is too deep. */
export const AROUND_TOO_DEEP =
  "A copy's sub-buckets would be deeper than the deployment allows: use fewer sub-buckets before or after the item, or a target sub-bucket nearer the top of its bucket.";

/**
 * How many bytes from the bound of a path of sub-buckets (959) the console
 * starts saying how long a rule's deepest path is: the length of one name.
 */
const NEAR_THE_BOUND = MAX_SUB_BUCKET_NAME_BYTES;

/**
 * The path of the deepest sub-bucket a copy of the rule goes into, with an
 * item of the pattern's length (`[t/][p/]<item>[/s]`, ADR-0047 item 10), in
 * bytes: names are ASCII, so as many as characters.
 */
export function deepestPathBytes(rule: TransformRule): number {
  const parts = [
    rule.target_sub_bucket ?? '',
    rule.target_prefix ?? '',
    'i'.repeat(rule.pattern.item_length),
    rule.target_suffix ?? '',
  ];
  return parts.filter((part) => part !== '').join('/').length;
}

/**
 * What is said of the length of a rule's deepest path once it is near the
 * bound or over it, or undefined: a hint, not a check - the API decides.
 */
export function deepestPathWords(bytes: number): string | undefined {
  if (bytes > MAX_SUB_BUCKET_PATH_BYTES) {
    return `The deepest sub-bucket a copy goes into would have a path of ${String(bytes)} bytes, more than the ${String(MAX_SUB_BUCKET_PATH_BYTES)} a path may have: the API will refuse the rule. Use shorter or fewer names.`;
  }
  if (bytes > MAX_SUB_BUCKET_PATH_BYTES - NEAR_THE_BOUND) {
    return `The deepest sub-bucket a copy goes into has a path of ${String(bytes)} of the ${String(MAX_SUB_BUCKET_PATH_BYTES)} bytes a path may have.`;
  }
  return undefined;
}

/** A rule sent with sub-buckets around the item and kept without them, by its name. */
export interface IgnoredAround {
  name: string;
  /** What it was sent with, in words. */
  sent: string;
}

/**
 * The rules whose sub-buckets around the item the API's answer does not
 * have as they were sent: a node of a release before them (0.11) ignores
 * `target_prefix` and `target_suffix`.
 */
function ignoredAroundOf(sent: TransformRule[], answer: BucketTransformations): IgnoredAround[] {
  const ignored: IgnoredAround[] = [];
  sent.forEach((rule, index) => {
    const kept = answer.rules[index];
    const before = rule.target_prefix ?? '';
    const after = rule.target_suffix ?? '';
    if (before !== (kept?.target_prefix ?? '') || after !== (kept?.target_suffix ?? '')) {
      const what = [before === '' ? '' : `${before} before the item`, after === '' ? '' : `${after} after it`].filter(
        (part) => part !== '',
      );
      ignored.push({ name: nameOf(rule, index), sent: what.length === 0 ? 'none' : what.join(' and ') });
    }
  });
  return ignored;
}

/** What is said when an older node ignored the sub-buckets around the item of rules it saved. */
export function ignoredAroundWords(ignored: IgnoredAround[]): string {
  const each = ignored.map((one) => `${one.name} (sent with ${one.sent})`);
  return `An older node ignored the sub-buckets around the item and saved ${each.join('; ')} without them: its copies go into the item's sub-bucket itself until it is changed. They need every node on release 0.12.0 or later: edit the rule and save it again then.`;
}

/** The preset of Albie's example name, 0231231.jpg. */
export const ALBIES_EXAMPLE = "Example: 6-digit item, 1-digit sequence, keep extension";

/** What is said of an item length that is not one. */
export const ITEM_LENGTH_RULE = `An item has a whole number of characters from 1 to ${String(MOST_ITEM_LENGTH)}.`;

/** What is said of a sequence length that is not one. */
export const SEQUENCE_LENGTH_RULE = `A sequence has a whole number of digits from 0 to ${String(MOST_SEQUENCE_LENGTH)} (0 for none).`;

/** Where the activities of the nodes are followed. */
const ACTIVITIES_HREF = routeHref(['settings', 'activities']);

/** What a rule is called in the list: its label, or its place in the list. */
function nameOf(rule: TransformRule, index: number): string {
  return rule.label === undefined || rule.label === '' ? `Rule ${String(index + 1)}` : rule.label;
}

/**
 * The name transformations of a bucket (ADR-0044), folded until they are
 * asked for: one sentence per rule with an example name, a switch, Edit and
 * Remove; a form that builds a rule from parts; a box to try a name; how the
 * copies are getting on; and Run now over the objects already there. Every
 * change sends the whole list as it is shown, for the API to keep or refuse;
 * removing the last rule removes the rules.
 */
export function TransformationsSection({ bucket }: { bucket: string }) {
  return (
    <Fold title="Transformations" what="the name transformations of this bucket">
      <TransformationsBody bucket={bucket} />
    </Fold>
  );
}

/** Which rule the form is open for: a new one, one of the list by its place, or none. */
type Editing = { kind: 'new' } | { kind: 'edit'; index: number } | null;

function TransformationsBody({ bucket }: { bucket: string }) {
  const load = useCallback(
    (signal: AbortSignal) =>
      unwrap(api.GET('/buckets/{bucket}/transformations', { params: { path: { bucket } }, signal })),
    [bucket],
  );
  const loaded = useLoad(load);
  const action = useAction();
  // The rules as the API answered the last change with them: as they are kept.
  const [kept, setKept] = useState<BucketTransformations | undefined>(undefined);
  const [said, setSaid] = useState<string | null>(null);
  const [editing, setEditing] = useState<Editing>(null);
  // Set once the API refused a change of the rules with 403: from then on
  // they are shown and not offered for change. The API has no way to tell
  // beforehand whether the caller holds s3:PutBucketTransformation.
  const [readOnly, setReadOnly] = useState(false);
  const addRef = useRef<HTMLButtonElement>(null);
  const focusAddRef = useRef(false);
  useEffect(() => {
    if (focusAddRef.current && addRef.current !== null) {
      focusAddRef.current = false;
      addRef.current.focus();
    }
  });
  const again = () => {
    setKept(undefined);
    setSaid(null);
    loaded.reload();
  };

  if (loaded.data === undefined && loaded.loading) {
    return <Loading />;
  }
  if (loaded.data === undefined && refused(loaded.error)) {
    return <p className="bucket-facts-note">You may not see the name transformations of this bucket.</p>;
  }
  if (loaded.data === undefined) {
    return (
      <LoadFailure
        error={loaded.error}
        explain={TRANSFORMS_ON_AN_OLDER_NODE}
        onRetry={again}
        what="the name transformations of this bucket"
      />
    );
  }

  const config = kept ?? loaded.data;
  const shown = config.rules;
  const explain = firstOf(
    TRANSFORMS_ON_AN_OLDER_NODE,
    onCode(
      'AccessDenied',
      `You may not change the name transformations of bucket ${bucket}, or may not write to a target bucket of them.`,
    ),
    onCode('InvalidArgument', `The rules were refused: bucket ${bucket} keeps the rules it had.`),
    onCode('NoSuchBucket', `Bucket ${bucket} is not there any more.`),
    onCode(
      'SubBucketTooDeep',
      'The items of a rule would be made deeper than the deployment allows: choose a target sub-bucket nearer the top of its bucket.',
    ),
  );

  // A switch or a removal the API refuses with 403 - not for the CSRF
  // token, which the console asks again for - makes the section read-only.
  // A rule saved from the form does not: the 403 may be for a target bucket
  // the caller may not write to, which they can change and save again.
  const guarded = async (change: () => Promise<void>) => {
    try {
      await change();
    } catch (error) {
      if (refused(error) && !isCsrfRefusal(error)) {
        setReadOnly(true);
        setEditing(null);
      }
      throw error;
    }
  };
  const send = async (list: TransformRule[], words: string) => {
    setSaid(null);
    const answer = await unwrap(
      api.PUT('/buckets/{bucket}/transformations', { params: { path: { bucket } }, body: { rules: list } }),
    );
    setKept(answer);
    // A node of a release before metadata level 12 answers 200 and keeps a
    // rule's target sub-bucket out: the list shows what was kept, and the
    // form closes, so that it is not saved again as a new rule.
    const ignored = ignoredTargetsOf(list, answer);
    if (ignored.length > 0) {
      setEditing(null);
      throw new Error(ignoredTargetWords(ignored));
    }
    const ignoredAround = ignoredAroundOf(list, answer);
    if (ignoredAround.length > 0) {
      setEditing(null);
      throw new Error(ignoredAroundWords(ignoredAround));
    }
    setSaid(words);
  };
  const put = (list: TransformRule[], words: string) => guarded(() => send(list, words));
  const removeAll = (words: string) =>
    guarded(async () => {
      setSaid(null);
      await unwrap(api.DELETE('/buckets/{bucket}/transformations', { params: { path: { bucket } } }));
      setKept({ rules: [] });
      setSaid(words);
    });

  const save = async (rule: TransformRule) => {
    const list =
      editing?.kind === 'edit' ? shown.map((one, index) => (index === editing.index ? rule : one)) : [...shown, rule];
    await send(list, TRANSFORMS_SAVED);
    focusAddRef.current = true;
    setEditing(null);
  };
  const toggle = (index: number, enabled: boolean) => {
    const rule = shown[index];
    if (rule === undefined) {
      return;
    }
    const name = nameOf(rule, index);
    void action.run(() =>
      put(
        shown.map((one, at) => (at === index ? { ...one, enabled } : one)),
        enabled ? `Turned ${name} on.` : `Turned ${name} off: it copies nothing until it is turned on again.`,
      ),
    );
  };
  const drop = (index: number) => {
    const rule = shown[index];
    if (rule === undefined) {
      return;
    }
    const name = nameOf(rule, index);
    setEditing(null);
    void action.run(async () => {
      if (shown.length === 1) {
        await removeAll(
          `Removed ${name}, the last name transformation of bucket ${bucket}: nothing is copied by a rule now. Copies already made stay.`,
        );
      } else {
        await put(
          shown.filter((_, at) => at !== index),
          `Removed ${name}.`,
        );
      }
      focusAddRef.current = true;
    });
  };

  const editedRule = editing?.kind === 'edit' ? shown[editing.index] : undefined;

  return (
    <>
      {loaded.error === null ? null : (
        <LoadFailure
          error={loaded.error}
          explain={TRANSFORMS_ON_AN_OLDER_NODE}
          onRetry={again}
          what="the name transformations of this bucket"
        />
      )}
      <p className="form-hint">
        A transformation copies each new object whose file name fits a pattern into a sub-bucket of a target bucket,
        named by a part of the file name; the copy is given a GUID for a name and keeps the extension. The source is
        never changed.
      </p>
      <Said text={said} />
      {readOnly ? (
        <p className="bucket-facts-note">
          You may not change the name transformations of bucket {bucket}: they are shown, not offered for change.
        </p>
      ) : null}
      {config.owner === undefined ? null : (
        <p className="bucket-facts-note transform-owner">
          Copies are made as {ownerOf(config.owner)}
          {config.set_at === undefined ? '' : `, who set the rules ${formatTime(config.set_at)}`}. They stop if
          that access goes - the user removed or disabled, the key revoked or expired, the password changed: the status
          below then says so. Saving the rules makes you their owner.
        </p>
      )}
      {shown.length === 0 ? (
        <p className="bucket-facts-note">This bucket has no name transformations: nothing in it is copied by a rule.</p>
      ) : (
        <ul className="lifecycle-rules" aria-label={`Name transformations of bucket ${bucket}`}>
          {shown.map((rule, index) => {
            const name = nameOf(rule, index);
            return (
              <li
                key={rule.id ?? `${String(index)}:${name}`}
                className={rule.enabled ? 'lifecycle-rule' : 'lifecycle-rule lifecycle-rule-off'}
              >
                <div className="lifecycle-rule-text">
                  <span className="lifecycle-rule-name">{name}</span>
                  <span className="lifecycle-rule-sentence">{transformSentenceOf(rule)}</span>
                </div>
                <div className="lifecycle-rule-actions">
                  {readOnly ? (
                    <span className="bucket-facts-note">{rule.enabled ? 'On' : 'Off: copies nothing'}</span>
                  ) : (
                    <>
                      <label className="form-check form-switch lifecycle-switch">
                        <input
                          className="form-check-input"
                          type="checkbox"
                          role="switch"
                          aria-label={`${name} is on`}
                          checked={rule.enabled}
                          disabled={action.busy}
                          onChange={(event) => {
                            toggle(index, event.target.checked);
                          }}
                        />
                        <span className="form-check-label" aria-hidden="true">
                          {rule.enabled ? 'On' : 'Off'}
                        </span>
                      </label>
                      <button
                        type="button"
                        className="btn btn-outline-secondary btn-sm"
                        aria-label={`Edit ${name}`}
                        title={`Change ${name}: nothing is sent until it is saved`}
                        disabled={action.busy}
                        onClick={() => {
                          setSaid(null);
                          setEditing({ kind: 'edit', index });
                        }}
                      >
                        <i className="bi bi-pencil" aria-hidden="true" /> <span className="btn-text">Edit</span>
                      </button>
                      <ConfirmButton
                        label="Remove"
                        question={
                          shown.length === 1
                            ? `Remove ${name}, the last name transformation of bucket ${bucket}?`
                            : `Remove ${name}?`
                        }
                        disabled={action.busy}
                        onConfirm={() => {
                          drop(index);
                        }}
                      />
                    </>
                  )}
                </div>
              </li>
            );
          })}
        </ul>
      )}
      {editing === null ? (
        <>
          <ProblemNotice error={action.error} explain={explain} />
          {readOnly ? null : (
            <div className="form-actions d-flex flex-wrap gap-2">
              <button
                type="button"
                ref={addRef}
                className="btn btn-primary"
                title="Build a new name transformation for this bucket"
                disabled={action.busy || shown.length >= MOST_RULES}
                onClick={() => {
                  setSaid(null);
                  action.fail(null);
                  setEditing({ kind: 'new' });
                }}
              >
                <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Add rule</span>
              </button>
            </div>
          )}
        </>
      ) : (
        <RuleForm
          key={editing.kind === 'edit' ? `edit-${String(editing.index)}` : 'new'}
          initial={editedRule}
          action={action}
          explain={explain}
          onSave={save}
          onCancel={() => {
            action.fail(null);
            focusAddRef.current = true;
            setEditing(null);
          }}
        />
      )}
      {shown.length === 0 ? null : (
        <>
          <TryAName bucket={bucket} rules={shown} />
          <StatusPanel bucket={bucket} />
          <RunNow bucket={bucket} />
        </>
      )}
    </>
  );
}

/** The most rules a bucket may have, as the contract says (`putBucketTransformations`). */
const MOST_RULES = 100;

type Scope = 'bucket' | 'folder';
type ItemClass = NamePattern['item_class'];
type Extension = NamePattern['extension'];

/** The form as it is typed: every number as its text. */
interface Draft {
  label: string;
  enabled: boolean;
  scope: Scope;
  folder: string;
  itemLength: string;
  itemClass: ItemClass;
  sequenceLength: string;
  extension: Extension;
  target: string;
  /** The path of the target sub-bucket; "" for the target bucket itself. */
  targetSubBucket: string;
  /** Whether the target sub-bucket is a folder, not a sub-bucket yet: saving makes it one first. */
  targetFolder: boolean;
  /** The sub-buckets before the item, as typed (`target_prefix`); "" for none. */
  targetPrefix: string;
  /** The sub-buckets after the item, as typed (`target_suffix`); "" for none. */
  targetSuffix: string;
}

function draftOf(rule: TransformRule | undefined): Draft {
  const prefix = rule?.prefix ?? '';
  return {
    label: rule?.label ?? '',
    enabled: rule?.enabled ?? true,
    scope: prefix === '' ? 'bucket' : 'folder',
    folder: prefix,
    itemLength: String(rule?.pattern.item_length ?? 6),
    itemClass: rule?.pattern.item_class ?? 'digits',
    sequenceLength: String(rule?.pattern.sequence_length ?? 0),
    extension: rule?.pattern.extension ?? 'required',
    target: rule?.target_bucket ?? '',
    targetSubBucket: rule?.target_sub_bucket ?? '',
    targetFolder: false,
    targetPrefix: rule?.target_prefix ?? '',
    targetSuffix: rule?.target_suffix ?? '',
  };
}

/** What a field of sub-buckets around the item is sent as: trimmed; "" is none, and is never sent. */
function aroundOf(typed: string): string {
  return typed.trim();
}

/** What is wrong with a field of sub-buckets around the item, in the words given, or undefined: empty is none. */
function aroundFault(typed: string, words: string): string | undefined {
  const path = aroundOf(typed);
  return path === '' || isSubBucketPath(path) ? undefined : words;
}

/** A whole number as typed within bounds, or undefined. */
function wholeOf(text: string, least: number, most: number): number | undefined {
  const trimmed = text.trim();
  if (!/^\d{1,3}$/.test(trimmed)) {
    return undefined;
  }
  const value = Number(trimmed);
  return value >= least && value <= most ? value : undefined;
}

/**
 * What is wrong with a draft before it is sent, in words, or undefined. It
 * guides the typing and decides nothing: the API checks every rule again and
 * says what it refuses.
 */
function faultOf(draft: Draft): string | undefined {
  if (draft.scope === 'folder' && draft.folder === '') {
    return 'Type the folder the rule is for, or choose the whole bucket.';
  }
  if (wholeOf(draft.itemLength, 1, MOST_ITEM_LENGTH) === undefined) {
    return ITEM_LENGTH_RULE;
  }
  if (wholeOf(draft.sequenceLength, 0, MOST_SEQUENCE_LENGTH) === undefined) {
    return SEQUENCE_LENGTH_RULE;
  }
  if (draft.target === '') {
    return 'Choose the bucket the copies go to.';
  }
  return aroundFault(draft.targetPrefix, TARGET_PREFIX_RULE) ?? aroundFault(draft.targetSuffix, TARGET_SUFFIX_RULE);
}

/**
 * The rule a draft says, with the ID of the rule it edits: kept, so that the
 * copies it makes keep their names. Sent only once the draft is checked.
 */
function ruleOf(draft: Draft, id: string | undefined): TransformRule {
  const prefix = draft.scope === 'folder' ? draft.folder : '';
  const label = draft.label.trim();
  const before = aroundOf(draft.targetPrefix);
  const after = aroundOf(draft.targetSuffix);
  return {
    ...(id === undefined ? {} : { id }),
    ...(label === '' ? {} : { label }),
    enabled: draft.enabled,
    ...(prefix === '' ? {} : { prefix }),
    pattern: {
      item_length: wholeOf(draft.itemLength, 1, MOST_ITEM_LENGTH) ?? 1,
      item_class: draft.itemClass,
      sequence_length: wholeOf(draft.sequenceLength, 0, MOST_SEQUENCE_LENGTH) ?? 0,
      extension: draft.extension,
    },
    target_bucket: draft.target,
    ...(draft.targetSubBucket === '' ? {} : { target_sub_bucket: draft.targetSubBucket }),
    ...(before === '' ? {} : { target_prefix: before }),
    ...(after === '' ? {} : { target_suffix: after }),
  };
}

/**
 * The breadcrumb's tail after the target sub-bucket: `<item>/<GUID>.<ext>`
 * as one step, or with sub-buckets around the item (PLAN Goal AQ) a step
 * each - `north`, `<item>`, `photos`, `<GUID>.<ext>`. A field that is not a
 * path of sub-buckets yet is shown as typed.
 */
function tailOf(rule: TransformRule): string | string[] {
  const file = `<GUID>${rule.pattern.extension === 'none' ? '' : '.<ext>'}`;
  const before = rule.target_prefix ?? '';
  const after = rule.target_suffix ?? '';
  if (before === '' && after === '') {
    return `<item>/${file}`;
  }
  return [...(before === '' ? [] : before.split('/')), '<item>', ...(after === '' ? [] : after.split('/')), file];
}

interface RuleFormProps {
  /** The rule it begins with; undefined for a new one. */
  initial: TransformRule | undefined;
  action: Action;
  explain: Explain;
  onSave: (rule: TransformRule) => Promise<void>;
  onCancel: () => void;
}

/** One rule, built from parts, with the sentence it makes shown as it is built. */
function RuleForm({ initial, action, explain, onSave, onCancel }: RuleFormProps) {
  const folderHintId = useId();
  const patternHintId = useId();
  const summaryId = useId();
  const prefixHintId = useId();
  const suffixHintId = useId();
  const [draft, setDraft] = useState(() => draftOf(initial));
  // The folder the last save could not make a sub-bucket, or null: its refusal is said of it, not of the rules.
  const [notMade, setNotMade] = useState<{ bucket: string; path: string } | null>(null);
  // The folder the last save made a sub-bucket before the rules were refused, or null: it is said to stay one.
  const [madeOnly, setMadeOnly] = useState<{ bucket: string; path: string } | null>(null);
  const firstRef = useRef<HTMLInputElement>(null);
  useEffect(() => {
    firstRef.current?.focus();
  }, []);
  const change = (part: Partial<Draft>) => {
    setDraft((previous) => ({ ...previous, ...part }));
  };
  const submit = (event: FormEvent) => {
    event.preventDefault();
    const fault = faultOf(draft);
    if (fault !== undefined) {
      action.fail(new Error(fault));
      return;
    }
    const saved = ruleOf(draft, initial?.id);
    const folder = draft.targetFolder && draft.targetSubBucket !== '' ? draft.targetSubBucket : undefined;
    const target = draft.target;
    setNotMade(null);
    setMadeOnly(null);
    void action.run(async () => {
      // A rule's target is a sub-bucket the server has (ADR-0045): a folder
      // chosen is made one first - one that is there already counts as made
      // - and the rule is saved only once it is.
      if (folder !== undefined) {
        try {
          await makeFolderSubBucket(target, folder);
        } catch (error) {
          setNotMade({ bucket: target, path: folder });
          throw error;
        }
      }
      try {
        await onSave(saved);
      } catch (error) {
        // The folder is a sub-bucket now, whatever became of the rules.
        if (folder !== undefined) {
          setMadeOnly({ bucket: target, path: folder });
        }
        throw error;
      }
    });
  };
  const busy = action.busy;
  const numbersFault =
    wholeOf(draft.itemLength, 1, MOST_ITEM_LENGTH) === undefined
      ? ITEM_LENGTH_RULE
      : wholeOf(draft.sequenceLength, 0, MOST_SEQUENCE_LENGTH) === undefined
        ? SEQUENCE_LENGTH_RULE
        : undefined;
  const rule = ruleOf(draft, initial?.id);
  const example = exampleOf(rule.pattern);
  const prefixFault = aroundFault(draft.targetPrefix, TARGET_PREFIX_RULE);
  const suffixFault = aroundFault(draft.targetSuffix, TARGET_SUFFIX_RULE);
  const around = rule.target_prefix !== undefined || rule.target_suffix !== undefined;
  // How long the deepest path is, said only near the bound and only with
  // sub-buckets around the item: without them the target is bounded by levels.
  const lengthWords =
    around && prefixFault === undefined && suffixFault === undefined
      ? deepestPathWords(deepestPathBytes(rule))
      : undefined;
  const ruleExplain = around
    ? firstOf(
        (problem) => (namesMetadataLevel(problem) ? AROUND_NEEDS_LEVEL_14 : undefined),
        onCode('SubBucketTooDeep', AROUND_TOO_DEEP),
        explain,
      )
    : explain;

  return (
    <form
      className="form-grid lifecycle-form"
      onSubmit={submit}
      noValidate
      aria-label={initial === undefined ? 'New name transformation' : 'Change name transformation'}
    >
      <div className="field-full lifecycle-presets" role="group" aria-label="Start from an example">
        <span className="form-hint">Start from:</span>
        <button
          type="button"
          className="btn btn-outline-secondary btn-sm"
          title="0231231.jpg: the first 6 digits name the sub-bucket, the last digit is kept, the extension too"
          disabled={busy}
          onClick={() => {
            change({ itemLength: '6', itemClass: 'digits', sequenceLength: '1', extension: 'required' });
          }}
        >
          <span className="btn-text">{ALBIES_EXAMPLE}</span>
        </button>
      </div>
      <label className="field">
        <span>Label (optional)</span>
        <input
          ref={firstRef}
          className="form-control"
          name="label"
          maxLength={128}
          autoComplete="off"
          disabled={busy}
          value={draft.label}
          onChange={(event) => {
            change({ label: event.target.value });
          }}
        />
      </label>
      <label className="check lifecycle-enabled">
        <input
          className="form-check-input"
          type="checkbox"
          name="enabled"
          checked={draft.enabled}
          disabled={busy}
          onChange={(event) => {
            change({ enabled: event.target.checked });
          }}
        />{' '}
        Carry the rule out (off: it is kept and copies nothing)
      </label>
      <fieldset className="field-full access-group">
        <legend>Where</legend>
        <div className="access-choices">
          {(
            [
              ['bucket', 'Whole bucket'],
              ['folder', 'A folder'],
            ] as const
          ).map(([value, label]) => (
            <label className="check" key={value}>
              <input
                className="form-check-input"
                type="radio"
                name="scope"
                value={value}
                checked={draft.scope === value}
                disabled={busy}
                onChange={() => {
                  change({ scope: value });
                }}
              />
              <span>{label}</span>
            </label>
          ))}
        </div>
        {draft.scope === 'folder' ? (
          <>
            <label className="field">
              <span>Folder</span>
              <input
                className="form-control"
                name="prefix"
                maxLength={1024}
                placeholder="incoming/"
                autoCapitalize="none"
                autoComplete="off"
                spellCheck={false}
                aria-describedby={folderHintId}
                disabled={busy}
                value={draft.folder}
                onChange={(event) => {
                  change({ folder: event.target.value });
                }}
              />
            </label>
            <p id={folderHintId} className="form-hint">
              {draft.folder !== '' && !draft.folder.endsWith('/')
                ? `Without a slash at the end this is every key beginning with ${draft.folder}. End it with a slash to mean the folder alone.`
                : 'End it with a slash - incoming/ - to mean the folder and everything in it. Case counts.'}
            </p>
          </>
        ) : null}
      </fieldset>
      <fieldset className="field-full access-group">
        <legend>Name pattern</legend>
        <div className="transform-pattern">
          <label className="field">
            <span>Item: characters</span>
            <input
              className="form-control"
              name="item_length"
              inputMode="numeric"
              autoComplete="off"
              aria-describedby={patternHintId}
              disabled={busy}
              value={draft.itemLength}
              onChange={(event) => {
                change({ itemLength: event.target.value });
              }}
            />
          </label>
          <label className="field">
            <span>Item: made of</span>
            <select
              className="form-select"
              name="item_class"
              disabled={busy}
              value={draft.itemClass}
              onChange={(event) => {
                change({ itemClass: event.target.value === 'alnum' ? 'alnum' : 'digits' });
              }}
            >
              <option value="digits">Digits</option>
              <option value="alnum">Letters and digits</option>
            </select>
          </label>
          <label className="field">
            <span>Then a sequence of digits</span>
            <input
              className="form-control"
              name="sequence_length"
              inputMode="numeric"
              autoComplete="off"
              aria-describedby={patternHintId}
              disabled={busy}
              value={draft.sequenceLength}
              onChange={(event) => {
                change({ sequenceLength: event.target.value });
              }}
            />
          </label>
          <label className="field">
            <span>Extension</span>
            <select
              className="form-select"
              name="extension"
              disabled={busy}
              value={draft.extension}
              onChange={(event) => {
                const value = event.target.value;
                change({ extension: value === 'optional' || value === 'none' ? value : 'required' });
              }}
            >
              <option value="required">Kept, and required</option>
              <option value="optional">Kept when there is one</option>
              <option value="none">None: only names without one</option>
            </select>
          </label>
        </div>
        <p id={patternHintId} className="form-hint">
          {numbersFault ??
            `A name fits when it is exactly the item, then the sequence, then the extension - as ${example.name} does. The item names the sub-bucket; letters are lower-cased. The sequence (0 for none) is kept in the copy's metadata.`}
        </p>
      </fieldset>
      <TargetPicker
        value={draft.target}
        disabled={busy}
        onChange={(target) => {
          // Another bucket has other sub-buckets: the choice goes back to the bucket itself.
          change({ target, targetSubBucket: '', targetFolder: false });
        }}
      />
      {draft.target === '' ? null : (
        <TargetTree
          bucket={draft.target}
          value={draft.targetSubBucket}
          folder={draft.targetFolder}
          disabled={busy}
          tail={tailOf(rule)}
          onChange={(targetSubBucket, targetFolder) => {
            change({ targetSubBucket, targetFolder: targetFolder === true });
          }}
        />
      )}
      {draft.target === '' ? null : (
        <fieldset className="field-full access-group transform-around">
          <legend>Sub-buckets around the item (optional)</legend>
          <div className="transform-pattern">
            <label className="field">
              <span>Sub-buckets before the item</span>
              <input
                className="form-control"
                name="target_prefix"
                maxLength={MAX_SUB_BUCKET_PATH_BYTES}
                placeholder="north"
                autoCapitalize="none"
                autoComplete="off"
                spellCheck={false}
                aria-describedby={prefixHintId}
                aria-invalid={prefixFault === undefined ? undefined : true}
                disabled={busy}
                value={draft.targetPrefix}
                onChange={(event) => {
                  change({ targetPrefix: event.target.value });
                }}
              />
            </label>
            <label className="field">
              <span>Sub-buckets after the item</span>
              <input
                className="form-control"
                name="target_suffix"
                maxLength={MAX_SUB_BUCKET_PATH_BYTES}
                placeholder="photos"
                autoCapitalize="none"
                autoComplete="off"
                spellCheck={false}
                aria-describedby={suffixHintId}
                aria-invalid={suffixFault === undefined ? undefined : true}
                disabled={busy}
                value={draft.targetSuffix}
                onChange={(event) => {
                  change({ targetSuffix: event.target.value });
                }}
              />
            </label>
          </div>
          <p id={prefixHintId} className="form-hint">
            {prefixFault ??
              'Before the item: one or more sub-bucket names separated by / - north, or north/east - between the place chosen above and the item. Empty for none.'}
          </p>
          <p id={suffixHintId} className="form-hint">
            {suffixFault ??
              "After the item: one or more sub-bucket names separated by / - photos - inside the item's sub-bucket; the copies go into the last. Empty for none."}
          </p>
          <p className="form-hint">
            Each of them is made when it is missing, on the first copy that goes there, as the owner of the rules; the
            target sub-bucket chosen above is never made.
          </p>
          <div className="notice-region" role="status">
            {lengthWords === undefined ? null : <p className="bucket-facts-note">{lengthWords}</p>}
          </div>
        </fieldset>
      )}
      <div className="field-full lifecycle-summary" id={summaryId} aria-live="polite">
        <span className="form-hint">This rule says: </span>
        {numbersFault ?? transformSentenceOf(rule)}
        {draft.enabled ? null : ' It is kept turned off.'}
      </div>
      <div className="field-full">
        <ProblemNotice
          error={action.error}
          explain={notMade === null ? ruleExplain : folderNotMadeOf(notMade.bucket, notMade.path)}
        />
        <div className="notice-region" role="status">
          {madeOnly === null || action.error === null ? null : (
            <p className="bucket-facts-note">{folderMadeWords(madeOnly.bucket, madeOnly.path)}</p>
          )}
        </div>
      </div>
      <div className="form-actions d-flex flex-wrap gap-2">
        <button
          type="submit"
          className="btn btn-primary"
          aria-describedby={summaryId}
          disabled={busy}
          title={
            initial === undefined
              ? 'Add this rule to the name transformations of the bucket'
              : 'Save this rule in place of the one it was'
          }
        >
          <i className="bi bi-check-lg" aria-hidden="true" />{' '}
          <span className="btn-text">{initial === undefined ? 'Save rule' : 'Save changes'}</span>
        </button>
        <button
          type="button"
          className="btn btn-outline-secondary"
          disabled={busy}
          title="Close the form: nothing is sent"
          onClick={onCancel}
        >
          <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Cancel</span>
        </button>
      </div>
    </form>
  );
}

interface TargetTreeProps {
  bucket: string;
  value: string;
  /** Whether `value` is a folder, not a sub-bucket yet. */
  folder: boolean;
  disabled: boolean;
  /** What the breadcrumb ends with: one step, or a step each (PLAN Goal AQ). */
  tail: string | readonly string[];
  onChange: (path: string, folder?: boolean) => void;
}

/**
 * Where in the target bucket the copies go: the tree of its sub-buckets
 * (ADR-0045). Shown while a target bucket is chosen, it reads the
 * deployment's depth once - not for each bucket, nor at each key of a typed
 * name - and the tree starts afresh for each bucket. Until the depth was
 * answered the tree is offered as the contract allows. When it could not be
 * read for any reason but a 403 - below metadata level 12, a node of an
 * older release, no answer - no sub-bucket is offered: an older node would
 * keep the rule as one into the bucket itself. A rule saved with a path
 * still shows it, and can be moved into the bucket itself. The tree offers
 * the folders that are not sub-buckets too: one chosen is made a sub-bucket
 * when the rule is saved.
 */
function TargetTree({ bucket, value, folder, disabled, tail, onChange }: TargetTreeProps) {
  const depth = useSubBucketDepth();
  if (depth.state === 'unavailable') {
    return (
      <div className="field-full transform-target-tree">
        <p className="bucket-facts-note">{SUB_BUCKET_CHOICE_NEEDS_LEVEL_12}</p>
        {value === '' ? null : (
          <p className="bucket-facts-note">
            This rule copies into sub-bucket {value} of {bucket}, and keeps it unless the bucket itself is chosen.
          </p>
        )}
        <div className="d-flex flex-wrap gap-2">
          {value === '' ? null : (
            <button
              type="button"
              className="btn btn-outline-secondary btn-sm"
              disabled={disabled}
              title={`Copy into bucket ${bucket} itself, not into sub-bucket ${value}`}
              onClick={() => {
                onChange('', false);
              }}
            >
              <i className="bi bi-bucket" aria-hidden="true" /> <span className="btn-text">Into the bucket itself</span>
            </button>
          )}
          <button
            type="button"
            className="btn btn-outline-secondary btn-sm"
            disabled={disabled}
            title="Ask for the setting of sub-buckets again"
            onClick={depth.reload}
          >
            <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Try again</span>
          </button>
        </div>
      </div>
    );
  }
  return (
    <div className="field-full transform-target-tree">
      <span className="form-hint">
        Where in {bucket} the copies go: the bucket itself, or a sub-bucket of it. Choose one to see the sub-buckets
        inside it.
      </span>
      {depth.state === 'refused' ? <p className="bucket-facts-note">{SUB_BUCKET_LEVEL_NOT_KNOWN}</p> : null}
      <SubBucketTree
        bucket={bucket}
        value={value}
        maxDepth={depth.maxDepth}
        deepestChoice={MAX_TARGET_SUB_BUCKET_DEPTH}
        disabled={disabled}
        label={`Target sub-bucket in bucket ${bucket}`}
        crumbsLabel="Where the copies go"
        tail={tail}
        offerFolders
        onChange={onChange}
      />
      <div className="notice-region" role="status">
        {folder && value !== '' ? <p className="bucket-facts-note">{folderTargetWords(bucket, value)}</p> : null}
      </div>
    </div>
  );
}

interface TargetPickerProps {
  value: string;
  disabled: boolean;
  onChange: (name: string) => void;
}

/**
 * The bucket the copies go to, chosen from the buckets the API lists to the
 * caller; where it does not list them, the name is typed. Whether the caller
 * may write there is the API's to say when the rules are saved.
 */
function TargetPicker({ value, disabled, onChange }: TargetPickerProps) {
  const hintId = useId();
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/buckets', { signal })), []);
  const buckets = useLoad(load);
  if (buckets.data === undefined && buckets.loading) {
    return <Loading />;
  }
  const names = buckets.data?.map((one) => one.name) ?? [];
  if (value !== '' && !names.includes(value) && names.length > 0) {
    names.push(value);
  }
  const hint =
    'Copies go to <item>/<GUID>.<extension> there, or under the sub-bucket chosen below - into the sub-bucket of the item, made when missing. It may be this bucket. You need to be allowed to write there.';
  if (names.length > 0) {
    return (
      <>
        <label className="field">
          <span>Target bucket</span>
          <select
            className="form-select"
            name="target_bucket"
            aria-describedby={hintId}
            disabled={disabled}
            value={value}
            onChange={(event) => {
              onChange(event.target.value);
            }}
          >
            <option value="">Choose a bucket</option>
            {names.map((name) => (
              <option key={name} value={name}>
                {name}
              </option>
            ))}
          </select>
        </label>
        <p id={hintId} className="form-hint">
          {hint}
        </p>
      </>
    );
  }
  return (
    <>
      <label className="field">
        <span>Target bucket</span>
        <input
          className="form-control"
          name="target_bucket"
          maxLength={63}
          autoCapitalize="none"
          autoComplete="off"
          spellCheck={false}
          aria-describedby={hintId}
          disabled={disabled}
          value={value}
          onChange={(event) => {
            onChange(event.target.value);
          }}
        />
      </label>
      <p id={hintId} className="form-hint">
        {buckets.data === undefined ? 'The buckets could not be listed: type the name of one. ' : ''}
        {hint}
      </p>
    </>
  );
}

/** Why a rule would not copy a name, in words; a reason this console does not know, as it is. */
function missOf(result: TransformTest, rule: TransformRule | undefined): string {
  switch (result.reason) {
    case 'prefix':
      return rule?.prefix === undefined || rule.prefix === ''
        ? "not copied: the key is not under the rule's folder"
        : `not copied: the key is not under ${rule.prefix}`;
    case 'pattern':
      return 'not copied: the name does not fit the pattern';
    case undefined:
      return 'not copied';
    default:
      return `not copied: ${result.reason}`;
  }
}

/** What one rule makes of a name tried, in words. */
function resultOf(result: TransformTest, rule: TransformRule | undefined): string {
  if (!result.matched) {
    return missOf(result, rule);
  }
  const parts = [`item ${result.item ?? ''}`];
  if (result.sequence !== undefined && result.sequence !== '') {
    parts.push(`sequence ${result.sequence}`);
  }
  parts.push(
    result.extension === undefined || result.extension === '' ? 'no extension' : `extension ${result.extension}`,
  );
  return `copied to ${result.target_bucket}/${result.target_key ?? ''} - ${parts.join(', ')}`;
}

/**
 * A box to try a name against the enabled rules: what each makes of it, or
 * why it would not copy it. It reads the rules only; nothing is written.
 */
function TryAName({ bucket, rules }: { bucket: string; rules: TransformRule[] }) {
  const headingId = useId();
  const action = useAction();
  const [name, setName] = useState('');
  const [answer, setAnswer] = useState<{ name: string; results: TransformTest[] } | null>(null);
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (name === '') {
      action.fail(new Error('Type a file name, or a key, to try.'));
      return;
    }
    const tried = name;
    void action.run(async () => {
      setAnswer(null);
      const got = await unwrap(
        api.POST('/buckets/{bucket}/transformations/test', { params: { path: { bucket } }, body: { name: tried } }),
      );
      setAnswer({ name: tried, results: got.results });
    });
  };
  const nameOfResult = (result: TransformTest): string => {
    const index = rules.findIndex((rule) => rule.id === result.rule_id);
    const rule = rules[index];
    if (result.label !== undefined && result.label !== '') {
      return result.label;
    }
    return rule === undefined ? `Rule ${result.rule_id}` : nameOf(rule, index);
  };
  return (
    <section className="bucket-subsection" aria-labelledby={headingId}>
      <h4 id={headingId}>Try a name</h4>
      <form className="form-grid" onSubmit={submit} noValidate aria-label="Try a name">
        <label className="field">
          <span>File name or key</span>
          <input
            className="form-control"
            name="name"
            maxLength={1024}
            placeholder="0231231.jpg"
            autoCapitalize="none"
            autoComplete="off"
            spellCheck={false}
            disabled={action.busy}
            value={name}
            onChange={(event) => {
              setName(event.target.value);
            }}
          />
        </label>
        <div className="form-actions d-flex flex-wrap gap-2">
          <button
            type="submit"
            className="btn btn-outline-secondary"
            disabled={action.busy}
            title="Say what each enabled rule makes of this name: nothing is read or written"
          >
            <i className="bi bi-search" aria-hidden="true" /> <span className="btn-text">Try</span>
          </button>
        </div>
      </form>
      <ProblemNotice error={action.error} explain={TRANSFORMS_ON_AN_OLDER_NODE} />
      <div className="notice-region" role="status">
        {answer === null ? null : answer.results.length === 0 ? (
          <p className="bucket-facts-note">No rule is turned on: nothing would be copied.</p>
        ) : (
          <ul className="transform-results" aria-label={`What the rules make of ${answer.name}`}>
            {answer.results.map((result) => (
              <li key={result.rule_id} className={result.matched ? 'transform-result' : 'transform-result transform-miss'}>
                <strong>{nameOfResult(result)}</strong>:{' '}
                {resultOf(
                  result,
                  rules.find((rule) => rule.id === result.rule_id),
                )}
              </li>
            ))}
          </ul>
        )}
        {answer !== null && answer.results.some((result) => result.matched) ? (
          <p className="form-hint">A write is given its own GUID in place of the zeros.</p>
        ) : null}
      </div>
    </section>
  );
}

/** Where the transformations stand, in words; a state this console does not know, as it is. */
const STATES: Record<string, string> = {
  ok: 'Working',
  retrying: 'Retrying: a copy failed and is tried again, with a growing pause',
  stalled: 'Stalled: copies fail on every attempt, and somebody has to act',
  unsupported: 'Not known: the node that leads is of an older release',
};

function stateOf(state: string): string {
  return Object.hasOwn(STATES, state) ? (STATES[state] ?? state) : state;
}

/** The figures of a status, a phrase each. */
function figuresOf(status: TransformStatus): string[] {
  const figures = [
    `${countOf(status.pending)} waiting${status.oldest_pending_at === undefined ? '' : ` (the oldest written ${formatTime(status.oldest_pending_at)})`}`,
    `${countOf(status.copied)} copied`,
    `${countOf(status.already)} copied before`,
    `${countOf(status.failed)} failed and tried again`,
  ];
  if (status.lost > 0) {
    figures.push(`${countOf(status.lost)} never dealt with, as more waited than the deployment keeps: Run now copies them`);
  }
  return figures;
}

/** How the copies of new objects are getting on, as the node that leads says, with a way to ask again. */
function StatusPanel({ bucket }: { bucket: string }) {
  const headingId = useId();
  const load = useCallback(
    (signal: AbortSignal) =>
      unwrap(api.GET('/buckets/{bucket}/transformations/status', { params: { path: { bucket } }, signal })),
    [bucket],
  );
  const status = useLoad(load);
  let body: ReactNode;
  if (status.data === undefined && status.loading) {
    body = <Loading />;
  } else if (status.data === undefined && refused(status.error)) {
    body = <p className="bucket-facts-note">You may not see how the name transformations of this bucket are getting on.</p>;
  } else if (status.data === undefined) {
    body = (
      <LoadFailure
        error={status.error}
        explain={TRANSFORMS_ON_AN_OLDER_NODE}
        onRetry={status.reload}
        what="how the name transformations are getting on"
      />
    );
  } else {
    const data = status.data;
    body = (
      <div className="transform-status" aria-label="Status of the name transformations">
        <p className="mb-1">
          <strong>{stateOf(data.state)}.</strong> {figuresOf(data).join(' · ')}.
        </p>
        {data.skipped.length === 0 ? null : (
          <p className="mb-1">
            Skipped: {data.skipped.map((skip) => `${skipReasonOf(skip.reason)} (${countOf(skip.count)})`).join('; ')}.
          </p>
        )}
        {data.last_error_class === undefined ? null : (
          <p className="mb-1">The last failure: {data.last_error_class}.</p>
        )}
        <p className="form-hint mb-1">
          {data.last_success_at === undefined
            ? 'No object dealt with since the node that leads came to lead.'
            : `The last object dealt with ${formatTime(data.last_success_at)}.`}{' '}
          Counted since the node that leads came to lead; what Run now copies is counted in its activity.
        </p>
        {status.error === null ? null : (
          <ProblemNotice error={status.error} explain={TRANSFORMS_ON_AN_OLDER_NODE} />
        )}
      </div>
    );
  }
  return (
    <section className="bucket-subsection" aria-labelledby={headingId}>
      <h4 id={headingId}>Status</h4>
      {body}
      {status.data === undefined ? null : (
        <button
          type="button"
          className="btn btn-outline-secondary btn-sm"
          title="Ask the node that leads again how the transformations are getting on"
          onClick={status.reload}
        >
          <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Refresh</span>
        </button>
      )}
    </section>
  );
}

/**
 * Runs the enabled rules over the objects already in the bucket, or under a
 * prefix, as an activity: one copied already is counted, never copied twice.
 */
function RunNow({ bucket }: { bucket: string }) {
  const headingId = useId();
  const action = useAction();
  const [prefix, setPrefix] = useState('');
  const [started, setStarted] = useState(false);
  const submit = (event: FormEvent) => {
    event.preventDefault();
    setStarted(false);
    const under = prefix;
    void action.run(async () => {
      await unwrap(
        api.POST('/buckets/{bucket}/transformations/runs', {
          params: { path: { bucket } },
          body: under === '' ? {} : { prefix: under },
        }),
      );
      setStarted(true);
    });
  };
  const explain = firstOf(
    TRANSFORMS_ON_AN_OLDER_NODE,
    onCode('AccessDenied', `You may not run the name transformations of bucket ${bucket}.`),
    onCode('InvalidArgument', `Bucket ${bucket} has no rule turned on to run.`),
    onCode('Conflict', "A run of this bucket's transformations is already under way: see Activities."),
  );
  return (
    <section className="bucket-subsection" aria-labelledby={headingId}>
      <h4 id={headingId}>Run now</h4>
      <p className="form-hint">
        New objects are copied as they are written. Run now copies the objects already in the bucket whose names fit a
        rule that is turned on; one copied before is found and not copied again.
      </p>
      <form className="form-grid" onSubmit={submit} noValidate aria-label="Run the name transformations now">
        <label className="field">
          <span>Only keys beginning with (optional)</span>
          <input
            className="form-control"
            name="run_prefix"
            maxLength={1024}
            autoCapitalize="none"
            autoComplete="off"
            spellCheck={false}
            disabled={action.busy}
            value={prefix}
            onChange={(event) => {
              setPrefix(event.target.value);
            }}
          />
        </label>
        <div className="form-actions d-flex flex-wrap gap-2">
          <button
            type="submit"
            className="btn btn-outline-primary"
            disabled={action.busy}
            title="Copy the objects already in the bucket whose names fit a rule"
          >
            <i className="bi bi-play-fill" aria-hidden="true" /> <span className="btn-text">Run now</span>
          </button>
        </div>
      </form>
      <ProblemNotice error={action.error} explain={explain} />
      <div className="notice-region" role="status">
        {started ? (
          <p className="tag-said">
            Started - see <a href={ACTIVITIES_HREF}>Activities</a> to follow it.
          </p>
        ) : null}
      </div>
    </section>
  );
}
