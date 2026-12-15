import { useCallback, useEffect, useId, useRef, useState, type FormEvent } from 'react';

import { api, isCsrfRefusal, unwrap, type LifecycleRule } from '../api/client';
import { ConfirmButton } from '../ui/ConfirmButton';
import { useAction, useLoad, type Action } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { firstOf, Fold, LoadFailure, olderNode, onCode, refused, Said, type Explain } from '../ui/sections';
import { useDebounced, useSubBucketPages } from '../ui/subBucketPages';
import { LoadMoreSubBuckets } from './SubBuckets';

const LIFECYCLE_ON_AN_OLDER_NODE = olderNode('Lifecycle rules are');

/** The most days a rule may wait, as the contract says (`LifecycleRule`). */
export const MOST_LIFECYCLE_DAYS = 100000;

/** What is said once the rules were saved. */
export const LIFECYCLE_SAVED =
  'Saved. The rules are carried out in the background, at the next pass (hourly by default): nothing is removed at once.';

/** What is said of a form that asks a rule to do nothing. */
export const NOTHING_TO_DO =
  'Choose at least one thing for the rule to do: delete objects, remove old versions, clean up delete markers or abort unfinished uploads.';

/** What is said of a number of days that is not one. */
export const DAYS_RULE = `A number of days is a whole number from 1 to ${MOST_LIFECYCLE_DAYS.toLocaleString('en')}.`;

/** What is said of a rule that would both delete objects and clean up delete markers. */
export const DELETE_OR_MARKERS =
  'A rule either deletes objects or cleans up lone delete markers, not both, as in S3: make two rules for both.';

/** The plural of a number of days, in words. */
function days(count: number): string {
  return count === 1 ? '1 day' : `${count.toLocaleString('en')} days`;
}

/** What a rule does, a clause each, in the order they are said. */
function clausesOf(rule: LifecycleRule): { deletes: string | undefined; others: string[] } {
  let deletes: string | undefined;
  if (rule.expiration_days !== undefined) {
    deletes = `are deleted ${days(rule.expiration_days)} after they are written`;
  } else if (rule.expiration_date !== undefined && rule.expiration_date !== '') {
    deletes = `are deleted on ${rule.expiration_date} (at midnight UTC)`;
  }
  const others: string[] = [];
  if (rule.expired_object_delete_marker === true) {
    others.push('delete markers that are the only version left are removed');
  }
  if (rule.noncurrent_days !== undefined) {
    others.push(`old versions are removed ${days(rule.noncurrent_days)} after they are replaced`);
  }
  if (rule.abort_incomplete_days !== undefined) {
    others.push(`unfinished uploads are aborted after ${days(rule.abort_incomplete_days)}`);
  }
  return { deletes, others };
}

/** Where a rule applies, as the sentence names it: a folder, a beginning of keys, or the whole bucket. */
function placeOf(prefix: string): { subject: string; place: string } {
  if (prefix === '') {
    return { subject: 'Objects in the whole bucket', place: 'In the whole bucket' };
  }
  if (prefix.endsWith('/')) {
    return { subject: `Objects in ${prefix}`, place: `In ${prefix}` };
  }
  return { subject: `Objects whose keys begin with ${prefix}`, place: `Under keys beginning with ${prefix}` };
}

/**
 * A rule in one plain sentence: "Objects in photos/ are deleted 30 days after
 * they are written; old versions are removed 90 days after they are
 * replaced; unfinished uploads are aborted after 7 days." It words what the
 * rule says and decides nothing: whether a rule may be kept is the API's.
 */
export function sentenceOf(rule: LifecycleRule): string {
  const { subject, place } = placeOf(rule.prefix ?? '');
  const { deletes, others } = clausesOf(rule);
  if (deletes === undefined && others.length === 0) {
    return `${place}, the rule does nothing.`;
  }
  if (deletes !== undefined) {
    return `${[`${subject} ${deletes}`, ...others].join('; ')}.`;
  }
  return `${place}, ${others.join('; ')}.`;
}

/** What a rule is called in the list: its ID, or its place in the list. */
function nameOf(rule: LifecycleRule, index: number): string {
  return rule.id === undefined || rule.id === '' ? `Rule ${String(index + 1)}` : rule.id;
}

/**
 * The lifecycle rules of a bucket (ADR-0013), folded until they are asked
 * for: one sentence per rule, a switch that turns it on or off, and a form
 * that builds a rule from plain choices. Every change sends the whole list
 * as it is shown, for the API to keep or refuse; what it answers is what is
 * shown after. Removing the last rule removes the rules.
 */
export function LifecycleSection({ bucket }: { bucket: string }) {
  return (
    <Fold title="Lifecycle" what="the lifecycle rules of this bucket">
      <LifecycleBody bucket={bucket} />
    </Fold>
  );
}

/** Which rule the form is open for: a new one, one of the list by its place, or none. */
type Editing = { kind: 'new' } | { kind: 'edit'; index: number } | null;

function LifecycleBody({ bucket }: { bucket: string }) {
  const load = useCallback(
    (signal: AbortSignal) => unwrap(api.GET('/buckets/{bucket}/lifecycle', { params: { path: { bucket } }, signal })),
    [bucket],
  );
  const rules = useLoad(load);
  const action = useAction();
  // The rules as the API answered the last change with them: as they are kept.
  const [kept, setKept] = useState<LifecycleRule[] | undefined>(undefined);
  const [said, setSaid] = useState<string | null>(null);
  const [editing, setEditing] = useState<Editing>(null);
  // Set once the API refused a change of the rules with 403: from then on
  // they are shown and not offered for change. The API has no way to tell
  // beforehand whether the caller holds s3:PutLifecycleConfiguration.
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
    rules.reload();
  };

  if (rules.data === undefined && rules.loading) {
    return <Loading />;
  }
  if (rules.data === undefined && refused(rules.error)) {
    // Not a failure: rules are replaced as a whole, and rules the caller
    // cannot see are not ones to change from here.
    return <p className="bucket-facts-note">You may not see the lifecycle rules of this bucket.</p>;
  }
  if (rules.data === undefined) {
    return (
      <LoadFailure
        error={rules.error}
        explain={LIFECYCLE_ON_AN_OLDER_NODE}
        onRetry={again}
        what="the lifecycle rules of this bucket"
      />
    );
  }

  const shown = kept ?? rules.data.rules;
  const explain = firstOf(
    LIFECYCLE_ON_AN_OLDER_NODE,
    onCode('AccessDenied', `You may not change the lifecycle rules of bucket ${bucket}.`),
    onCode('InvalidArgument', `The rules were refused: bucket ${bucket} keeps the rules it had.`),
    onCode('NoSuchBucket', `Bucket ${bucket} is not there any more.`),
  );

  // A change the API refuses with 403 - not for the CSRF token, which the
  // console asks again for - makes the section read-only.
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
  const put = (list: LifecycleRule[], words: string) =>
    guarded(async () => {
      setSaid(null);
      const answer = await unwrap(
        api.PUT('/buckets/{bucket}/lifecycle', { params: { path: { bucket } }, body: { rules: list } }),
      );
      setKept(answer.rules);
      setSaid(words);
    });
  const removeAll = (words: string) =>
    guarded(async () => {
      setSaid(null);
      await unwrap(api.DELETE('/buckets/{bucket}/lifecycle', { params: { path: { bucket } } }));
      setKept([]);
      setSaid(words);
    });

  const save = async (rule: LifecycleRule) => {
    const list =
      editing?.kind === 'edit'
        ? shown.map((one, index) => (index === editing.index ? rule : one))
        : [...shown, rule];
    await put(list, LIFECYCLE_SAVED);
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
        enabled ? `Turned ${name} on.` : `Turned ${name} off: it removes nothing until it is turned on again.`,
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
        await removeAll(`Removed ${name}, the last lifecycle rule of bucket ${bucket}: no rule removes anything now.`);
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
      {rules.error === null ? null : (
        <LoadFailure
          error={rules.error}
          explain={LIFECYCLE_ON_AN_OLDER_NODE}
          onRetry={again}
          what="the lifecycle rules of this bucket"
        />
      )}
      <Said text={said} />
      {readOnly ? (
        <p className="bucket-facts-note">
          You may not change the lifecycle rules of bucket {bucket}: they are shown, not offered for change.
        </p>
      ) : null}
      {shown.length === 0 ? (
        <p className="bucket-facts-note">
          This bucket has no lifecycle rules: nothing in it is removed unless someone removes it.
        </p>
      ) : (
        <ul className="lifecycle-rules" aria-label={`Lifecycle rules of bucket ${bucket}`}>
          {shown.map((rule, index) => {
            const name = nameOf(rule, index);
            return (
              <li key={`${String(index)}:${name}`} className={rule.enabled ? 'lifecycle-rule' : 'lifecycle-rule lifecycle-rule-off'}>
                <div className="lifecycle-rule-text">
                  <span className="lifecycle-rule-name">{name}</span>
                  <span className="lifecycle-rule-sentence">{sentenceOf(rule)}</span>
                </div>
                <div className="lifecycle-rule-actions">
                  {readOnly ? (
                    <span className="bucket-facts-note">{rule.enabled ? 'On' : 'Off: removes nothing'}</span>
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
                            ? `Remove ${name}, the last lifecycle rule of bucket ${bucket}?`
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
                title="Build a new lifecycle rule for this bucket"
                disabled={action.busy}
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
    </>
  );
}

type Scope = 'bucket' | 'folder' | 'subbucket';
type Expire = 'never' | 'days' | 'date';

/** The form as it is typed: every number as its text. */
interface Draft {
  id: string;
  enabled: boolean;
  scope: Scope;
  folder: string;
  subBucket: string;
  expire: Expire;
  expireDays: string;
  expireDate: string;
  noncurrentDays: string;
  markers: boolean;
  abortDays: string;
}

function draftOf(rule: LifecycleRule | undefined): Draft {
  const prefix = rule?.prefix ?? '';
  let expire: Expire = 'never';
  if (rule?.expiration_days !== undefined) {
    expire = 'days';
  } else if (rule?.expiration_date !== undefined && rule.expiration_date !== '') {
    expire = 'date';
  }
  return {
    id: rule?.id ?? '',
    enabled: rule?.enabled ?? true,
    // A prefix that is there is shown as typed: whether it names a sub-bucket is not the form's to guess.
    scope: prefix === '' ? 'bucket' : 'folder',
    folder: prefix,
    subBucket: '',
    expire,
    expireDays: rule?.expiration_days === undefined ? '' : String(rule.expiration_days),
    expireDate: rule?.expiration_date ?? '',
    noncurrentDays: rule?.noncurrent_days === undefined ? '' : String(rule.noncurrent_days),
    markers: rule?.expired_object_delete_marker === true,
    abortDays: rule?.abort_incomplete_days === undefined ? '' : String(rule.abort_incomplete_days),
  };
}

/** A number of days as typed, or undefined when it is not a whole number in bounds. */
function daysOf(text: string): number | undefined {
  const trimmed = text.trim();
  if (!/^\d{1,6}$/.test(trimmed)) {
    return undefined;
  }
  const value = Number(trimmed);
  return value >= 1 && value <= MOST_LIFECYCLE_DAYS ? value : undefined;
}

/** The prefix the scope of the draft names. */
function prefixOf(draft: Draft): string {
  switch (draft.scope) {
    case 'bucket':
      return '';
    case 'folder':
      return draft.folder;
    case 'subbucket':
      return draft.subBucket === '' ? '' : `${draft.subBucket}/`;
  }
}

/**
 * The rule a draft says, as far as it says one: what is left empty or is not
 * a number is left out. Used for the summary as it is typed, and - once the
 * draft is checked - for what is sent.
 */
function ruleOf(draft: Draft): LifecycleRule {
  const prefix = prefixOf(draft);
  const expirationDays = draft.expire === 'days' ? daysOf(draft.expireDays) : undefined;
  const expirationDate = draft.expire === 'date' && draft.expireDate !== '' ? draft.expireDate : undefined;
  const noncurrent = daysOf(draft.noncurrentDays);
  const abort = daysOf(draft.abortDays);
  return {
    ...(draft.id.trim() === '' ? {} : { id: draft.id.trim() }),
    enabled: draft.enabled,
    ...(prefix === '' ? {} : { prefix }),
    ...(expirationDays === undefined ? {} : { expiration_days: expirationDays }),
    ...(expirationDate === undefined ? {} : { expiration_date: expirationDate }),
    ...(draft.markers ? { expired_object_delete_marker: true } : {}),
    ...(noncurrent === undefined ? {} : { noncurrent_days: noncurrent }),
    ...(abort === undefined ? {} : { abort_incomplete_days: abort }),
  };
}

/**
 * What is wrong with a draft before it is sent, in words, or undefined. It
 * guides the typing and decides nothing: the API checks every rule again
 * and says what it refuses.
 */
function faultOf(draft: Draft): string | undefined {
  if (draft.scope === 'folder' && draft.folder === '') {
    return 'Type the folder the rule is for, or choose the whole bucket.';
  }
  if (draft.scope === 'subbucket' && draft.subBucket === '') {
    return 'Choose the sub-bucket the rule is for.';
  }
  const typed = [
    draft.expire === 'days' ? draft.expireDays : '',
    draft.noncurrentDays,
    draft.abortDays,
  ].filter((text) => text.trim() !== '');
  if (typed.some((text) => daysOf(text) === undefined)) {
    return DAYS_RULE;
  }
  if (draft.expire === 'days' && draft.expireDays.trim() === '') {
    return 'Type after how many days objects are deleted.';
  }
  if (draft.expire === 'date' && draft.expireDate === '') {
    return 'Choose the day objects are deleted on.';
  }
  if (draft.expire !== 'never' && draft.markers) {
    return DELETE_OR_MARKERS;
  }
  if (draft.expire === 'never' && !draft.markers && draft.noncurrentDays.trim() === '' && draft.abortDays.trim() === '') {
    return NOTHING_TO_DO;
  }
  return undefined;
}

interface RuleFormProps {
  bucket: string;
  /** The rule it begins with; undefined for a new one. */
  initial: LifecycleRule | undefined;
  action: Action;
  explain: Explain;
  onSave: (rule: LifecycleRule) => Promise<void>;
  onCancel: () => void;
}

/** One rule, built from plain choices, with the sentence it makes shown as it is built. */
function RuleForm({ bucket, initial, action, explain, onSave, onCancel }: RuleFormProps) {
  const folderHintId = useId();
  const versionsHintId = useId();
  const summaryId = useId();
  const [draft, setDraft] = useState(() => draftOf(initial));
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
    void action.run(() => onSave(ruleOf(draft)));
  };
  const busy = action.busy;
  const summary = sentenceOf(ruleOf(draft));

  return (
    <form className="form-grid lifecycle-form" onSubmit={submit} noValidate aria-label={initial === undefined ? 'New lifecycle rule' : 'Change lifecycle rule'}>
      <div className="field-full lifecycle-presets" role="group" aria-label="Start from a common rule">
        <span className="form-hint">Start from:</span>
        <PresetButton
          label="Delete after 30 days"
          title="Delete objects 30 days after they are written"
          disabled={busy}
          onClick={() => {
            change({ expire: 'days', expireDays: '30', markers: false });
          }}
        />
        <PresetButton
          label="Remove old versions after 90 days"
          title="Remove old versions 90 days after they are replaced"
          disabled={busy}
          onClick={() => {
            change({ noncurrentDays: '90' });
          }}
        />
        <PresetButton
          label="Abort uploads after 7 days"
          title="Abort multipart uploads not completed within 7 days"
          disabled={busy}
          onClick={() => {
            change({ abortDays: '7' });
          }}
        />
      </div>
      <label className="field">
        <span>Rule name (optional)</span>
        <input
          ref={firstRef}
          className="form-control"
          name="rule_id"
          maxLength={255}
          autoCapitalize="none"
          autoComplete="off"
          spellCheck={false}
          disabled={busy}
          value={draft.id}
          onChange={(event) => {
            change({ id: event.target.value });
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
        Carry the rule out (off: it is kept and removes nothing)
      </label>
      <fieldset className="field-full access-group">
        <legend>Which objects</legend>
        <div className="access-choices">
          {(
            [
              ['bucket', 'Whole bucket'],
              ['folder', 'A folder'],
              ['subbucket', 'A sub-bucket'],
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
                placeholder="photos/"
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
                ? `Without a slash at the end this is every key beginning with ${draft.folder} - ${draft.folder}-old/ and ${draft.folder}.txt too. End it with a slash to mean the folder alone.`
                : 'End it with a slash - photos/ - to mean the folder and everything in it. Case counts.'}
            </p>
          </>
        ) : null}
        {draft.scope === 'subbucket' ? (
          <SubBucketPicker
            bucket={bucket}
            value={draft.subBucket}
            disabled={busy}
            onChange={(name) => {
              change({ subBucket: name });
            }}
          />
        ) : null}
      </fieldset>
      <fieldset className="field-full access-group">
        <legend>Delete objects</legend>
        <div className="access-choices">
          {(
            [
              ['never', 'Never'],
              ['days', 'After a number of days'],
              ['date', 'On a date'],
            ] as const
          ).map(([value, label]) => (
            <label className="check" key={value}>
              <input
                className="form-check-input"
                type="radio"
                name="expire"
                value={value}
                checked={draft.expire === value}
                disabled={busy}
                onChange={() => {
                  change({ expire: value });
                }}
              />
              <span>{label}</span>
            </label>
          ))}
        </div>
        {draft.expire === 'days' ? (
          <label className="field">
            <span>Days after an object is written</span>
            <input
              className="form-control"
              name="expiration_days"
              inputMode="numeric"
              autoComplete="off"
              disabled={busy}
              value={draft.expireDays}
              onChange={(event) => {
                change({ expireDays: event.target.value });
              }}
            />
          </label>
        ) : null}
        {draft.expire === 'date' ? (
          <label className="field">
            <span>Day (from midnight UTC)</span>
            <input
              className="form-control"
              type="date"
              name="expiration_date"
              disabled={busy}
              value={draft.expireDate}
              onChange={(event) => {
                change({ expireDate: event.target.value });
              }}
            />
          </label>
        ) : null}
        {draft.expire === 'never' ? null : (
          <p className="form-hint">
            Where the bucket keeps versions, deleting leaves a delete marker and the object becomes an old version.
            A date in the past deletes everything in scope on the next pass. Nothing under Object Lock is removed.
          </p>
        )}
      </fieldset>
      <fieldset className="field-full access-group">
        <legend>Versions and uploads</legend>
        <label className="field">
          <span>Remove old versions after (days)</span>
          <input
            className="form-control"
            name="noncurrent_days"
            inputMode="numeric"
            autoComplete="off"
            placeholder="never"
            aria-describedby={versionsHintId}
            disabled={busy}
            value={draft.noncurrentDays}
            onChange={(event) => {
              change({ noncurrentDays: event.target.value });
            }}
          />
        </label>
        <label className="field">
          <span>Abort unfinished uploads after (days)</span>
          <input
            className="form-control"
            name="abort_incomplete_days"
            inputMode="numeric"
            autoComplete="off"
            placeholder="never"
            disabled={busy}
            value={draft.abortDays}
            onChange={(event) => {
              change({ abortDays: event.target.value });
            }}
          />
        </label>
        <label className="check field-full">
          <input
            className="form-check-input"
            type="checkbox"
            name="expired_object_delete_marker"
            checked={draft.markers}
            disabled={busy}
            onChange={(event) => {
              change({ markers: event.target.checked });
            }}
          />{' '}
          Clean up delete markers that are the only version left
        </label>
        <p id={versionsHintId} className="form-hint">
          Old versions and delete markers are there only in a bucket that keeps versions (versioning is turned on
          through the S3 API); in a bucket that does not, these remove nothing. An old version is counted from when a
          newer one replaced it.
        </p>
      </fieldset>
      <div className="field-full lifecycle-summary" id={summaryId} aria-live="polite">
        <span className="form-hint">This rule says: </span>
        {summary}
        {draft.enabled ? null : ' It is kept turned off.'}
      </div>
      <div className="field-full">
        <ProblemNotice error={action.error} explain={explain} />
      </div>
      <div className="form-actions d-flex flex-wrap gap-2">
        <button
          type="submit"
          className="btn btn-primary"
          aria-describedby={summaryId}
          disabled={busy}
          title={initial === undefined ? 'Add this rule to the lifecycle rules of the bucket' : 'Save this rule in place of the one it was'}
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

interface PresetButtonProps {
  label: string;
  title: string;
  disabled: boolean;
  onClick: () => void;
}

function PresetButton({ label, title, disabled, onClick }: PresetButtonProps) {
  return (
    <button type="button" className="btn btn-outline-secondary btn-sm" title={title} disabled={disabled} onClick={onClick}>
      <span className="btn-text">{label}</span>
    </button>
  );
}

interface SubBucketPickerProps {
  bucket: string;
  value: string;
  disabled: boolean;
  onChange: (name: string) => void;
}

/**
 * A sub-bucket, typed or chosen. What is typed is also the beginning of the
 * names the API is asked for, a page at a time (a bucket may have any number
 * of sub-buckets, ADR-0043); one of those may be chosen instead. A name that
 * is typed is sent as it is: whether it names a sub-bucket is not the form's
 * to decide.
 */
function SubBucketPicker({ bucket, value, disabled, onChange }: SubBucketPickerProps) {
  const hintId = useId();
  // The names are asked for once the typing stops, not at every key.
  const asked = useDebounced(value);
  const pages = useSubBucketPages(bucket, asked);
  const names = pages.items?.map((one) => one.name) ?? [];
  let hint: string;
  if (pages.items === undefined) {
    hint = pages.loading
      ? 'Reading the sub-buckets of this bucket…'
      : 'The sub-buckets of this bucket could not be listed: type the name of one.';
  } else if (names.length === 0) {
    hint =
      asked === ''
        ? 'This bucket has no sub-buckets you may see: type the name of one.'
        : `No sub-bucket you may see begins with ${asked}; the name is kept as typed.`;
  } else {
    hint = 'Type a name, or the beginning of one to narrow the list, and choose from the list.';
  }
  return (
    <>
      <label className="field">
        <span>Sub-bucket name</span>
        <input
          className="form-control"
          name="sub_bucket"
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
      {names.length > 0 ? (
        <label className="field">
          <span>Sub-bucket</span>
          <select
            className="form-select"
            name="sub_bucket_choice"
            disabled={disabled}
            value={names.includes(value) ? value : ''}
            onChange={(event) => {
              onChange(event.target.value);
            }}
          >
            <option value="">Choose a sub-bucket</option>
            {names.map((name) => (
              <option key={name} value={name}>
                {name}
              </option>
            ))}
          </select>
        </label>
      ) : null}
      <p id={hintId} className="form-hint field-full">
        {hint}
      </p>
      <div className="field-full">
        <LoadMoreSubBuckets pages={pages} />
      </div>
    </>
  );
}
