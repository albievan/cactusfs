import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from 'react';

import {
  ApiError,
  api,
  isCsrfRefusal,
  unwrap,
  type NamePattern,
  type TransformationRules,
  type TransformRule,
  type TransformRuleTest,
  type TransformRuleV2,
  type TransformStatus,
} from '../api/client';
import { countOf } from '../deletions/state';
import { routeHref } from '../router';
import { ConfirmButton } from '../ui/ConfirmButton';
import { DropTabs, type DropTab } from '../ui/DropTabs';
import { formatTime } from '../ui/format';
import { useAction, useLoad, type Action } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { NameParts, namePartsOf, partDraftsOf, PART_LENGTH_RULE, type PartDraft } from '../ui/NameParts';
import { ProblemNotice } from '../ui/ProblemNotice';
import {
  isSubBucketPath,
  makeFolderSubBucket,
  MAX_SUB_BUCKET_NAME_BYTES,
  MAX_SUB_BUCKET_PATH_BYTES,
  MAX_TARGET_SUB_BUCKET_DEPTH,
  useDebounced,
  useSubBucketDepth,
} from '../ui/subBucketPages';
import { SubBucketTree } from '../ui/SubBucketTree';
import { firstOf, LoadFailure, olderNode, onCode, refused, Said, type Explain } from '../ui/sections';
import { TargetTemplate } from '../ui/TargetTemplate';
import {
  exampleOf,
  forSending,
  legacyOf,
  missReasonOf,
  MOST_ITEM_LENGTH,
  MOST_SEQUENCE_LENGTH,
  ownerOf,
  patternPartsOf,
  ruleSentenceOf,
  skipReasonOf,
  usesVersion4,
  warningOf,
  sequenceGuideExample,
  sequenceGuideOf,
  sequenceGuideTemplate,
  SEQUENCE_GUIDE_START,
  type SequenceGuide,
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
function ignoredTargetsOf(sent: TransformRuleV2[], answer: TransformationRules): IgnoredTarget[] {
  const ignored: IgnoredTarget[] = [];
  sent.forEach((rule, index) => {
    const wanted = rule.target.sub_bucket ?? '';
    const kept = answer.rules[index]?.target.sub_bucket ?? '';
    if (wanted !== kept) {
      ignored.push({ name: nameOf(rule, index), bucket: rule.target.bucket, sent: wanted, kept });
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
function ignoredAroundOf(sent: TransformRuleV2[], answer: TransformationRules): IgnoredAround[] {
  const ignored: IgnoredAround[] = [];
  sent.forEach((rule, index) => {
    const kept = answer.rules[index];
    const before = rule.target.prefix ?? '';
    const after = rule.target.suffix ?? '';
    if (before !== (kept?.target.prefix ?? '') || after !== (kept?.target.suffix ?? '')) {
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

/**
 * What is said when a rule of name parts, a target template, the item from
 * a folder or nested sub-buckets left out is refused with a 503 that names
 * the metadata level: they need entry schema 15 (ADR-0049), which a cluster
 * reaches once every node runs 0.13.0.
 */
export const BUILDER_NEEDS_LEVEL_15 =
  'Name parts, a target template, the item from a folder and leaving nested sub-buckets out need every node to run release 0.13.0 or later, with the cluster at metadata level 15: the rules were not changed. Save the rule as a simple pattern without a template, or once every node is upgraded.';

/** Whether a problem is a refusal below metadata level 15: a 503 that names the level and 15 as the level needed. */
export function needsLevel15(problem: { status: number; detail?: string }): boolean {
  return namesMetadataLevel(problem) && /\bfrom 15\b/.test(problem.detail ?? '');
}

/** How long the preview waits after the last change of the draft or the sample before it asks the API. */
export const PREVIEW_DELAY_MS = 300;

/** The presets of Albie's needs (Goal AS), by the words of their buttons. */
export const FIRST_SIX_THE_ITEM = 'First 6 digits the item, the rest ignored';
/** "The last 3 characters are a sub-bucket" (Goal AS, need 1). */
export const LAST_THREE_A_SUB_BUCKET = 'Last 3 characters a sub-bucket';
/** "The last 3 characters are a sequence that can be ignored" (Goal AS, need 1). */
export const LAST_THREE_IGNORED = 'Last 3 characters ignored';
/** "The last characters are a sequence to ignore, with text before and after the item" (Albie, 2026-12-20, Goal AV). */
export const SEQUENCE_THEN_ITEM = 'Last characters a sequence to ignore, text around the item';
/** "The sub-bucket is the item, numbered from 1" (Goal AS, need 4). */
export const FOLDER_ITEM_NUMBERED = 'The sub-bucket is the item, copies numbered 1..N';

/** What a rule is called in the list: its label, or its place in the list. */
function nameOf(rule: { label?: string }, index: number): string {
  return rule.label === undefined || rule.label === '' ? `Rule ${String(index + 1)}` : rule.label;
}

/**
 * The tab of the name transformations of a bucket (ADR-0044, PLAN BM.1),
 * beside Bucket details on the page of a bucket: closed at first and read
 * only once it is first opened, then kept. It holds one sentence per rule
 * with an example name, a switch, Edit and Remove; a form that builds a
 * rule from parts; a box to try a name; how the copies are getting on; and
 * Run now over the objects already there. Every change sends the whole list
 * as it is shown, for the API to keep or refuse; removing the last rule
 * removes the rules.
 */
export function transformationsTab(bucket: string, round = 0): DropTab {
  return {
    id: 'transformations',
    title: 'Transformations',
    what: 'the name transformations of this bucket',
    className: 'bucket-transformations',
    lazy: true,
    children: (open) => <TransformationsBody bucket={bucket} round={round} folded={!open} />,
  };
}

/**
 * The name transformations of a bucket as a tab of their own (PLAN BM.1),
 * closed at first. The page of a bucket shows them in BucketTabs; this strip
 * of one tab is kept for the tests of the transformations, which need no
 * details beside them.
 */
export function TransformationsSection({ bucket, round = 0 }: { bucket: string; round?: number }) {
  return <DropTabs label="About this bucket" tabs={[transformationsTab(bucket, round)]} />;
}

/** Which rule the form is open for: a new one, one of the list by its place, or none. */
type Editing = { kind: 'new' } | { kind: 'edit'; index: number } | null;

function TransformationsBody({ bucket, round, folded }: { bucket: string; round: number; folded: boolean }) {
  const load = useCallback(
    (signal: AbortSignal) =>
      unwrap(api.GET('/buckets/{bucket}/transformation-rules', { params: { path: { bucket } }, signal })),
    [bucket],
  );
  const loaded = useLoad(load);
  const action = useAction();
  // The rules as the API answered the last change with them: as they are kept.
  const [kept, setKept] = useState<TransformationRules | undefined>(undefined);
  const [said, setSaid] = useState<string | null>(null);
  const [editing, setEditing] = useState<Editing>(null);
  // Set once the API refused a change of the rules with 403: from then on
  // they are shown and not offered for change. The API has no way to tell
  // beforehand whether the caller holds s3:PutBucketTransformation.
  const [readOnly, setReadOnly] = useState(false);
  // A Refresh of the bucket (PLAN BI.1) reads the rules again while they
  // are shown; one pressed while they were folded, or while a rule was
  // being edited, reads them once they are shown again, the form closed.
  // The round they were first read in is not read twice.
  const { reload: reloadRules } = loaded;
  const [readRound, setReadRound] = useState(round);
  if (round !== readRound && !folded && editing === null) {
    setReadRound(round);
    setKept(undefined);
    reloadRules();
  }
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
    (problem) => (needsLevel15(problem) ? BUILDER_NEEDS_LEVEL_15 : undefined),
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
  const send = async (rules: TransformRuleV2[], words: string) => {
    setSaid(null);
    // Each rule is sent as it was answered, but for what is only answered:
    // a rule of a pattern stays one, and its document keeps its version.
    const list = rules.map(forSending);
    const answer = await unwrap(
      api.PUT('/buckets/{bucket}/transformation-rules', { params: { path: { bucket } }, body: { rules: list } }),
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
  const put = (list: TransformRuleV2[], words: string) => guarded(() => send(list, words));
  const removeAll = (words: string) =>
    guarded(async () => {
      setSaid(null);
      await unwrap(api.DELETE('/buckets/{bucket}/transformation-rules', { params: { path: { bucket } } }));
      setKept({ rules: [], version: config.version });
      setSaid(words);
    });

  const save = async (rule: TransformRuleV2) => {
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
        A transformation copies each new object whose file name fits a pattern, or the name parts you build, into a
        target bucket: by default into the sub-bucket named by the item, with a GUID for a name and the extension kept;
        with a target template, wherever and named however the template says. The source is never changed.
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
                  <span className="lifecycle-rule-name">
                    {name}
                    {rule.numbered === true ? (
                      <span
                        className="badge transform-numbered"
                        title="The copies of each item are numbered 1, 2, 3 and on, in the order the objects were written"
                      >
                        Numbered 1..N
                      </span>
                    ) : null}
                  </span>
                  <span className="lifecycle-rule-sentence">{ruleSentenceOf(rule)}</span>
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
          bucket={bucket}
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

type Scope = 'bucket' | 'tree' | 'folder';
type ItemClass = NamePattern['item_class'];
type Extension = NamePattern['extension'];
/** How the form reads a name: a pattern (item, then a sequence) or name parts (ADR-0049). */
type NameMode = 'pattern' | 'parts';
/** Where the item comes from: the name, or the sub-bucket the object is in. */
type ItemFrom = 'name' | 'folder';

/** The form as it is typed: every number as its text. */
interface Draft {
  label: string;
  enabled: boolean;
  scope: Scope;
  folder: string;
  /** The path of the sub-bucket or folder chosen in the tree of the source bucket; "" for the bucket itself. */
  tree: string;
  /** Whether keys in sub-buckets below the scope are included; off sends `exclude_nested`. */
  includeNested: boolean;
  nameMode: NameMode;
  itemFrom: ItemFrom;
  itemLength: string;
  itemClass: ItemClass;
  sequenceLength: string;
  /** The name parts, a row each. */
  parts: PartDraft[];
  /** Whether the parts were changed: until they are, they follow the pattern. */
  partsTouched: boolean;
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
  /** The target template, as typed; "" for none. */
  template: string;
}

function draftOf(rule: TransformRuleV2 | undefined): Draft {
  const prefix = rule?.scope.prefix ?? '';
  const pattern = rule?.pattern;
  const name = rule?.name;
  const itemLength = String(pattern?.item_length ?? 6);
  const itemClass = pattern?.item_class ?? 'digits';
  const sequenceLength = String(pattern?.sequence_length ?? 0);
  return {
    label: rule?.label ?? '',
    enabled: rule?.enabled ?? true,
    scope: prefix === '' ? 'bucket' : 'folder',
    folder: prefix,
    tree: '',
    includeNested: rule?.scope.exclude_nested !== true,
    nameMode: name === undefined ? 'pattern' : 'parts',
    itemFrom: name?.item_from === 'folder' ? 'folder' : 'name',
    itemLength,
    itemClass,
    sequenceLength,
    parts: partDraftsOf(name?.parts ?? patternPartsOf(patternOf({ itemLength, itemClass, sequenceLength }))),
    partsTouched: name !== undefined,
    extension: name?.extension ?? pattern?.extension ?? 'required',
    target: rule?.target.bucket ?? '',
    targetSubBucket: rule?.target.sub_bucket ?? '',
    targetFolder: false,
    targetPrefix: rule?.target.prefix ?? '',
    targetSuffix: rule?.target.suffix ?? '',
    template: rule?.target.template ?? '',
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

/** The pattern the fields of a draft say; a number not typed yet as the least it may be. */
function patternOf(draft: Pick<Draft, 'itemLength' | 'itemClass' | 'sequenceLength'>, extension: Extension = 'required'): NamePattern {
  return {
    item_length: wholeOf(draft.itemLength, 1, MOST_ITEM_LENGTH) ?? 1,
    item_class: draft.itemClass,
    sequence_length: wholeOf(draft.sequenceLength, 0, MOST_SEQUENCE_LENGTH) ?? 0,
    extension,
  };
}

/**
 * What is wrong with the numbers of a draft's name as typed, in words, or
 * undefined: a pattern's lengths, or a part's. Only that a number is a
 * number within the contract's bounds; what the parts say is the API's.
 */
function nameFault(draft: Draft): string | undefined {
  if (draft.nameMode === 'parts') {
    return namePartsOf(draft.parts) === undefined ? PART_LENGTH_RULE : undefined;
  }
  if (wholeOf(draft.itemLength, 1, MOST_ITEM_LENGTH) === undefined) {
    return ITEM_LENGTH_RULE;
  }
  if (wholeOf(draft.sequenceLength, 0, MOST_SEQUENCE_LENGTH) === undefined) {
    return SEQUENCE_LENGTH_RULE;
  }
  return undefined;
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
  const name = nameFault(draft);
  if (name !== undefined) {
    return name;
  }
  if (draft.target === '') {
    return 'Choose the bucket the copies go to.';
  }
  const guide = guideOfDraft(draft);
  if (guide !== undefined) {
    const fault = guideFault(guide);
    if (fault !== undefined) {
      return fault;
    }
  }
  return aroundFault(draft.targetPrefix, TARGET_PREFIX_RULE) ?? aroundFault(draft.targetSuffix, TARGET_SUFFIX_RULE);
}

/** The prefix a draft's scope says: none for the whole bucket, the path and a slash for a node of the tree. */
function prefixOf(draft: Draft): string {
  switch (draft.scope) {
    case 'folder':
      return draft.folder;
    case 'tree':
      return draft.tree === '' ? '' : `${draft.tree}/`;
    default:
      return '';
  }
}

/**
 * The rule a draft says, with the ID of the rule it edits: kept, so that the
 * copies it makes keep their names. A rule of a pattern is sent with only
 * what a pattern's rule has, unless a feature of version 4 is used: so a
 * rule of an older release saved again stays what it was. Sent only once
 * the draft is checked; tried as it is typed.
 */
function ruleOf(draft: Draft, id: string | undefined): TransformRuleV2 {
  const prefix = prefixOf(draft);
  const label = draft.label.trim();
  const before = aroundOf(draft.targetPrefix);
  const after = aroundOf(draft.targetSuffix);
  const template = draft.template.trim();
  return {
    ...(id === undefined ? {} : { id }),
    ...(label === '' ? {} : { label }),
    enabled: draft.enabled,
    scope: {
      ...(prefix === '' ? {} : { prefix }),
      ...(draft.includeNested ? {} : { exclude_nested: true }),
    },
    ...(draft.nameMode === 'pattern'
      ? { pattern: patternOf(draft, draft.extension) }
      : {
          name: {
            parts: namePartsOf(draft.parts) ?? [],
            extension: draft.extension,
            ...(draft.itemFrom === 'folder' ? { item_from: 'folder' as const } : {}),
          },
        }),
    target: {
      bucket: draft.target,
      ...(draft.targetSubBucket === '' ? {} : { sub_bucket: draft.targetSubBucket }),
      ...(before === '' ? {} : { prefix: before }),
      ...(after === '' ? {} : { suffix: after }),
      ...(template === '' ? {} : { template }),
    },
  };
}

/**
 * The breadcrumb's tail after the target sub-bucket: `<item>/<GUID>.<ext>`
 * as one step, or with sub-buckets around the item (PLAN Goal AQ) a step
 * each - `north`, `<item>`, `photos`, `<GUID>.<ext>`; with a target
 * template, its steps as they are written - `{sub1}`, `{item}`,
 * `{item}_{n:4}.{ext}`. A field that is not a path of sub-buckets yet is
 * shown as typed.
 */
function tailOf(rule: TransformRuleV2): string | string[] {
  const template = rule.target.template ?? '';
  if (template !== '') {
    const steps = template.split('/');
    return steps.length === 1 ? template : steps;
  }
  const extension = rule.name?.extension ?? rule.pattern?.extension ?? 'required';
  const file = `<GUID>${extension === 'none' ? '' : '.<ext>'}`;
  const before = rule.target.prefix ?? '';
  const after = rule.target.suffix ?? '';
  if (before === '' && after === '') {
    return `<item>/${file}`;
  }
  return [...(before === '' ? [] : before.split('/')), '<item>', ...(after === '' ? [] : after.split('/')), file];
}

/** The name parts of a guide as the form holds them: the item - the rest, letters and digits - then the characters ignored, as typed. */
function guidePartsOf(guide: SequenceGuide): PartDraft[] {
  return [
    { key: 1, role: 'item', sizing: 'rest', length: '', class: 'alnum', text: '' },
    { key: 2, role: 'ignore', sizing: 'fixed', length: guide.length, class: 'any', text: '' },
  ];
}

/** The guide a draft is, or undefined: only name parts read from the name, with the extension required, can be one. */
function guideOfDraft(draft: Draft): SequenceGuide | undefined {
  return draft.nameMode === 'parts' && draft.itemFrom === 'name' && draft.extension === 'required'
    ? sequenceGuideOf(draft.parts, draft.template)
    : undefined;
}

/** The names Windows reserves, which no directory of a template may be (the API's `isWindowsReserved`). */
const WINDOWS_RESERVED = /^(con|prn|aux|nul|com[0-9]|lpt[0-9])$/i;

/** What is wrong with a text before or after the item, or undefined: empty is none. */
function guideTextFault(typed: string): string | undefined {
  const path = typed.trim();
  if (path === '') {
    return undefined;
  }
  return isSubBucketPath(path) && !path.split('/').some((name) => WINDOWS_RESERVED.test(name)) ? undefined : GUIDE_TEXT_RULE;
}

/** What is said while the text before the item is not typed and the key begins with the item. */
export const GUIDE_BEFORE_NEEDED =
  'Type the text before the item: the key is <item>/<text before>/<item>/<GUID>.<ext>. Or untick "Begin with the item" for <item>/<GUID>.<ext>.';

/** What is said of text before or after the item that is not a path of sub-bucket names. */
export const GUIDE_TEXT_RULE =
  'The text before and after the item is one or more sub-bucket names separated by / - photos, or photos/large - each 1 to 63 lower-case letters, digits and hyphens, beginning and ending with a letter or digit, and not a name Windows reserves (con, aux, nul, com1..).';

/** What is wrong with a guide as typed, in words, or undefined: a hint, the API judges the rule. */
function guideFault(guide: SequenceGuide): string | undefined {
  if (guide.leading && guide.before.trim() === '') {
    return GUIDE_BEFORE_NEEDED;
  }
  return guideTextFault(guide.before) ?? guideTextFault(guide.after);
}

/** A preset of the form: what its button says, its hint, and what it sets. */
interface Preset {
  words: string;
  title: string;
  set: Partial<Draft>;
}

/**
 * What every preset starts from, before what it sets: the whole bucket with
 * nested sub-buckets, no target template and no sub-buckets around the item.
 * A preset says a whole rule but for its label, switch and target, so that
 * nothing of the rule before stays behind it unseen.
 */
const PRESET_BASE: Partial<Draft> = {
  scope: 'bucket',
  folder: '',
  tree: '',
  includeNested: true,
  template: '',
  targetPrefix: '',
  targetSuffix: '',
};

/**
 * The presets of the form: Albie's example name as a pattern, and his
 * needs of Goal AS as name parts - the first characters the item, the last
 * ones a sub-bucket or ignored, the sub-bucket the item with numbered
 * copies. Each fills the form; the API judges what it then says.
 */
const PRESETS: readonly Preset[] = [
  {
    words: ALBIES_EXAMPLE,
    title: '0231231.jpg: the first 6 digits name the sub-bucket, the last digit is kept, the extension too',
    set: { itemLength: '6', itemClass: 'digits', sequenceLength: '1', extension: 'required', nameMode: 'pattern', itemFrom: 'name' },
  },
  {
    words: FIRST_SIX_THE_ITEM,
    title: '023123-front.jpg: the first 6 digits are the item, whatever follows them is ignored',
    set: {
      nameMode: 'parts',
      itemFrom: 'name',
      partsTouched: true,
      extension: 'required',
      template: '',
      parts: partDraftsOf([
        { length: 6, class: 'digits', role: 'item' },
        { rest: true, class: 'any', role: 'ignore' },
      ]),
    },
  },
  {
    words: LAST_THREE_A_SUB_BUCKET,
    title: 'chair01nth.jpg: the last 3 letters or digits name a sub-bucket, what comes before them is the item',
    set: {
      nameMode: 'parts',
      itemFrom: 'name',
      partsTouched: true,
      extension: 'required',
      template: '{sub1}/{item}/{uuid}.{ext}',
      parts: partDraftsOf([
        { rest: true, class: 'alnum', role: 'item' },
        { length: 3, class: 'alnum', role: 'sub' },
      ]),
    },
  },
  {
    words: LAST_THREE_IGNORED,
    title: 'chair01_v2.jpg: the last 3 characters are ignored, what comes before them is the item',
    set: {
      nameMode: 'parts',
      itemFrom: 'name',
      partsTouched: true,
      extension: 'required',
      template: '',
      parts: partDraftsOf([
        { rest: true, class: 'alnum', role: 'item' },
        { length: 3, class: 'any', role: 'ignore' },
      ]),
    },
  },
  {
    words: SEQUENCE_THEN_ITEM,
    title:
      'cd269801124879.webp: the last 3 characters (879) are ignored, cd269801124 is the item; copied to cd269801124/<text before>/cd269801124/<GUID>.webp',
    set: {
      nameMode: 'parts',
      itemFrom: 'name',
      partsTouched: true,
      extension: 'required',
      parts: guidePartsOf(SEQUENCE_GUIDE_START),
      template: sequenceGuideTemplate(SEQUENCE_GUIDE_START),
    },
  },
  {
    words: FOLDER_ITEM_NUMBERED,
    title: 'chair01/anything.jpg: the sub-bucket chair01 is the item; its copies are chair01_0001.jpg, chair01_0002.jpg and on',
    set: {
      nameMode: 'parts',
      itemFrom: 'folder',
      partsTouched: true,
      extension: 'optional',
      template: '{item}/{item}_{n:4}.{ext}',
      parts: partDraftsOf([{ rest: true, class: 'any', role: 'ignore' }]),
    },
  },
];

interface RuleFormProps {
  /** The bucket the rule is of: its tree offers the scope, and the preview asks it. */
  bucket: string;
  /** The rule it begins with; undefined for a new one. */
  initial: TransformRuleV2 | undefined;
  action: Action;
  explain: Explain;
  onSave: (rule: TransformRuleV2) => Promise<void>;
  onCancel: () => void;
}

/** One rule, built from parts, with the sentence it makes shown as it is built and a preview from the API. */
function RuleForm({ bucket, initial, action, explain, onSave, onCancel }: RuleFormProps) {
  const folderHintId = useId();
  const nestedHintId = useId();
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
  // Name parts, until they are changed, are the pattern's: a rule of a
  // pattern given parts starts from the same name.
  const toParts = (previous: Draft): PartDraft[] =>
    previous.partsTouched ? previous.parts : partDraftsOf(patternPartsOf(patternOf(previous)));
  const chooseNameMode = (nameMode: NameMode) => {
    setDraft((previous) => ({
      ...previous,
      nameMode,
      parts: nameMode === 'parts' ? toParts(previous) : previous.parts,
      // The item comes from a folder only with name parts.
      itemFrom: nameMode === 'pattern' ? 'name' : previous.itemFrom,
    }));
  };
  const chooseItemFrom = (itemFrom: ItemFrom) => {
    setDraft((previous) => {
      if (itemFrom === 'name') {
        return { ...previous, itemFrom };
      }
      // With the item from the folder no part is the item: a part that was
      // is offered as ignored, which the person may change.
      const parts = toParts(previous).map((part) => (part.role === 'item' ? { ...part, role: 'ignore' as const } : part));
      return { ...previous, itemFrom, nameMode: 'parts', parts, partsTouched: true };
    });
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
  const numbersFault = nameFault(draft);
  const rule = ruleOf(draft, initial?.id);
  const legacy = legacyOf(rule);
  const example = exampleOf(patternOf(draft, draft.extension));
  const prefixFault = aroundFault(draft.targetPrefix, TARGET_PREFIX_RULE);
  const suffixFault = aroundFault(draft.targetSuffix, TARGET_SUFFIX_RULE);
  const around = rule.target.prefix !== undefined || rule.target.suffix !== undefined;
  // How long the deepest path is, said only near the bound and only with
  // sub-buckets around the item of a pattern's rule: without them the target
  // is bounded by levels, and with name parts the API says it.
  const lengthWords =
    around && legacy !== undefined && prefixFault === undefined && suffixFault === undefined
      ? deepestPathWords(deepestPathBytes(legacy))
      : undefined;
  const version4 = usesVersion4(rule);
  const ruleExplain = firstOf(
    (problem) => ((version4 && namesMetadataLevel(problem)) || needsLevel15(problem) ? BUILDER_NEEDS_LEVEL_15 : undefined),
    around
      ? firstOf(
          (problem) => (namesMetadataLevel(problem) ? AROUND_NEEDS_LEVEL_14 : undefined),
          onCode('SubBucketTooDeep', AROUND_TOO_DEEP),
        )
      : () => undefined,
    explain,
  );
  const guide = guideOfDraft(draft);
  const subParts = draft.nameMode === 'parts' ? draft.parts.filter((part) => part.role === 'sub').length : 0;
  // The preview is asked with the draft as it is: without a target bucket
  // yet, the source bucket stands in for it, which changes no key.
  // The preview waits too while the fields of the preset do not say a template yet.
  const preview =
    numbersFault === undefined &&
    (guide === undefined || guideFault(guide) === undefined) &&
    !(draft.scope === 'folder' && draft.folder === '')
      ? { ...rule, target: { ...rule.target, bucket: draft.target === '' ? bucket : draft.target } }
      : undefined;

  return (
    <form
      className="form-grid lifecycle-form"
      onSubmit={submit}
      noValidate
      aria-label={initial === undefined ? 'New name transformation' : 'Change name transformation'}
    >
      <div className="field-full lifecycle-presets" role="group" aria-label="Start from an example">
        <span className="form-hint">Start from:</span>
        {PRESETS.map((preset) => (
          <button
            key={preset.words}
            type="button"
            className="btn btn-outline-secondary btn-sm"
            title={preset.title}
            disabled={busy}
            onClick={() => {
              change({ ...PRESET_BASE, ...preset.set });
            }}
          >
            <span className="btn-text">{preset.words}</span>
          </button>
        ))}
      </div>
      {guide === undefined ? null : (
        <SequenceGuideFields
          guide={guide}
          disabled={busy}
          onChange={(next) => {
            change({ parts: guidePartsOf(next), partsTouched: true, template: sequenceGuideTemplate(next) });
          }}
        />
      )}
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
              ['tree', 'A sub-bucket'],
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
        {draft.scope === 'tree' ? (
          <div className="transform-source-tree">
            <span className="form-hint">
              The rule is about the objects in what is chosen: the bucket itself, or a sub-bucket or folder of it. Choose
              one to see the sub-buckets inside it.
            </span>
            <SubBucketTree
              bucket={bucket}
              value={draft.tree}
              disabled={busy}
              label={`Where in bucket ${bucket} the rule looks`}
              crumbsLabel="Where the rule looks"
              offerFolders
              onChange={(tree) => {
                change({ tree });
              }}
            />
          </div>
        ) : null}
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
        <label className="form-check form-switch">
          <input
            className="form-check-input"
            type="checkbox"
            role="switch"
            name="include_nested"
            aria-describedby={nestedHintId}
            checked={draft.includeNested}
            disabled={busy}
            onChange={(event) => {
              change({ includeNested: event.target.checked });
            }}
          />
          <span className="form-check-label">Include nested sub-buckets</span>
        </label>
        <p id={nestedHintId} className="form-hint">
          {draft.includeNested
            ? 'Objects in sub-buckets below the place chosen are included too.'
            : "Only the objects directly in the place chosen - or directly in the item's sub-bucket - are copied; deeper ones are left out."}
        </p>
      </fieldset>
      <fieldset className="field-full access-group">
        <legend>Name</legend>
        <div className="access-choices" role="radiogroup" aria-label="Item">
          <span className="form-hint">Item:</span>
          {(
            [
              ['name', 'From the file name'],
              ['folder', 'The sub-bucket the object is in'],
            ] as const
          ).map(([value, label]) => (
            <label className="check" key={value}>
              <input
                className="form-check-input"
                type="radio"
                name="item_from"
                value={value}
                checked={draft.itemFrom === value}
                disabled={busy}
                onChange={() => {
                  chooseItemFrom(value);
                }}
              />
              <span>{label}</span>
            </label>
          ))}
        </div>
        <div className="access-choices" role="radiogroup" aria-label="Read the name as">
          <span className="form-hint">Read the name as:</span>
          {(
            [
              ['pattern', 'A simple pattern'],
              ['parts', 'Name parts'],
            ] as const
          ).map(([value, label]) => (
            <label className="check" key={value}>
              <input
                className="form-check-input"
                type="radio"
                name="name_mode"
                value={value}
                checked={draft.nameMode === value}
                disabled={busy}
                onChange={() => {
                  chooseNameMode(value);
                }}
              />
              <span>{label}</span>
            </label>
          ))}
        </div>
        {draft.nameMode === 'pattern' ? (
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
          </div>
        ) : (
          <NameParts
            parts={draft.parts}
            disabled={busy}
            onChange={(parts) => {
              change({ parts, partsTouched: true });
            }}
          />
        )}
        <div className="transform-pattern">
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
            (draft.nameMode === 'pattern'
              ? `A name fits when it is exactly the item, then the sequence, then the extension - as ${example.name} does. The item names the sub-bucket; letters are lower-cased. The sequence (0 for none) is kept in the copy's metadata.`
              : draft.itemFrom === 'folder'
                ? 'The item is the sub-bucket below the place chosen that the object is in; the parts read the rest of the name. Try a name below to see what is read.'
                : 'A name fits when it is exactly the parts, in order, then the extension. Try a name below to see what is read.')}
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
      {draft.target === '' ? null : (
        <fieldset className="field-full access-group transform-template">
          <legend>Where and what the copies are called (optional)</legend>
          <TargetTemplate
            value={draft.template}
            subs={subParts}
            disabled={busy}
            onChange={(template) => {
              change({ template });
            }}
          />
        </fieldset>
      )}
      <div className="field-full lifecycle-summary" id={summaryId} aria-live="polite">
        <span className="form-hint">This rule says: </span>
        {numbersFault ?? ruleSentenceOf(rule)}
        {draft.enabled ? null : ' It is kept turned off.'}
      </div>
      {version4 ? (
        <p className="field-full form-hint transform-level-note">
          This rule uses name parts, a target template, the item from a folder or leaves nested sub-buckets out: it is
          kept only once every node runs release 0.13.0 or later (metadata level 15).
        </p>
      ) : null}
      <RulePreview bucket={bucket} rule={preview} targetChosen={draft.target !== ''} />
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

/** What the preview was asked, as it was sent, and what the API answered it. */
interface PreviewAnswer {
  /** The request, as text: an answer is shown only while the draft and the sample are still what was asked. */
  asked: string;
  result?: TransformRuleTest | undefined;
  error?: unknown;
}

/** What is said of a preview the API could not make. */
function previewFaultOf(error: unknown): string {
  if (error instanceof ApiError) {
    const { status, title, detail } = error.problem;
    const said = detail === undefined || detail === '' ? title : detail;
    if (status === 400) {
      return `The rule cannot be kept as it is: ${said}`;
    }
    return TRANSFORMS_ON_AN_OLDER_NODE(error.problem) ?? `The preview could not be made: ${said}`;
  }
  return `The preview could not be made: ${error instanceof Error ? error.message : String(error)}`;
}

interface RulePreviewProps {
  bucket: string;
  /** The draft as it is tried, or undefined while a number of it is not one. */
  rule: TransformRuleV2 | undefined;
  /** Whether a target bucket is chosen: without one the key is shown without it. */
  targetChosen: boolean;
}

/**
 * A live preview of the draft (ADR-0049): a sample name typed is tried with
 * the rule as it is built, by the API (`/transformation-rules/test` with the
 * draft), a moment after the last change, and the latest answer wins - an
 * earlier request is given up. It shows the item, the sub-buckets, the
 * sequence, whether the copies are numbered, the copy's key and the
 * warnings, or why the name is not copied or why the rule cannot be kept.
 * Nothing is read or written; no rule is read anywhere but in the server.
 */
function RulePreview({ bucket, rule, targetChosen }: RulePreviewProps) {
  const sampleHintId = useId();
  const [sample, setSample] = useState('');
  const asked = sample === '' || rule === undefined ? undefined : JSON.stringify({ name: sample, rule });
  const settled = useDebounced(asked, PREVIEW_DELAY_MS);
  const [answer, setAnswer] = useState<PreviewAnswer | null>(null);
  // Asked again with Try again: the same draft and sample, a new request.
  const [retry, setRetry] = useState(0);
  useEffect(() => {
    if (settled === undefined) {
      return;
    }
    const controller = new AbortController();
    const body = JSON.parse(settled) as { name: string; rule: TransformRuleV2 };
    unwrap(
      api.POST('/buckets/{bucket}/transformation-rules/test', {
        params: { path: { bucket } },
        body,
        signal: controller.signal,
      }),
    ).then(
      (got) => {
        if (!controller.signal.aborted) {
          setAnswer({ asked: settled, result: got.results[0] });
        }
      },
      (error: unknown) => {
        if (!controller.signal.aborted) {
          setAnswer({ asked: settled, error });
        }
      },
    );
    return () => {
      controller.abort();
    };
  }, [bucket, settled, retry]);
  const current = answer !== null && asked !== undefined && answer.asked === asked ? answer : null;
  const waiting = sample !== '' && rule !== undefined && current === null;
  // A refusal of the draft (400) changes only with the draft; any other
  // failure - no answer, no leader, an older node - may pass when asked again.
  const retryable =
    current?.error !== undefined && !(current.error instanceof ApiError && current.error.problem.status === 400);

  // Only what was answered is in the live region: "Trying" is not announced.
  let body: ReactNode;
  if (sample === '' || waiting) {
    body = null;
  } else if (rule === undefined) {
    body = <p className="form-hint">The preview waits until every number of the name is one.</p>;
  } else if (current === null) {
    body = null;
  } else if (current.error !== undefined) {
    body = <p className="bucket-facts-note transform-preview-fault">{previewFaultOf(current.error)}</p>;
  } else if (current.result === undefined) {
    body = <p className="bucket-facts-note">The API said nothing of the rule.</p>;
  } else {
    body = <PreviewResult name={sample} result={current.result} targetChosen={targetChosen} />;
  }
  return (
    <fieldset className="field-full access-group transform-preview">
      <legend>Preview</legend>
      <label className="field">
        <span>Sample object name</span>
        <input
          className="form-control"
          name="sample"
          maxLength={1024}
          placeholder="0231231.jpg"
          autoCapitalize="none"
          autoComplete="off"
          spellCheck={false}
          aria-describedby={sampleHintId}
          value={sample}
          onChange={(event) => {
            setSample(event.target.value);
          }}
          onKeyDown={(event) => {
            // Enter tries the name, as typing does; it does not save the rule.
            if (event.key === 'Enter') {
              event.preventDefault();
            }
          }}
        />
      </label>
      <p id={sampleHintId} className="form-hint">
        A key or a bare file name: the server says what this rule, as it is now, makes of it. Nothing is read or
        written.
      </p>
      {waiting ? <p className="form-hint transform-preview-waiting">Trying {sample}…</p> : null}
      <div className="notice-region" role="status" aria-label="Preview of the rule">
        {body}
      </div>
      {retryable ? (
        <button
          type="button"
          className="btn btn-outline-secondary btn-sm"
          title="Ask the server again what this rule makes of the sample name"
          onClick={() => {
            setAnswer(null);
            setRetry((count) => count + 1);
          }}
        >
          <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Try again</span>
        </button>
      ) : null}
    </fieldset>
  );
}

/** What a draft made of a sample name: its parts and the copy's key, or why it is not copied. */
function PreviewResult({ name, result, targetChosen }: { name: string; result: TransformRuleTest; targetChosen: boolean }) {
  if (!result.matched) {
    return (
      <p className="transform-miss">
        {name} is not copied: {result.reason === undefined ? 'no reason was given' : missReasonOf(result.reason)}.
      </p>
    );
  }
  const warnings = result.warnings ?? [];
  const bucketShown = targetChosen ? result.target_bucket : '<target bucket>';
  const facts: [string, string][] = [['Item', result.item ?? '']];
  (result.subs ?? []).forEach((sub, index) => {
    facts.push([`Sub-bucket ${String(index + 1)}`, sub]);
  });
  if (result.sequence !== undefined && result.sequence !== '') {
    facts.push(['Sequence', result.sequence]);
  }
  facts.push(['Extension', result.extension === undefined || result.extension === '' ? 'none' : result.extension]);
  facts.push(['Copied to', `${bucketShown}/${result.target_key ?? ''}`]);
  return (
    <>
      <dl className="transform-preview-facts" aria-label={`What the rule makes of ${name}`}>
        {facts.map(([term, value]) => (
          <div key={term} className="transform-preview-fact">
            <dt>{term}</dt>
            <dd>{value}</dd>
          </div>
        ))}
      </dl>
      {result.numbered ? (
        <p className="form-hint">
          <span className="badge transform-numbered">Numbered 1..N</span> The copies of each item are numbered 1, 2, 3
          and on, in the order the objects were written; 0 stands for the number here, and the zeros of the UUID for
          the one each copy is given.
        </p>
      ) : (
        <p className="form-hint">Each copy is given its own UUID in place of the zeros.</p>
      )}
      {warnings.length === 0 ? null : (
        <ul className="transform-results" aria-label="Warnings">
          {warnings.map((warning) => (
            <li key={warning} className="transform-warning">
              Warning: {warningOf(warning)}.
            </li>
          ))}
        </ul>
      )}
    </>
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
function missOf(result: TransformRuleTest, rule: TransformRuleV2 | undefined): string {
  const prefix = rule?.scope.prefix ?? '';
  switch (result.reason) {
    case 'prefix':
      return prefix === '' ? "not copied: the key is not under the rule's folder" : `not copied: the key is not under ${prefix}`;
    case 'pattern':
      return rule?.name === undefined
        ? 'not copied: the name does not fit the pattern'
        : 'not copied: the name does not fit the name parts';
    case undefined:
      return 'not copied';
    default:
      return `not copied: ${missReasonOf(result.reason)}`;
  }
}

/** What one rule makes of a name tried, in words. */
function resultOf(result: TransformRuleTest, rule: TransformRuleV2 | undefined): string {
  if (!result.matched) {
    return missOf(result, rule);
  }
  const parts = [`item ${result.item ?? ''}`];
  (result.subs ?? []).forEach((sub, index) => {
    parts.push(`sub-bucket ${String(index + 1)} ${sub}`);
  });
  if (result.sequence !== undefined && result.sequence !== '') {
    parts.push(`sequence ${result.sequence}`);
  }
  parts.push(
    result.extension === undefined || result.extension === '' ? 'no extension' : `extension ${result.extension}`,
  );
  if (result.numbered) {
    parts.push('numbered from 1 for each item');
  }
  const warnings = (result.warnings ?? []).map((warning) => `; warning: ${warningOf(warning)}`).join('');
  return `copied to ${result.target_bucket}/${result.target_key ?? ''} - ${parts.join(', ')}${warnings}`;
}

/**
 * A box to try a name against the enabled rules: what each makes of it, or
 * why it would not copy it. It reads the rules only; nothing is written.
 */
function TryAName({ bucket, rules }: { bucket: string; rules: TransformRuleV2[] }) {
  const headingId = useId();
  const action = useAction();
  const [name, setName] = useState('');
  const [answer, setAnswer] = useState<{ name: string; results: TransformRuleTest[] } | null>(null);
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
        api.POST('/buckets/{bucket}/transformation-rules/test', { params: { path: { bucket } }, body: { name: tried } }),
      );
      setAnswer({ name: tried, results: got.results });
    });
  };
  const nameOfResult = (result: TransformRuleTest): string => {
    const index = rules.findIndex((rule) => rule.id === result.rule_id);
    const rule = rules[index];
    if (result.label !== undefined && result.label !== '') {
      return result.label;
    }
    return rule === undefined ? `Rule ${result.rule_id ?? ''}` : nameOf(rule, index);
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
            {answer.results.map((result, index) => (
              <li key={result.rule_id ?? String(index)} className={result.matched ? 'transform-result' : 'transform-result transform-miss'}>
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

interface SequenceGuideFieldsProps {
  guide: SequenceGuide;
  disabled: boolean;
  onChange: (guide: SequenceGuide) => void;
}

/**
 * The fields of the preset "the last characters a sequence to ignore, text
 * around the item" (Albie, 2026-12-20, PLAN Goal AV): how many characters
 * at the end of the name, before its extension, are ignored; whether the key
 * begins with the item; the text before and after the item. They write the
 * name parts and the target template below, which stay as they are to be
 * read and changed; changing those so that they are no longer what the
 * fields write puts the fields away.
 */
function SequenceGuideFields({ guide, disabled, onChange }: SequenceGuideFieldsProps) {
  const hintId = useId();
  const faultId = useId();
  const set = (part: Partial<SequenceGuide>) => {
    onChange({ ...guide, ...part });
  };
  const length = guide.length.trim();
  const lengthFault = /^\d{1,3}$/.test(length) && Number(length) >= 1 && Number(length) <= 255 ? undefined : PART_LENGTH_RULE;
  const fault = lengthFault ?? guideFault(guide);
  const beforeInvalid = (guide.leading && guide.before.trim() === '') || guideTextFault(guide.before) !== undefined;
  const afterInvalid = guideTextFault(guide.after) !== undefined;
  const example = sequenceGuideExample(guide);
  const described = `${faultId} ${hintId}`;
  return (
    <fieldset className="field-full access-group">
      <legend>Sequence to ignore, and the text around the item</legend>
      <div className="transform-pattern">
        <label className="field">
          <span>Characters of the sequence</span>
          <input
            className="form-control"
            name="guide_length"
            inputMode="numeric"
            autoComplete="off"
            maxLength={3}
            aria-describedby={described}
            aria-invalid={lengthFault === undefined ? undefined : true}
            disabled={disabled}
            value={guide.length}
            onChange={(event) => {
              set({ length: event.target.value });
            }}
          />
        </label>
        <label className="field">
          <span>Text before the item</span>
          <input
            className="form-control"
            name="guide_before"
            maxLength={MAX_SUB_BUCKET_PATH_BYTES}
            placeholder="photos"
            aria-invalid={beforeInvalid ? true : undefined}
            autoCapitalize="none"
            autoComplete="off"
            spellCheck={false}
            aria-describedby={described}
            disabled={disabled}
            value={guide.before}
            onChange={(event) => {
              set({ before: event.target.value.replace(/[{}]/g, '') });
            }}
          />
        </label>
        <label className="field">
          <span>Text after the item (optional)</span>
          <input
            className="form-control"
            name="guide_after"
            maxLength={MAX_SUB_BUCKET_PATH_BYTES}
            aria-invalid={afterInvalid ? true : undefined}
            autoCapitalize="none"
            autoComplete="off"
            spellCheck={false}
            aria-describedby={described}
            disabled={disabled}
            value={guide.after}
            onChange={(event) => {
              set({ after: event.target.value.replace(/[{}]/g, '') });
            }}
          />
        </label>
      </div>
      <label className="check">
        <input
          className="form-check-input"
          type="checkbox"
          name="guide_leading"
          aria-describedby={described}
          checked={guide.leading}
          disabled={disabled}
          onChange={(event) => {
            set({ leading: event.target.checked });
          }}
        />{' '}
        Begin with the item: &lt;item&gt;/&lt;text before&gt;/&lt;item&gt;/&lt;GUID&gt;.&lt;ext&gt;
      </label>
      <p id={faultId} className="form-hint" role="status">
        {fault ?? ''}
      </p>
      <p id={hintId} className="form-hint">
        The last characters of the name before its extension are ignored; the rest - letters and digits, lower-cased - is
        the item. Each step of the key is a sub-bucket, made when missing.{example === undefined ? '' : ` For example ${example}.`}
      </p>
    </fieldset>
  );
}
