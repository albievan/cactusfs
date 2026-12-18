import { useCallback, useId, useState, type FormEvent } from 'react';

import { api, ApiError, isCsrfRefusal, unwrap, type Problem } from '../api/client';
import { formatExactBytes } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { firstOf, LoadFailure, olderNode, onCode, refused, Said } from '../ui/sections';
import { formatSize, MAX_UPLOAD_LIMIT, SIZE_RULE } from '../ui/size';
import { SizeHint, SizeInput } from '../ui/SizeInput';
import { limitBytesOf, sizeTextOf } from '../ui/userHelp';

/** What is said while a member of the deployment is of a release before upload limits (503). */
export const UPLOADS_BELOW_LEVEL_13 =
  'Upload limits come once every node of the deployment is of a release that has them (metadata level 13). Until then every upload may be as large as S3 allows, and this setting can be neither read nor changed: finish the upgrade, then come back.';

const SETTINGS_ON_AN_OLDER_NODE = olderNode('The settings of uploads are');

/** Whether a problem is the 503 of a deployment below level 13, or of metadata that cannot be read now. */
function unavailable(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 503;
}

/**
 * Settings > Uploads (ADR-0046, PLAN AM.7): the largest object a user
 * without a limit of their own may upload, for the whole deployment - 5 TiB
 * unless set. Shown to whoever may read it (`admin:GetUploadSettings`);
 * changed by whoever may (`admin:PutUploadSettings`): the API has no way to
 * tell beforehand, so a change it refuses with 403 makes the card read-only
 * and says why. The API decides every upload; this page only sets the
 * default it decides by.
 */
export function UploadSettingsCard() {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/settings/uploads', { signal })), []);
  const loaded = useLoad(load);
  return (
    <>
      <p className="page-trail text-body-secondary">Settings</p>
      <h1 id="upload-settings">Uploads</h1>
      <p className="text-body-secondary">
        The largest object a user may upload, unless they have a limit of their own - set on their page under Users,
        above or below this one. It holds for root and the deployment&apos;s services too. It bounds one object: a
        single upload, or the whole of a multipart upload. Lowering it removes nothing already stored.
      </p>
      <section className="card card-body panel" aria-labelledby="upload-settings">
        {loaded.data === undefined && loaded.loading ? (
          <Loading />
        ) : loaded.data === undefined && refused(loaded.error) ? (
          <p className="bucket-facts-note">You may not read the settings of uploads.</p>
        ) : loaded.data === undefined && unavailable(loaded.error) ? (
          <p className="bucket-facts-note">{UPLOADS_BELOW_LEVEL_13}</p>
        ) : loaded.data === undefined ? (
          <LoadFailure
            error={loaded.error}
            explain={SETTINGS_ON_AN_OLDER_NODE}
            onRetry={loaded.reload}
            what="the settings of uploads"
          />
        ) : (
          <DefaultLimitForm key={loaded.data.default_max_upload_bytes} saved={loaded.data.default_max_upload_bytes} />
        )}
      </section>
    </>
  );
}

/** The default upload limit, as saved, and the form that changes it. */
function DefaultLimitForm({ saved }: { saved: number }) {
  const id = useId();
  const action = useAction();
  const [current, setCurrent] = useState(saved);
  const [shown, setShown] = useState(() => sizeTextOf(saved));
  const [value, setValue] = useState(shown);
  const [said, setSaid] = useState<string | null>(null);
  // Set once the API refused a change with 403 - not for the CSRF token,
  // which the console asks again for: from then on the default is shown,
  // not offered for change.
  const [readOnly, setReadOnly] = useState(false);

  const explain = firstOf(
    SETTINGS_ON_AN_OLDER_NODE,
    onCode('InvalidArgument', SIZE_RULE),
    (problem: Problem) => (problem.status === 503 ? UPLOADS_BELOW_LEVEL_13 : undefined),
  );

  const save = (event: FormEvent) => {
    event.preventDefault();
    let bytes: number;
    try {
      // Empty is no default: a default is always set, 5 TiB unless changed.
      if (value.text.trim() === '') {
        throw new Error(SIZE_RULE);
      }
      bytes = limitBytesOf(value, shown, current);
    } catch (error) {
      action.fail(error);
      return;
    }
    setSaid(null);
    void action.run(async () => {
      try {
        const answer = await unwrap(api.PUT('/settings/uploads', { body: { default_max_upload_bytes: bytes } }));
        const now = answer.default_max_upload_bytes;
        const nowShown = sizeTextOf(now);
        setShown(nowShown);
        setValue(nowShown);
        setSaid(
          now < current
            ? `Saved: a user without a limit of their own may upload objects of up to ${formatSize(now)}. Objects already stored stay.`
            : `Saved: a user without a limit of their own may upload objects of up to ${formatSize(now)}.`,
        );
        setCurrent(now);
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
            <dt>Default max upload size</dt>
            <dd title={formatExactBytes(current)}>{formatSize(current)}</dd>
          </div>
        </dl>
        <p className="bucket-facts-note">
          You may not change the default upload limit (it needs admin:PutUploadSettings): it is shown, not offered for
          change.
        </p>
        <ProblemNotice error={action.error} explain={explain} />
      </>
    );
  }

  // The default as it was read, while the field still shows it: kept as it is.
  const stored = { initial: shown, bytes: current };
  return (
    <form className="form-grid" onSubmit={save} noValidate aria-label="Settings of uploads">
      <div className="field">
        <label className="field-label" htmlFor={`${id}-default`}>
          Default max upload size
        </label>
        <SizeInput
          id={`${id}-default`}
          name="default_max_upload_bytes"
          value={value}
          onChange={setValue}
          stored={stored}
          describedBy={`${id}-hint`}
          unitLabel="Unit of the default max upload size"
          disabled={action.busy}
        />
      </div>
      <p id={`${id}-hint`} className="form-hint field-full">
        {`1 byte to ${formatSize(MAX_UPLOAD_LIMIT)}; ${formatSize(MAX_UPLOAD_LIMIT)} unless set. Now ${formatSize(current)} (${formatExactBytes(current)}). One upload through the console or a single S3 PUT is at most 5 GiB whatever the limit; a larger object is uploaded in parts.`}
        <SizeHint value={value} stored={stored} />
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
          title="Set the largest object a user without a limit of their own may upload"
        >
          <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save</span>
        </button>
      </div>
    </form>
  );
}
