import { useCallback, useId, useState, type FormEvent } from 'react';

import { api, ApiError, isCsrfRefusal, unwrap, type Problem } from '../api/client';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { firstOf, LoadFailure, olderNode, onCode, refused, Said } from '../ui/sections';
import { MAX_SUB_BUCKET_DEPTH } from '../ui/subBucketPages';

/** What is said of a depth that is not one. */
export const DEPTH_RULE = `The depth is a whole number of levels from 1 to ${String(MAX_SUB_BUCKET_DEPTH)}.`;

/** What is said while a member of the deployment is of a release before nested sub-buckets (503). */
export const DEPTH_BELOW_LEVEL_12 =
  'Sub-buckets nest once every node of the deployment is of a release that has nested sub-buckets (metadata level 12). Until then a sub-bucket has one level, and this setting can be neither read nor changed: finish the upgrade, then come back.';

const SETTINGS_ON_AN_OLDER_NODE = olderNode('The settings of sub-buckets are');

/** Whether a problem is the 503 of a deployment below level 12, or of metadata that cannot be read now. */
function unavailable(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 503;
}

/** A whole number of levels as typed, within 1 to 15, or undefined. */
function depthOfText(text: string): number | undefined {
  const trimmed = text.trim();
  if (!/^\d{1,2}$/.test(trimmed)) {
    return undefined;
  }
  const value = Number(trimmed);
  return value >= 1 && value <= MAX_SUB_BUCKET_DEPTH ? value : undefined;
}

/**
 * Settings > Sub-buckets (ADR-0039, PLAN AC.7): how many levels a sub-bucket
 * may be made at, for the whole deployment - 15 unless set. Shown to whoever
 * may read it (`admin:GetSubBucketSettings`); changed by whoever may
 * (`admin:PutSubBucketSettings`): the API has no way to tell beforehand, so a
 * change it refuses with 403 makes the card read-only and says why. Lowering
 * the depth removes nothing.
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
        deployment: at 3, <code>photos/a/b/c</code> can be made and nothing inside <code>c</code>. Every node refuses
        a sub-bucket deeper than it. Lowering it refuses only new sub-buckets: those already deeper stay.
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
          <DepthForm key={loaded.data.max_depth} saved={loaded.data.max_depth} />
        )}
      </section>
    </>
  );
}

/** The depth, as saved, and the form that changes it. */
function DepthForm({ saved }: { saved: number }) {
  const hintId = useId();
  const action = useAction();
  const [current, setCurrent] = useState(saved);
  const [text, setText] = useState(String(saved));
  const [said, setSaid] = useState<string | null>(null);
  // Set once the API refused a change with 403 - not for the CSRF token,
  // which the console asks again for: from then on the depth is shown, not
  // offered for change.
  const [readOnly, setReadOnly] = useState(false);

  const explain = firstOf(
    SETTINGS_ON_AN_OLDER_NODE,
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
    void action.run(async () => {
      try {
        const answer = await unwrap(api.PUT('/settings/sub-buckets', { body: { max_depth: depth } }));
        setCurrent(answer.max_depth);
        setText(String(answer.max_depth));
        setSaid(
          answer.max_depth < current
            ? `Saved: sub-buckets may be made at up to ${String(answer.max_depth)} levels. Those already deeper stay.`
            : `Saved: sub-buckets may be made at up to ${String(answer.max_depth)} levels.`,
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
            <dd>{`${String(current)} levels`}</dd>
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

  return (
    <form className="form-grid" onSubmit={save} noValidate aria-label="Settings of sub-buckets">
      <label className="field">
        <span>Maximum depth (levels)</span>
        <input
          className="form-control"
          name="max_depth"
          type="number"
          inputMode="numeric"
          min={1}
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
        {`1 to ${String(MAX_SUB_BUCKET_DEPTH)}; ${String(MAX_SUB_BUCKET_DEPTH)} unless set. Now ${String(current)}: a sub-bucket can be made at level ${String(current)} at the deepest.`}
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
