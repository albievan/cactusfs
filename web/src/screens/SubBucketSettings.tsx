import { useCallback, useId, useState, type FormEvent } from 'react';

import { api, ApiError, isCsrfRefusal, unwrap, type Problem, type SubBucketSettings } from '../api/client';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { firstOf, LoadFailure, olderNode, onCode, refused, Said } from '../ui/sections';
import { depthLimitOf, MAX_SUB_BUCKET_DEPTH, MAX_SUB_BUCKET_PATH_BYTES } from '../ui/subBucketPages';

/** The depth that is no limit (ADR-0047): sub-buckets then go as deep as MAX_SUB_BUCKET_PATH_BYTES allows. */
export const NO_DEPTH_LIMIT = 0;

/** What is said of a depth that is not one. */
export const DEPTH_RULE = `The depth is a whole number of levels from 1 to ${String(MAX_SUB_BUCKET_DEPTH)}, or 0 for no limit.`;

/** What is said while a member of the deployment is of a release before nested sub-buckets (503). */
export const DEPTH_BELOW_LEVEL_12 =
  'Sub-buckets nest once every node of the deployment is of a release that has nested sub-buckets (metadata level 12). Until then a sub-bucket has one level, and this setting can be neither read nor changed: finish the upgrade, then come back.';

/**
 * What is said of 0 refused while a member of the deployment is of a release
 * before sub-buckets without a depth limit (ADR-0047): 503 below metadata
 * level 14, or 400 from a node of 0.11, which takes 1 to 15 only.
 */
export const NO_LIMIT_BELOW_LEVEL_14 =
  'No limit of depth can be set until every node of the deployment runs 0.12.0 (metadata level 14). Nothing was changed: finish the upgrade, or try again in a moment.';

/** What is said once 0 was saved. */
export const SAVED_NO_LIMIT = `Saved: sub-buckets may be made at any depth, a path of up to ${String(MAX_SUB_BUCKET_PATH_BYTES)} bytes.`;

const SETTINGS_ON_AN_OLDER_NODE = olderNode('The settings of sub-buckets are');

/** Whether a problem is the 503 of a deployment below level 12, or of metadata that cannot be read now. */
function unavailable(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 503;
}

/** A whole number of levels as typed, within 0 to 15, or undefined. */
function depthOfText(text: string): number | undefined {
  const trimmed = text.trim();
  if (!/^\d{1,2}$/.test(trimmed)) {
    return undefined;
  }
  const value = Number(trimmed);
  return value >= NO_DEPTH_LIMIT && value <= MAX_SUB_BUCKET_DEPTH ? value : undefined;
}

/** The depth as the field shows it: 0 for no limit. */
function textOf(limit: number): string {
  return limit === Number.POSITIVE_INFINITY ? String(NO_DEPTH_LIMIT) : String(limit);
}

/** The depth in words: "No limit", or "4 levels". */
function wordsOf(limit: number): string {
  return limit === Number.POSITIVE_INFINITY ? 'No limit' : `${String(limit)} levels`;
}

/**
 * Settings > Sub-buckets (ADR-0039, PLAN AC.7, ADR-0047): how many levels a
 * sub-bucket may be made at, for the whole deployment - 15 unless set, or
 * 0 for no limit. Shown to whoever may read it (`admin:GetSubBucketSettings`);
 * changed by whoever may (`admin:PutSubBucketSettings`): the API has no way
 * to tell beforehand, so a change it refuses with 403 makes the card
 * read-only and says why. Lowering the depth removes nothing.
 */
export function SubBucketSettingsCard() {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/settings/sub-buckets', { signal })), []);
  const loaded = useLoad(load);
  return (
    <>
      <p className="page-trail text-body-secondary">Settings</p>
      <h1 id="sub-bucket-settings">Sub-buckets</h1>
      <p className="text-body-secondary">
        A sub-bucket may hold sub-buckets of its own, and they theirs, down to the depth set here for the whole
        deployment: at 3, <code>photos/a/b/c</code> can be made and nothing inside <code>c</code>. At 0 there is no
        limit: sub-buckets nest as deep as a path of {MAX_SUB_BUCKET_PATH_BYTES} bytes holds. Every node refuses a
        sub-bucket deeper than it. Lowering it refuses only new sub-buckets: those already deeper stay.
      </p>
      <section className="card card-body panel" aria-labelledby="sub-bucket-settings">
        {loaded.data === undefined && loaded.loading ? (
          <Loading />
        ) : loaded.data === undefined && refused(loaded.error) ? (
          <p className="bucket-facts-note">You may not read the settings of sub-buckets.</p>
        ) : loaded.data === undefined && unavailable(loaded.error) ? (
          <p className="bucket-facts-note">{DEPTH_BELOW_LEVEL_12}</p>
        ) : loaded.data === undefined ? (
          <LoadFailure
            error={loaded.error}
            explain={SETTINGS_ON_AN_OLDER_NODE}
            onRetry={loaded.reload}
            what="the settings of sub-buckets"
          />
        ) : (
          <DepthForm key={textOf(depthLimitOf(loaded.data))} saved={loaded.data} />
        )}
      </section>
    </>
  );
}

/** The depth, as saved, and the form that changes it. */
function DepthForm({ saved }: { saved: SubBucketSettings }) {
  const hintId = useId();
  const action = useAction();
  // The limit as the console goes by it: Infinity for no limit.
  const [current, setCurrent] = useState(() => depthLimitOf(saved));
  const [text, setText] = useState(() => textOf(depthLimitOf(saved)));
  const [said, setSaid] = useState<string | null>(null);
  // Whether the last save asked for no limit: only then is a refusal said to be of level 14.
  const [askedNoLimit, setAskedNoLimit] = useState(false);
  // Set once the API refused a change with 403 - not for the CSRF token,
  // which the console asks again for: from then on the depth is shown, not
  // offered for change.
  const [readOnly, setReadOnly] = useState(false);

  const explain = firstOf(
    SETTINGS_ON_AN_OLDER_NODE,
    (problem: Problem) =>
      askedNoLimit && (problem.status === 503 || (problem.status === 400 && problem.code === 'InvalidArgument'))
        ? NO_LIMIT_BELOW_LEVEL_14
        : undefined,
    onCode('InvalidArgument', DEPTH_RULE),
    (problem: Problem) => (problem.status === 503 ? DEPTH_BELOW_LEVEL_12 : undefined),
  );

  const save = (event: FormEvent) => {
    event.preventDefault();
    const depth = depthOfText(text);
    if (depth === undefined) {
      action.fail(new Error(DEPTH_RULE));
      return;
    }
    setSaid(null);
    setAskedNoLimit(depth === NO_DEPTH_LIMIT);
    void action.run(async () => {
      try {
        const answer = await unwrap(api.PUT('/settings/sub-buckets', { body: { max_depth: depth } }));
        const limit = depthLimitOf(answer);
        setCurrent(limit);
        setText(textOf(limit));
        setSaid(
          limit === Number.POSITIVE_INFINITY
            ? SAVED_NO_LIMIT
            : limit < current
              ? `Saved: sub-buckets may be made at up to ${String(limit)} levels. Those already deeper stay.`
              : `Saved: sub-buckets may be made at up to ${String(limit)} levels.`,
        );
      } catch (error) {
        if (refused(error) && !isCsrfRefusal(error)) {
          setReadOnly(true);
        }
        throw error;
      }
    });
  };

  if (readOnly) {
    return (
      <>
        <dl className="stats">
          <div>
            <dt>Maximum depth</dt>
            <dd>{wordsOf(current)}</dd>
          </div>
        </dl>
        <p className="bucket-facts-note">
          You may not change how deep sub-buckets nest (it needs admin:PutSubBucketSettings): it is shown, not offered
          for change.
        </p>
        <ProblemNotice error={action.error} explain={explain} />
      </>
    );
  }

  const now =
    current === Number.POSITIVE_INFINITY
      ? `Now no limit: sub-buckets may be made at any depth, a path of up to ${String(MAX_SUB_BUCKET_PATH_BYTES)} bytes.`
      : `Now ${String(current)}: a sub-bucket can be made at level ${String(current)} at the deepest.`;
  return (
    <form className="form-grid" onSubmit={save} noValidate aria-label="Settings of sub-buckets">
      {current === Number.POSITIVE_INFINITY ? (
        <dl className="stats field-full">
          <div>
            <dt>Maximum depth</dt>
            <dd>No limit</dd>
          </div>
        </dl>
      ) : null}
      <label className="field">
        <span>Maximum depth (levels)</span>
        <input
          className="form-control"
          name="max_depth"
          type="number"
          inputMode="numeric"
          min={NO_DEPTH_LIMIT}
          max={MAX_SUB_BUCKET_DEPTH}
          step={1}
          aria-describedby={hintId}
          disabled={action.busy}
          value={text}
          onChange={(event) => {
            setText(event.target.value);
          }}
        />
      </label>
      <p id={hintId} className="form-hint field-full">
        {`0 for no limit; 1 to ${String(MAX_SUB_BUCKET_DEPTH)} otherwise; ${String(MAX_SUB_BUCKET_DEPTH)} unless set. ${now}`}
      </p>
      <div className="field-full">
        <ProblemNotice error={action.error} explain={explain} />
        <Said text={said} />
      </div>
      <div className="form-actions d-flex flex-wrap gap-2">
        <button
          type="submit"
          className="btn btn-primary"
          disabled={action.busy}
          title="Set how deep sub-buckets may nest, for the whole deployment"
        >
          <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save</span>
        </button>
      </div>
    </form>
  );
}
